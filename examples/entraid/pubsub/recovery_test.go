package main

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/auth"
)

type subscriptionKey struct{}

type contextObserver struct {
	auth.ContextStreamingCredentialsProvider
	want            string
	calls           atomic.Int32
	missing         atomic.Bool
	pauseNext       atomic.Bool
	entered, resume chan struct{}
}

func (p *contextObserver) SubscribeWithContext(ctx context.Context, l auth.CredentialsListener) (auth.Credentials, auth.UnsubscribeFunc, error) {
	if ctx.Value(subscriptionKey{}) != p.want {
		p.missing.Store(true)
	}
	p.calls.Add(1)
	if p.pauseNext.Swap(false) {
		close(p.entered)
		select {
		case <-p.resume:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	return p.ContextStreamingCredentialsProvider.SubscribeWithContext(ctx, l)
}

// Keep the periodic acquisition alive while the subscriber is disconnected.
// Closing the last listener can otherwise cancel a pending periodic refresh.
type refreshObserver struct {
	count  atomic.Int32
	third  chan struct{}
	failed atomic.Bool
}

func (o *refreshObserver) OnNext(auth.Credentials) {
	if o.count.Add(1) == 3 {
		close(o.third)
	}
}

func (o *refreshObserver) OnError(error) { o.failed.Store(true) }

func (r *recoveryTest) rotate(member, generation int, previous *recoveryConn, release chan struct{}) *recoveryConn {
	r.t.Helper()
	close(release)
	current := r.deliver(member, generation, fmt.Sprintf("refresh-%d", generation))
	r.checkRotation(generation, previous, current)
	return current
}

func (r *recoveryTest) checkRotation(generation int, previous, current *recoveryConn) {
	r.t.Helper()
	if same := current == previous; same != (r.protocol == 3) {
		r.t.Fatalf("refresh %d on RESP%d: same subscriber socket = %t", generation, r.protocol, same)
	}
}

func TestPubSubEntraReconnect(t *testing.T) {
	for _, protocol := range []int{2, 3} {
		t.Run(fmt.Sprintf("RESP%d", protocol), func(t *testing.T) {
			r := newRecoveryTest(t, protocol, 1)
			listener := &refreshObserver{third: make(chan struct{})}
			_, unsubscribe, err := r.provider.Subscribe(listener)
			if err != nil {
				t.Fatalf("registering refresh observer: %T", err)
			}
			t.Cleanup(func() { _ = unsubscribe() })
			observer := &contextObserver{
				ContextStreamingCredentialsProvider: r.provider, want: r.name,
				entered: make(chan struct{}), resume: make(chan struct{}),
			}
			opts := r.options(0)
			opts.StreamingCredentialsProvider = observer
			client := redis.NewClient(opts)
			t.Cleanup(func() { _ = client.Close() })
			r.trackSubscription(client.Subscribe(context.WithValue(r.ctx, subscriptionKey{}, r.name), r.name))
			initial := r.deliver(0, 0, "initial")
			old := r.rotate(0, 1, initial, r.nextRefresh())

			// Hold generation 2 until the replacement has actually delivered
			// using the current cached generation 1, not the startup token.
			release := r.nextRefresh()
			calls := observer.calls.Load()
			writes := old.writes.Load()
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			current := r.deliver(0, 1, "cached")
			if current == old || current.first.Load() != 1 || calls == 0 || observer.calls.Load() <= calls || observer.missing.Load() {
				t.Fatal("reconnect did not use the cached token and original context")
			}
			second := r.rotate(0, 2, current, release)

			// Reverse the order. Publish generation 3 to the provider while
			// the next reconnect is inside SubscribeWithContext, before AUTH.
			release = r.nextRefresh()
			secondWrites := second.writes.Load()
			observer.pauseNext.Store(true)
			func() {
				defer close(observer.resume)
				if err := second.Close(); err != nil {
					t.Fatal(err)
				}
				select {
				case <-observer.entered:
				case <-r.ctx.Done():
					t.Fatal("reconnect did not request credentials")
				}
				close(release)
				select {
				case <-listener.third:
				case <-r.ctx.Done():
					t.Fatal("refresh did not finish during reconnect")
				}
			}()
			current = r.deliver(0, 3, "fresh")
			if current == second || current.first.Load() != 3 || observer.missing.Load() {
				t.Fatal("reconnect did not use the newly published token and original context")
			}
			for gen := 4; gen <= refreshes; gen++ {
				current = r.rotate(0, gen, current, r.nextRefresh())
			}
			if old.writes.Load() != writes || second.writes.Load() != secondWrites {
				t.Fatal("client attempted a write on the retired subscription")
			}
			if listener.failed.Load() || listener.count.Load() != refreshes {
				t.Fatalf("provider refreshes=%d, failed=%t", listener.count.Load(), listener.failed.Load())
			}
			t.Logf("reconnected with cached generation 1 and fresh generation 3, context preserved, no writes to either retired socket, %d renewals", refreshes)
		})
	}
}

// TestPubSubEntraSSubscribeRotation checks physical registrations as well as
// delivery. A stale subscriber can inflate SPUBLISH without producing a
// duplicate on the handle that the application is still reading.
func TestPubSubEntraSSubscribeRotation(t *testing.T) {
	for _, protocol := range []int{2, 3} {
		t.Run(fmt.Sprintf("RESP%d", protocol), func(t *testing.T) {
			r := newRecoveryTest(t, protocol, 1)
			pub := r.publishers[0]
			client := redis.NewClusterClient(&redis.ClusterOptions{
				Addrs: []string{pub.Options().Addr}, ClientName: r.name, Protocol: protocol,
				Dialer: r.dial, StreamingCredentialsProvider: r.provider,
			})
			t.Cleanup(func() { _ = client.Close() })

			// Three shards behind a single cluster endpoint in the fixture.
			var channels []string
			pending := make(map[string]bool)
			for _, tag := range []string{"a", "b", "c", "d", "e", "f"} {
				ch := "{" + tag + "}" + r.name
				channels = append(channels, ch)
				pending[ch] = true
			}
			ps := client.SSubscribe(r.ctx, channels...)
			t.Cleanup(func() { _ = ps.Close() })
			for len(pending) > 0 {
				event, err := ps.Receive(r.ctx)
				ack, ok := event.(*redis.Subscription)
				if err != nil || !ok || ack.Kind != "ssubscribe" || !pending[ack.Channel] {
					t.Fatalf("unexpected initial SSUBSCRIBE confirmation (%T, %T)", event, err)
				}
				delete(pending, ack.Channel)
			}

			var previous *recoveryConn
			for gen := 0; gen <= refreshes; gen++ {
				if gen > 0 {
					close(r.nextRefresh())
				}
				phase := fmt.Sprintf("generation-%d", gen)
				current := r.waitForSubscriber(0, gen, phase, channels...)
				if previous != nil {
					r.checkRotation(gen, previous, current)
				}
				r.pingSubscription(ps, phase)
				for _, ch := range channels {
					id := ch + "/" + phase
					n, err := pub.SPublish(r.ctx, ch, id).Result()
					if err != nil || n != 1 {
						t.Fatalf("%s: SPUBLISH %s recipients=%d, want 1 (%T)", phase, ch, n, err)
					}
					msg, err := ps.ReceiveMessage(r.ctx)
					if err != nil || msg.Channel != ch || msg.Payload != id {
						t.Fatalf("%s: missing or unexpected message for %s (%T)", phase, ch, err)
					}
				}
				if current.retired.Load() || int(current.generation.Load()) != gen {
					t.Fatalf("%s: subscriber changed during marker delivery", phase)
				}
				t.Logf("%s: subscriber %s, one registration and one delivery per channel (%d)", phase, current.LocalAddr(), len(channels))
				previous = current
			}
			// Surface a duplicate of the last marker before closing the handle.
			r.pingSubscription(ps, "done")
		})
	}
}

type memberHealth struct{ failed atomic.Bool }

func (h *memberHealth) CheckHealth(context.Context, *redis.Client) (bool, error) {
	return !h.failed.Load(), nil
}

func (h *memberHealth) CheckClusterHealth(context.Context, *redis.ClusterClient) (bool, error) {
	return false, fmt.Errorf("expected a standalone member")
}

func (*memberHealth) Config() redis.MultiDBHealthCheckConfig {
	return redis.MultiDBHealthCheckConfig{Probes: 1, Timeout: time.Second}
}

func TestPubSubEntraMultiDB(t *testing.T) {
	for _, protocol := range []int{2, 3} {
		t.Run(fmt.Sprintf("RESP%d", protocol), func(t *testing.T) {
			r := newRecoveryTest(t, protocol, 2)
			source := &memberHealth{}
			client, err := redis.NewMultiDBClient(r.ctx, &redis.MultiDBOptions{
				Clients: []redis.MultiDBClientConfig{
					{Options: r.options(0), Weight: 1, HealthChecks: []redis.MultiDBHealthCheck{source}},
					{Options: r.options(1), Weight: 0.5, HealthChecks: []redis.MultiDBHealthCheck{&memberHealth{}}},
				},
				HealthCheckInterval:  50 * time.Millisecond,
				AutoFallbackInterval: -1,
				CircuitBreakerConfig: &redis.MultiDBCircuitBreakerConfig{FailureThreshold: 1},
			})
			if err != nil {
				t.Fatalf("creating MultiDB client: %T", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			// Two local subscribers must see each marker even though the
			// server reports just one physical subscription to this channel.
			r.trackSubscription(client.Subscribe(r.ctx, r.name))
			r.trackSubscription(client.Subscribe(r.ctx, r.name))
			r.deliver(0, 0, "source")
			if client.ActiveDatabaseID() != 0 {
				t.Fatal("expected member 0 to be active before failover")
			}
			source.failed.Store(true)
			current := r.deliver(1, 0, "target")
			if client.ActiveDatabaseID() != 1 {
				t.Fatal("health-check failure did not move the subscription to member 1")
			}
			for gen := 1; gen <= refreshes; gen++ {
				current = r.rotate(1, gen, current, r.nextRefresh())
			}
			t.Logf("automatic failover 0 -> 1, %d target renewals delivered to both original subscribers on one socket", refreshes)
		})
	}
}
