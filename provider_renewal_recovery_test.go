package entraid

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/redis/go-redis-entraid/manager"
	"github.com/redis/go-redis-entraid/shared"
	"github.com/redis/go-redis/v9/auth"
	"github.com/stretchr/testify/require"
)

type outageIdentity struct {
	demandIdentity
	results chan error
}

func (p *outageIdentity) RequestToken(ctx context.Context) (shared.IdentityProviderResponse, error) {
	if p.calls.Add(1) == 1 {
		return shared.NewIDPResponse(shared.ResponseTypeRawToken, "initial")
	}
	select {
	case p.requests <- ctx:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case err := <-p.results:
		if err != nil {
			return nil, err
		}
		return shared.NewIDPResponse(shared.ResponseTypeRawToken, "replacement")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type renewalLogHandler struct{ records chan slog.Record }

func (h renewalLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h renewalLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.records <- r.Clone()
	return nil
}
func (h renewalLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h renewalLogHandler) WithGroup(string) slog.Handler      { return h }

type recoveryCredentialsListener struct {
	next chan auth.Credentials
	errs chan error
}

func (l *recoveryCredentialsListener) OnNext(c auth.Credentials) { l.next <- c }
func (l *recoveryCredentialsListener) OnError(err error)         { l.errs <- err }

func outageProvider(t *testing.T) (*outageIdentity, *entraidCredentialsProvider, <-chan slog.Record) {
	t.Helper()
	return outageProviderWithLifetime(t, time.Hour)
}

func outageProviderWithLifetime(t *testing.T, lifetime time.Duration) (*outageIdentity, *entraidCredentialsProvider, <-chan slog.Record) {
	t.Helper()
	records := make(chan slog.Record, 32)
	previous := slog.Default()
	slog.SetDefault(slog.New(renewalLogHandler{records}))
	t.Cleanup(func() { slog.SetDefault(previous) })
	idp := &outageIdentity{
		demandIdentity: demandIdentity{lifetime: lifetime, requests: make(chan context.Context)},
		results:        make(chan error),
	}
	tm, err := manager.NewTokenManager(idp, manager.TokenManagerOptions{
		IdentityProviderResponseParser: idp,
		ExpirationRefreshRatio:         0.0001,
		RequestTimeout:                 5 * time.Second,
		RetryOptions: manager.RetryOptions{
			MaxAttempts: 2, InitialDelay: time.Millisecond, MaxDelay: 10 * time.Millisecond,
		},
	})
	require.NoError(t, err)
	value, err := NewCredentialsProvider(tm, CredentialsProviderOptions{})
	require.NoError(t, err)
	p := value.(*entraidCredentialsProvider)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	return idp, p, records
}

func failRenewalRounds(t *testing.T, idp *outageIdentity, records <-chan slog.Record, rounds int) {
	t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for rounds > 0 {
		select {
		case <-idp.requests:
			idp.results <- context.DeadlineExceeded
		case record := <-records:
			require.Equal(t, slog.LevelWarn, record.Level)
			require.Contains(t, record.Message, "background recovery continues")
			var cause error
			record.Attrs(func(a slog.Attr) bool {
				if a.Key == "error" {
					cause, _ = a.Value.Any().(error)
				}
				return true
			})
			require.ErrorIs(t, cause, context.DeadlineExceeded)
			require.ErrorContains(t, cause, "max attempts reached")
			rounds--
		case <-timeout.C:
			t.Fatal("renewal rounds did not produce diagnostics")
		}
	}
}

func TestRenewalOutagePreservesPooledConnectionAndReauthenticates(t *testing.T) {
	idp, p, records := outageProvider(t)
	client, auths := subscribedPipeClientWithAuth(t, p, func(args []string) error {
		if len(args) != 3 || args[1] != "user" || args[2] != "replacement" {
			return fmt.Errorf("unexpected synthetic renewal credentials")
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Ping(ctx).Err())
	pooled := client.Conn()
	defer pooled.Close()
	require.NoError(t, pooled.Ping(ctx).Err())
	observer := &recoveryCredentialsListener{next: make(chan auth.Credentials, 8), errs: make(chan error, 8)}
	initial, unsubscribe, err := p.Subscribe(observer)
	require.NoError(t, err)
	defer unsubscribe()
	require.Equal(t, "initial", initial.RawCredentials())

	failRenewalRounds(t, idp, records, 2)
	request := demandSignal(t, idp.requests) // autonomous next round is already active
	require.NoError(t, request.Err())
	require.NoError(t, pooled.Ping(ctx).Err(), "the original pooled connection must survive retry exhaustion")
	require.Zero(t, auths.Load())
	require.Empty(t, observer.errs, "retryable acquisition failures are not invalid Redis authentication")

	idp.results <- nil
	renewed := demandSignal(t, observer.next)
	require.Equal(t, "replacement", renewed.RawCredentials())
	// Newer go-redis versions schedule AUTH when the connection returns to the pool.
	require.NoError(t, pooled.Close())
	require.Eventually(t, func() bool { return auths.Load() == 1 }, time.Second, time.Millisecond,
		"the original connection must AUTH with the replacement token")
	require.NoError(t, client.Ping(ctx).Err())
	require.Empty(t, observer.errs)
}

func TestProviderCloseCancelsRecoveryAfterExhaustion(t *testing.T) {
	idp, p, records := outageProvider(t)
	listener := &recoveryCredentialsListener{next: make(chan auth.Credentials, 8), errs: make(chan error, 8)}
	_, unsubscribe, err := p.Subscribe(listener)
	require.NoError(t, err)
	defer unsubscribe()
	failRenewalRounds(t, idp, records, 1)
	request := demandSignal(t, idp.requests)
	require.NoError(t, p.Close())
	demandSignal(t, request.Done())
	require.ErrorIs(t, request.Err(), context.Canceled)
	require.Empty(t, listener.next)
	require.Empty(t, listener.errs, "shutdown cancellation must not be reported as credential failure")
	_, _, err = p.Subscribe(&distinctSilentListener{})
	require.ErrorIs(t, err, ErrCredentialsProviderClosed)
}

func TestProviderRenewalDiagnosticsDoNotSuppressTerminalErrors(t *testing.T) {
	idp, p, records := outageProvider(t)
	listener := &recoveryCredentialsListener{next: make(chan auth.Credentials, 8), errs: make(chan error, 8)}
	_, unsubscribe, err := p.Subscribe(listener)
	require.NoError(t, err)
	defer unsubscribe()
	terminal := errors.New("synthetic terminal credential failure")
	demandSignal(t, idp.requests)
	idp.results <- terminal
	require.ErrorIs(t, demandSignal(t, listener.errs), terminal)
	require.NoError(t, p.Close())
	require.Empty(t, records, "terminal errors must not be reclassified as transient diagnostics")
}

func TestRenewalOutageInvalidatesPooledConnectionAtExpiry(t *testing.T) {
	idp, p, records := outageProviderWithLifetime(t, 2*time.Second)
	client, _ := subscribedPipeClient(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Ping(ctx).Err())
	observer := &recoveryCredentialsListener{next: make(chan auth.Credentials, 8), errs: make(chan error, 8)}
	_, unsubscribe, err := p.Subscribe(observer)
	require.NoError(t, err)
	defer unsubscribe()

	failRenewalRounds(t, idp, records, 1)
	demandSignal(t, idp.requests) // leave renewal blocked beyond actual expiry
	require.NoError(t, client.Ping(ctx).Err())
	select {
	case err := <-observer.errs:
		require.ErrorIs(t, err, manager.ErrTokenExpired)
	case <-time.After(3 * time.Second):
		t.Fatal("actual expiry did not invalidate the credentials")
	}
	require.Error(t, client.Ping(ctx).Err(), "the expired connection must no longer be usable")
	require.NoError(t, p.Close())
}
