package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	entraid "github.com/redis/go-redis-entraid"
	"github.com/redis/go-redis-entraid/identity"
	"github.com/redis/go-redis-entraid/manager"
	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/auth"
)

// The isolated fixture registers each token with Redis's mock authentication
// service. A different identity publishes messages and inspects CLIENT LIST.
type recoveryFixture struct {
	OID     string
	Members []struct{ Addr, User, Password string }
	Tokens  []struct {
		AccessToken string `json:"access_token"`
		ExpiresOn   int64  `json:"expires_on"`
		TokenType   string `json:"token_type"`
		Resource    string `json:"resource"`
	}
}

type recoveryTest struct {
	t          *testing.T
	ctx        context.Context
	name       string
	protocol   int
	provider   auth.ContextStreamingCredentialsProvider
	publishers []*redis.Client
	handles    []*redis.PubSub
	sockets    sync.Map // [member address, subscriber address] -> *recoveryConn
	tokens     [][]byte
	requests   chan chan struct{}
}

// The test sends fixture tokens only as HELLO AUTH or AUTH bulk arguments.
// Track writes on the physical connection, including attempts after retirement.
type recoveryConn struct {
	net.Conn
	tokens     [][]byte
	first      atomic.Int32
	generation atomic.Int32
	writes     atomic.Int32
	retired    atomic.Bool
}

func (c *recoveryConn) Close() error {
	c.retired.Store(true)
	return c.Conn.Close()
}

func (c *recoveryConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	n, err := c.Conn.Write(p)
	if err == nil {
		for i, token := range c.tokens {
			if bytes.Contains(p[:n], token) {
				c.first.CompareAndSwap(-1, int32(i))
				c.generation.Store(int32(i))
			}
		}
	}
	return n, err
}

func (r *recoveryTest) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	c := &recoveryConn{Conn: conn, tokens: r.tokens}
	c.first.Store(-1)
	c.generation.Store(-1)
	r.sockets.Store([2]string{conn.RemoteAddr().String(), conn.LocalAddr().String()}, c)
	return c, nil
}

func newRecoveryTest(t *testing.T, protocol, members int) *recoveryTest {
	t.Helper()
	path := os.Getenv("ENTRA_PUBSUB_FIXTURE")
	if path == "" {
		t.Skip("requires the isolated Pub/Sub authentication fixture")
	}
	data, err := os.ReadFile(path)
	var f recoveryFixture
	if err != nil || json.Unmarshal(data, &f) != nil || f.OID == "" || len(f.Members) < members || len(f.Tokens) != refreshes+1 {
		t.Fatal("invalid Pub/Sub recovery fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	t.Cleanup(cancel)
	r := &recoveryTest{t: t, ctx: ctx, name: clientName(t), protocol: protocol, requests: make(chan chan struct{})}
	for i, m := range f.Members[:members] {
		host, _, err := net.SplitHostPort(m.Addr)
		if err != nil || !net.ParseIP(host).IsLoopback() || (i != 0 && m.Addr == f.Members[0].Addr) {
			t.Fatal("expected distinct, isolated Redis members on loopback")
		}
		pub := redis.NewClient(&redis.Options{Addr: m.Addr, Protocol: protocol, Username: m.User, Password: m.Password})
		t.Cleanup(func() { _ = pub.Close() })
		r.publishers = append(r.publishers, pub)
	}
	seen := make(map[string]bool)
	for _, token := range f.Tokens {
		if token.AccessToken == "" || seen[token.AccessToken] {
			t.Fatal("expected distinct token generations")
		}
		seen[token.AccessToken] = true
		r.tokens = append(r.tokens, []byte(fmt.Sprintf("$%d\r\n%s\r\n", len(token.AccessToken), token.AccessToken)))
	}

	// MSAL requests the initial token immediately. Hold each subsequent
	// App Service response until the test has observed the previous generation.
	var issued atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Get("object_id") != f.OID || req.URL.Query().Get("resource") != identity.RedisResource ||
			req.Header.Get("X-IDENTITY-HEADER") != r.name {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		i := int(issued.Add(1)) - 1
		if i > 0 {
			release := make(chan struct{})
			select {
			case r.requests <- release:
			case <-req.Context().Done():
				return
			case <-ctx.Done():
				return
			}
			select {
			case <-release:
			case <-req.Context().Done():
				return
			case <-ctx.Done():
				return
			}
		}
		if i >= len(f.Tokens) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.Tokens[i])
	}))
	t.Cleanup(server.Close)
	t.Setenv("IDENTITY_ENDPOINT", server.URL+"/msi/token")
	t.Setenv("IDENTITY_HEADER", r.name)
	t.Setenv("IDENTITY_SERVER_THUMBPRINT", "")
	provider, err := entraid.NewManagedIdentityCredentialsProvider(entraid.ManagedIdentityCredentialsProviderOptions{
		ManagedIdentityProviderOptions: identity.ManagedIdentityProviderOptions{
			ManagedIdentityType: identity.UserAssignedObjectID, UserAssignedObjectID: f.OID,
		},
		CredentialsProviderOptions: entraid.CredentialsProviderOptions{
			TokenManagerOptions: manager.TokenManagerOptions{ExpirationRefreshRatio: 0.003, RequestTimeout: 15 * time.Second},
		},
	})
	if err != nil {
		t.Fatalf("creating managed identity provider: %T", err)
	}
	t.Cleanup(func() { _ = provider.(entraid.CredentialsProviderCloser).Close() })
	var ok bool
	r.provider, ok = provider.(auth.ContextStreamingCredentialsProvider)
	if !ok {
		t.Fatal("managed identity provider does not implement SubscribeWithContext")
	}
	return r
}

func (r *recoveryTest) options(member int) *redis.Options {
	return &redis.Options{
		Addr: r.publishers[member].Options().Addr, ClientName: r.name, Protocol: r.protocol,
		Dialer: r.dial, StreamingCredentialsProvider: r.provider,
	}
}

func (r *recoveryTest) nextRefresh() chan struct{} {
	r.t.Helper()
	select {
	case release := <-r.requests:
		return release
	case <-r.ctx.Done():
		r.t.Fatal("no pending managed identity refresh")
		return nil
	}
}

func (r *recoveryTest) trackSubscription(ps *redis.PubSub) {
	r.t.Helper()
	r.t.Cleanup(func() { _ = ps.Close() })
	event, err := ps.Receive(r.ctx)
	ack, ok := event.(*redis.Subscription)
	if err != nil || !ok || ack.Kind != "subscribe" || ack.Channel != r.name {
		r.t.Fatalf("missing initial subscription confirmation (%T, %T)", event, err)
	}
	r.handles = append(r.handles, ps)
}

// A proxy can expose one named client while an old subscription still exists
// on a shard. Query each slot separately through the independent publisher.
func (r *recoveryTest) shardCountMismatch(pub *redis.Client, channels []string) string {
	r.t.Helper()
	for _, ch := range channels {
		counts, err := pub.PubSubShardNumSub(r.ctx, ch).Result()
		if err != nil {
			r.t.Fatalf("SHARDNUMSUB %s failed (%T)", ch, err)
		}
		if n := counts[ch]; n != 1 {
			return fmt.Sprintf("SHARDNUMSUB %s returned %d, want 1", ch, n)
		}
	}
	return ""
}

// Match the named subscriber (not a command or health-check connection) on
// exactly one member before publishing a marker.
func (r *recoveryTest) waitForSubscriber(member, generation int, phase string, shardChannels ...string) *recoveryConn {
	r.t.Helper()
	settledBy := r.ctx
	if len(shardChannels) > 0 {
		// Allow replay and cleanup to finish, but don't wait for the
		// fallback drain timeout to hide a stranded subscription.
		var cancel context.CancelFunc
		settledBy, cancel = context.WithTimeout(r.ctx, 3*time.Second)
		defer cancel()
	}
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	for {
		var active []subscriber
		for i, pub := range r.publishers {
			// Let an in-flight probe report the actual counts at the deadline.
			list, err := pub.ClientList(r.ctx).Result()
			if err != nil {
				r.t.Fatalf("%s: CLIENT LIST on member %d failed (%T)", phase, i, err)
			}
			subs := subscribers([]string{list}, r.name)
			if i != member && len(subs) > 0 {
				active = nil
				break
			}
			if i == member {
				active = subs
			}
		}
		mismatch := r.shardCountMismatch(r.publishers[member], shardChannels)
		if len(active) == 1 && mismatch == "" && settledBy.Err() == nil {
			key := [2]string{r.publishers[member].Options().Addr, active[0].addr}
			if conn, ok := r.sockets.Load(key); ok {
				c := conn.(*recoveryConn)
				if !c.retired.Load() && int(c.generation.Load()) == generation {
					return c
				}
			}
		}
		select {
		case <-tick.C:
		case <-settledBy.Done():
			r.t.Fatalf("%s: expected one subscriber on member %d with token generation %d, found %d named subscribers. %s", phase, member, generation, len(active), mismatch)
		}
	}
}

func (r *recoveryTest) pingSubscription(ps *redis.PubSub, phase string) {
	r.t.Helper()
	// A matching PONG follows any preceding in-place AUTH reply.
	if err := ps.Ping(r.ctx, phase); err != nil {
		r.t.Fatalf("%s: subscription ping failed (%T)", phase, err)
	}
	for {
		event, err := ps.Receive(r.ctx)
		if err != nil {
			r.t.Fatalf("%s: subscription ping reply failed (%T)", phase, err)
		}
		if pong, ok := event.(*redis.Pong); ok && pong.Payload == phase {
			break
		}
		if _, ok := event.(*redis.Subscription); !ok {
			r.t.Fatalf("%s: unexpected event before pong (%T)", phase, event)
		}
	}
}

func (r *recoveryTest) deliver(member, generation int, phase string) *recoveryConn {
	r.t.Helper()
	socket := r.waitForSubscriber(member, generation, phase)
	r.pingSubscription(r.handles[0], phase)
	id := r.name + "/" + phase
	count, err := r.publishers[member].Publish(r.ctx, r.name, id).Result()
	if err != nil || count != 1 {
		r.t.Fatalf("%s: publish recipients=%d err=%T", phase, count, err)
	}
	for i, handle := range r.handles {
		msg, err := handle.ReceiveMessage(r.ctx)
		if err != nil || msg.Channel != r.name || msg.Payload != id {
			r.t.Fatalf("%s: original subscription %d failed to receive marker (%T)", phase, i, err)
		}
	}
	if socket.retired.Load() || int(socket.generation.Load()) != generation {
		r.t.Fatalf("%s: subscriber changed during marker delivery", phase)
	}
	return socket
}
