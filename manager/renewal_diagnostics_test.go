package manager

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis-entraid/shared"
	"github.com/redis/go-redis-entraid/token"
	"github.com/stretchr/testify/require"
)

type diagnosticRenewalListener struct {
	next        chan *token.Token
	failures    chan error
	diagnostics chan error
}

func newDiagnosticRenewalListener() *diagnosticRenewalListener {
	return &diagnosticRenewalListener{
		next: make(chan *token.Token, 16), failures: make(chan error, 16), diagnostics: make(chan error, 16),
	}
}

func (l *diagnosticRenewalListener) OnNext(t *token.Token) { l.next <- t }
func (l *diagnosticRenewalListener) OnError(err error)     { l.failures <- err }
func (l *diagnosticRenewalListener) OnRenewalError(err error) {
	l.diagnostics <- err
}

func renewalSignal[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("renewal signal not received")
		var zero T
		return zero
	}
}

func TestTransientExhaustionUsesDiagnosticsAndRecovers(t *testing.T) {
	idp := &failingIdentityProvider{fail: func(call int32) bool { return call > 1 && call <= 5 }}
	value, err := NewTokenManager(idp, TokenManagerOptions{
		IdentityProviderResponseParser: lifetimeParser(time.Hour),
		LowerRefreshBound:              time.Hour,
		RetryOptions: RetryOptions{
			IsRetryable: func(error) bool { return true }, MaxAttempts: 2,
			InitialDelay: 5 * time.Millisecond, MaxDelay: 10 * time.Millisecond,
		},
	})
	require.NoError(t, err)
	tm := value.(*entraidTokenManager)
	defer tm.Stop()
	listener := newDiagnosticRenewalListener()
	_, err = tm.Start(listener)
	require.NoError(t, err)

	for range 2 {
		require.ErrorContains(t, renewalSignal(t, listener.diagnostics), "max attempts reached")
	}
	renewalSignal(t, listener.next) // no GetToken or reconnect drives this recovery
	require.NoError(t, tm.Stop())
	require.GreaterOrEqual(t, idp.calls.Load(), int32(6))
	require.Empty(t, listener.failures, "valid credentials must not be invalidated by transient failures")
}

func TestExpiryIsReportedDuringRecoveryWaits(t *testing.T) {
	for _, phase := range []string{"round delay", "retry backoff", "in-flight request"} {
		t.Run(phase, func(t *testing.T) {
			retry := RetryOptions{
				IsRetryable: func(error) bool { return true },
				MaxAttempts: 1, InitialDelay: 5 * time.Millisecond, MaxDelay: time.Hour,
			}
			idp := &gatedIdentityProvider{entered: make(chan struct{}, 1), release: make(chan struct{})}
			if phase != "in-flight request" {
				close(idp.release)
			}
			if phase == "retry backoff" {
				retry.MaxAttempts, retry.BackoffMultiplier = 2, 1e6
			}
			value, err := NewTokenManager(idp, TokenManagerOptions{
				IdentityProviderResponseParser: lifetimeParser(100 * time.Millisecond),
				LowerRefreshBound:              time.Hour,
				RequestTimeout:                 time.Hour,
				RetryOptions:                   retry,
			})
			require.NoError(t, err)
			tm := value.(*entraidTokenManager)
			defer tm.Stop()
			listener := newDiagnosticRenewalListener()
			_, err = tm.Start(listener)
			require.NoError(t, err)
			renewalSignal(t, idp.entered)
			if phase == "round delay" {
				require.ErrorContains(t, renewalSignal(t, listener.diagnostics), "max attempts reached")
			}
			require.ErrorIs(t, renewalSignal(t, listener.failures), ErrTokenExpired)
			require.EqualValues(t, 2, idp.calls.Load(), "expiry must not wait for another attempt")

			// A non-forced read must not return the expired cached token.
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			got, err := tm.GetTokenWithContext(ctx, false)
			require.Nil(t, got)
			require.Error(t, err)
			require.NoError(t, tm.Stop())
			require.Empty(t, listener.next, "shutdown must not publish credentials")
		})
	}
}

func TestTerminalRenewalFailureStillReachesCredentialListener(t *testing.T) {
	idp := &failingIdentityProvider{fail: func(call int32) bool { return call > 1 }}
	value, err := NewTokenManager(idp, TokenManagerOptions{
		IdentityProviderResponseParser: lifetimeParser(time.Hour),
		LowerRefreshBound:              time.Hour,
		RetryOptions: RetryOptions{
			IsRetryable:  func(error) bool { return false },
			InitialDelay: 5 * time.Millisecond, MaxDelay: time.Hour,
		},
	})
	require.NoError(t, err)
	tm := value.(*entraidTokenManager)
	defer tm.Stop()
	listener := newDiagnosticRenewalListener()
	_, err = tm.Start(listener)
	require.NoError(t, err)
	require.ErrorContains(t, renewalSignal(t, listener.failures), "identity provider unavailable")
	require.NoError(t, tm.Stop())
	require.Empty(t, listener.diagnostics)
	require.EqualValues(t, 2, idp.calls.Load(), "non-retryable failures must not use the retry burst")
}

type renewalLifetimeParser struct {
	calls atomic.Int32
	first time.Duration
}

func (p *renewalLifetimeParser) ParseResponse(r shared.IdentityProviderResponse) (*token.Token, error) {
	lifetime := time.Hour
	if p.calls.Add(1) == 1 {
		lifetime = p.first
	}
	return lifetimeParser(lifetime).ParseResponse(r)
}

func TestRecoveryAfterExpiryDoesNotRestartRoundDelay(t *testing.T) {
	idp := &failingIdentityProvider{fail: func(call int32) bool { return call == 2 }}
	value, err := NewTokenManager(idp, TokenManagerOptions{
		IdentityProviderResponseParser: &renewalLifetimeParser{first: 300 * time.Millisecond},
		LowerRefreshBound:              time.Hour,
		RetryOptions: RetryOptions{
			IsRetryable: func(error) bool { return true }, MaxAttempts: 1,
			InitialDelay: 5 * time.Millisecond, MaxDelay: 400 * time.Millisecond,
		},
	})
	require.NoError(t, err)
	tm := value.(*entraidTokenManager)
	defer tm.Stop()
	listener := newDiagnosticRenewalListener()
	_, err = tm.Start(listener)
	require.NoError(t, err)
	renewalSignal(t, listener.diagnostics)
	require.ErrorIs(t, renewalSignal(t, listener.failures), ErrTokenExpired)
	select {
	case renewed := <-listener.next:
		require.True(t, time.Now().Before(renewed.ExpirationOn()))
	case <-time.After(300 * time.Millisecond):
		t.Fatal("expiry restarted the round delay instead of preserving the scheduled recovery")
	}
	require.NoError(t, tm.Stop())
}

func TestSuccessfulRenewalReplacesExpiryDeadline(t *testing.T) {
	idp := &failingIdentityProvider{fail: func(int32) bool { return false }}
	value, err := NewTokenManager(idp, TokenManagerOptions{
		IdentityProviderResponseParser: &renewalLifetimeParser{first: 200 * time.Millisecond},
		LowerRefreshBound:              100 * time.Millisecond,
		RetryOptions:                   RetryOptions{InitialDelay: time.Millisecond},
	})
	require.NoError(t, err)
	tm := value.(*entraidTokenManager)
	defer tm.Stop()
	listener := newDiagnosticRenewalListener()
	_, err = tm.Start(listener)
	require.NoError(t, err)
	renewalSignal(t, listener.next)
	select {
	case err := <-listener.failures:
		t.Fatalf("replaced token's expiration invalidated the renewed credentials: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	require.NoError(t, tm.Stop())
	require.EqualValues(t, 2, idp.calls.Load())
}
