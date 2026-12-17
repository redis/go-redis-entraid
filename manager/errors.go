package manager

import "fmt"

// ErrTokenManagerAlreadyStopped is returned when the token manager is already stopped.
var ErrTokenManagerAlreadyStopped = fmt.Errorf("token manager already stopped")

// ErrTokenManagerAlreadyStarted is returned when the token manager is already started.
var ErrTokenManagerAlreadyStarted = fmt.Errorf("token manager already started")

// ErrTokenExpired is reported when the current token expires before renewal.
// Background recovery continues, but expired cached credentials are not returned.
var ErrTokenExpired = fmt.Errorf("current token has expired")
