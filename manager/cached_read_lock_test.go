package manager

import (
	"testing"
	"time"

	"github.com/redis/go-redis-entraid/token"
	"github.com/stretchr/testify/require"
)

// A cached read of a token that is not due must not need the write lock.
func TestCachedReadNeedsNoWriteLock(t *testing.T) {
	idp := &failingIdentityProvider{fail: func(int32) bool { return false }}
	value, err := NewTokenManager(idp, TokenManagerOptions{IdentityProviderResponseParser: lifetimeParser(time.Hour)})
	require.NoError(t, err)
	tm := value.(*entraidTokenManager)
	defer tm.Stop()
	current, err := tm.GetToken(false)
	require.NoError(t, err)

	tm.tokenRWLock.RLock() // another reader; a write lock request would block
	done := make(chan *token.Token, 1)
	go func() {
		got, _ := tm.GetToken(false)
		done <- got
	}()
	var got *token.Token
	select {
	case got = <-done:
	case <-time.After(time.Second):
	}
	tm.tokenRWLock.RUnlock() // release first so a failure cannot block Stop
	require.NotNil(t, got, "cached read of a token that is not due waited for the write lock")
	require.Same(t, current, got)
	require.EqualValues(t, 1, idp.calls.Load())
}
