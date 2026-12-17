# go-redis-entraid
Entra ID extension for go-redis

[![build workflow](https://github.com/redis/go-redis-entraid/actions/workflows/build.yml/badge.svg)](https://github.com/redis/go-redis-entraid/actions)
[![PkgGoDev](https://pkg.go.dev/badge/github.com/redis/go-redis-entraid)](https://pkg.go.dev/github.com/redis/go-redis-entraid?tab=doc)
[![Go Report Card](https://goreportcard.com/badge/github.com/redis/go-redis-entraid)](https://goreportcard.com/report/github.com/redis/go-redis-entraid)

## Table of Contents
- [Introduction](#introduction)
- [Quick Start](#quick-start)
- [Architecture Overview](#architecture-overview)
- [Authentication Providers](#authentication-providers)
- [Configuration Guide](#configuration-guide)
- [Examples](#examples)
- [Testing](#testing)
- [FAQ](#faq)
- [Error Handling](#error-handling)

## Introduction

go-redis-entraid is a Go library that provides Entra ID (formerly Azure AD) authentication support for Redis Enterprise Cloud. It enables secure authentication using various Entra ID identity types and manages token lifecycle automatically.

### Version Compatibility
- Go: 1.23+ (CI runs the latest stable Go release)
- go-redis: v9.9.0+

### Key Features
- Support for multiple Entra ID identity types
- Automatic token refresh and management
- Configurable token refresh policies
- Retry mechanisms with exponential backoff
- Thread-safe token management
- Streaming credentials provider interface

## Quick Start

### Minimal Example
Here's the simplest way to get started:

```go
package main

import (
    "context"
    "fmt"
    "log"
    "os"
    "strings"

    "github.com/redis/go-redis-entraid/entraid"
    "github.com/redis/go-redis/v9"
)

func main() {
    // Get required environment variables
    managedIdentityObjectID := os.Getenv("AZURE_USER_ASSIGNED_MANAGED_ID")
    redisEndpoint := os.Getenv("REDIS_ENDPOINT")
    if managedIdentityObjectID == "" || redisEndpoint == "" {
        log.Fatal("AZURE_USER_ASSIGNED_MANAGED_ID and REDIS_ENDPOINT environment variables are required")
    }

    // Create credentials provider
    provider, err := entraid.NewManagedIdentityCredentialsProvider(entraid.ManagedIdentityCredentialsProviderOptions{
        CredentialsProviderOptions: entraid.CredentialsProviderOptions{},
        ManagedIdentityProviderOptions: identity.ManagedIdentityProviderOptions{
            UserAssignedObjectID: managedIdentityObjectID,
            ManagedIdentityType:  identity.UserAssignedObjectID,
            Scopes:               []string{identity.RedisScopeDefault},
        },
    })
    if err != nil {
        log.Fatalf("Failed to create credentials provider: %v", err)
    }

    // Create Redis client
    client := redis.NewClient(&redis.Options{
        Addr: redisEndpoint,
        StreamingCredentialsProvider: provider,
    })
    defer client.Close()

    // Test connection
    ctx := context.Background()
    if err := client.Ping(ctx).Err(); err != nil {
        log.Fatalf("Failed to connect to Redis: %v", err)
    }
    log.Println("Connected to Redis!")
}
```

### Provider ownership and shutdown

The application owns the credentials provider. One provider can be shared by
several Redis clients, and closing a client does not close the provider.
With the built-in token manager, the provider fetches an initial token at
construction and starts periodic renewal on the first subscription. After the last
connection unsubscribes, periodic renewal stops; a refresh requested by a
reconnecting connection can still finish so the next connection gets the new
token. No new token requests start while the provider is idle. Close the
provider when you are done with it, including after a failed dial, to cancel
outstanding work. If you supply a custom token manager, `NewCredentialsProvider`
calls its `Start` method at construction.

The providers returned by the constructors implement
`entraid.CredentialsProviderCloser`. Register its cleanup before the clients'
cleanup, so the clients close first (deferred calls run in reverse order):

```go
provider, err := entraid.NewManagedIdentityCredentialsProvider(entraid.ManagedIdentityCredentialsProviderOptions{
    ManagedIdentityProviderOptions: identity.ManagedIdentityProviderOptions{
        ManagedIdentityType: identity.SystemAssignedIdentity,
    },
})
if err != nil {
    return err
}
if c, ok := provider.(entraid.CredentialsProviderCloser); ok {
    defer c.Close()
}

first := redis.NewClient(&redis.Options{Addr: addr, StreamingCredentialsProvider: provider})
defer first.Close()
second := redis.NewClient(&redis.Options{Addr: addr, StreamingCredentialsProvider: provider})
defer second.Close()
```

After `Close`, new subscriptions fail with `entraid.ErrCredentialsProviderClosed`.
Repeated `Close` calls are safe; if stopping the token manager fails, call
`Close` again to retry. A full example is in
[examples/entraid/provider_lifecycle](examples/entraid/provider_lifecycle).

### Context-aware subscriptions

The provider also implements
`SubscribeWithContext(ctx, listener) (auth.Credentials, auth.UnsubscribeFunc, error)`.
The context limits only that caller's wait for credentials; canceling it does not
cancel a token request that other connections share. go-redis uses this method
once it supports context-aware credentials providers; until then it calls
`Subscribe`.

Custom token managers can support the same waits by implementing
`StartWithContext` and `GetTokenWithContext`, and can implement
`manager.TokenManagerStopper` so that `Close` also stops work left by a canceled
start.

### Environment Setup
```bash
# Required environment variables
export AZURE_USER_ASSIGNED_MANAGED_ID="your-managed-identity-object-id"
export REDIS_ENDPOINT="your-redis-endpoint:6380"

# Optional environment variables
export AZURE_CLIENT_ID="your-client-id"
export AZURE_TENANT_ID="your-tenant-id"
export AZURE_CLIENT_SECRET="your-client-secret"
export AZURE_AUTHORITY_HOST="https://login.microsoftonline.com"  # For custom authority
```

### Running the Example
```bash
go mod init your-app
go get github.com/redis/go-redis-entraid
go run main.go
```

## Architecture Overview

### Component Diagram
```mermaid
graph TD
    A[Redis Client] --> B[StreamingCredentialsProvider]
    B --> C[Token Manager]
    C --> D[Identity Provider]
    D --> E[Azure Entra ID]
    
    subgraph "Token Management"
        C --> F[Token Cache]
        C --> G[Token Refresh]
        C --> H[Error Handling]
    end
    
    subgraph "Identity Providers"
        D --> I[Managed Identity]
        D --> J[Confidential Client]
        D --> K[Default Azure Identity]
        D --> L[Custom Provider]
    end
```

### Token Lifecycle
```mermaid
sequenceDiagram
    participant Client
    participant TokenManager
    participant IdentityProvider
    participant Azure

    Client->>TokenManager: GetToken()
    alt Token Valid
        TokenManager->>Client: Return cached token
    else Token Expired
        TokenManager->>IdentityProvider: RequestToken()
        IdentityProvider->>Azure: Authenticate
        Azure->>IdentityProvider: Return token
        IdentityProvider->>TokenManager: Cache token
        TokenManager->>Client: Return new token
    end
```

### Component Responsibilities

1. **Redis Client**
   - Handles Redis connections
   - Manages connection pooling
   - Implements Redis protocol

2. **StreamingCredentialsProvider**
   - Provides authentication credentials
   - Handles token refresh
   - Manages authentication state

3. **Token Manager**
   - Caches tokens
   - Handles token refresh
   - Implements retry logic
   - Manages token lifecycle

4. **Identity Provider**
   - Authenticates with Azure
   - Handles different auth types
   - Manages credentials

## Authentication Providers

### Provider Selection Guide

```mermaid
graph TD
    A[Choose Authentication] --> B{Managed Identity?}
    B -->|Yes| C{System Assigned?}
    B -->|No| D{Client Credentials?}
    C -->|Yes| E[SystemAssignedIdentity]
    C -->|No| F[UserAssignedObjectID]
    D -->|Yes| G{Client Secret?}
    D -->|No| H[DefaultAzureIdentity]
    G -->|Yes| I[ClientSecret]
    G -->|No| J[ClientCertificate]
```

### Provider Comparison

| Provider Type | Best For | Security | Configuration | Performance |
|--------------|----------|----------|---------------|-------------|
| System Assigned | Azure-hosted apps | Highest | Minimal | Best |
| User Assigned | Shared identity | High | Moderate | Good |
| Client Secret | Service auth | High | Moderate | Good |
| Client Cert | High security | Highest | Complex | Good |
| Default Azure | Development | Moderate | Minimal | Good |
| Token Credential | Any `azcore.TokenCredential`, such as Workload Identity with a client ID | Depends on the credential | Moderate | Good |

## Configuration Guide

### Environment Variables
```bash
# Required
AZURE_USER_ASSIGNED_MANAGED_ID=your-managed-identity-object-id
REDIS_ENDPOINT=your-redis-endpoint:6380

# Optional
AZURE_CLIENT_ID=your-client-id
AZURE_TENANT_ID=your-tenant-id
AZURE_CLIENT_SECRET=your-client-secret
```

### Available Configuration Options

#### 1. CredentialsProviderOptions
Base options for credential providers includes the options for the token manager:
```go
type CredentialsProviderOptions struct {
    // TokenManagerOptions is the options for the token manager.
    // This is used to configure the token manager when requesting a token.
    TokenManagerOptions manager.TokenManagerOptions
}
```

#### 2. TokenManagerOptions
Options for token management:
```go
type TokenManagerOptions struct {
    // Optional: Ratio of token lifetime to trigger refresh (0-1)
    // Default: 0.7 (refresh at 70% of token lifetime)
    ExpirationRefreshRatio float64

    // Optional: Minimum time before expiration to trigger refresh
    // Default: 0 (no lower bound, refresh based on ExpirationRefreshRatio)
    LowerRefreshBound time.Duration

    // Optional: Custom response parser
    IdentityProviderResponseParser shared.IdentityProviderResponseParser

    // Optional: Configuration for retry behavior
    RetryOptions RetryOptions

    // Optional: Timeout for token requests
    RequestTimeout time.Duration
}
```

#### 3. RetryOptions
Options for retry behavior:
```go
type RetryOptions struct {
    // Optional: Function to determine if an error is retryable
    // Default: Checks for network errors and timeouts
    IsRetryable func(err error) bool

    // Optional: Maximum number of retry attempts
    // Default: 3
    MaxAttempts int

    // Optional: Initial delay between retries
    // Default: 1 second
    InitialDelay time.Duration

    // Optional: Maximum delay between retries, and the delay before
    // a new round of retries after a failed one (at least InitialDelay)
    // Default: 10 seconds
    MaxDelay time.Duration

    // Optional: Multiplier for exponential backoff
    // Default: 2.0
    BackoffMultiplier float64
}
```

#### 4. ManagedIdentityProviderOptions
Options for managed identity provider (user assigned or system assigned identity):
```go
type ManagedIdentityProviderOptions struct {
    // Required: Type of managed identity
    ManagedIdentityType ManagedIdentityType // SystemAssignedIdentity or UserAssignedObjectID

    // Optional: Object ID for user-assigned identity
    UserAssignedObjectID string

    // Optional: Scopes for token access
    // Default: ["https://redis.azure.com/.default"]
    Scopes []string
}
```

#### 5. ConfidentialIdentityProviderOptions
Options for confidential identity provider (client secret or client sertificate):
```go
type ConfidentialIdentityProviderOptions struct {
    // Required: Client ID for authentication
    ClientID string

    // Required: Type of credentials
    CredentialsType string // identity.ClientSecretCredentialType or identity.ClientCertificateCredentialType

    // Required for ClientSecret: Client secret value
    ClientSecret string

    // Required for ClientCertificate: Client certificate
    // Type: []*x509.Certificate
    ClientCert []*x509.Certificate

    // Required for ClientCertificate: Client private key
    // Type: crypto.PrivateKey
    ClientPrivateKey crypto.PrivateKey

    // Required: Authority configuration
    Authority AuthorityConfiguration

    // Optional: Scopes for token access
    // Default: ["https://redis.azure.com/.default"]
    Scopes []string
}
```

#### 6. AuthorityConfiguration
Options for authority configuration:
```go
type AuthorityConfiguration struct {
    // Required: Type of authority
    AuthorityType AuthorityType // "default", "multi-tenant", or "custom"

    // Required for default authority: Azure AD tenant ID
    // Optional for multi-tenant authority (uses "common" endpoint)
    TenantID string

    // Optional: Custom authority URL
    // Required for custom authority type
    Authority string
}
```

#### 7. DefaultAzureIdentityProviderOptions
Options for default Azure identity:
```go
type DefaultAzureIdentityProviderOptions struct {
    // Optional: Azure identity provider options
    AzureOptions *azidentity.DefaultAzureCredentialOptions

    // Optional: Scopes for token access
    // Default: ["https://redis.azure.com/.default"]
    Scopes []string
}
```

#### 8. TokenCredentialIdentityProviderOptions
Options for the token credential identity provider, which gets tokens from any `azcore.TokenCredential`:
```go
type TokenCredentialIdentityProviderOptions struct {
    // Required: Returns the credential used to request a token.
    // Called on every token request. A long-lived credential can return
    // a cached token. It should refresh that token before the token manager
    // does (at ExpirationRefreshRatio of the lifetime), so a refresh does
    // not send an unneeded AUTH with the same token.
    NewCredential func() (azcore.TokenCredential, error)

    // Optional: Scopes for token access
    // Default: ["https://redis.azure.com/.default"]
    Scopes []string
}
```

### Configuration Examples

#### Basic Configuration
```go
options := entraid.CredentialsProviderOptions{
    TokenManagerOptions: manager.TokenManagerOptions{
        ExpirationRefreshRatio: 0.7,
        LowerRefreshBounds: 10000,
    },
}
```

#### Advanced Configuration
```go
options := entraid.CredentialsProviderOptions{
    TokenManagerOptions: manager.TokenManagerOptions{
        ExpirationRefreshRatio: 0.7,
        LowerRefreshBounds: 10000,
        RetryOptions: manager.RetryOptions{
            MaxAttempts: 3,
            InitialDelay: 1000 * time.Millisecond,
            MaxDelay: 30000 * time.Millisecond,
            BackoffMultiplier: 2.0,
            IsRetryable: func(err error) bool {
                return strings.Contains(err.Error(), "network error") ||
                    strings.Contains(err.Error(), "timeout")
            },
        },
    },
}
```

#### Authority Configuration
```go
// Multi-tenant application
authority := identity.AuthorityConfiguration{
    AuthorityType: identity.AuthorityTypeMultiTenant,
}

// Single-tenant application
authority := identity.AuthorityConfiguration{
    AuthorityType: identity.AuthorityTypeDefault,
    TenantID: os.Getenv("AZURE_TENANT_ID"),
}

// Custom authority
authority := identity.AuthorityConfiguration{
    AuthorityType: identity.AuthorityTypeCustom,
    TenantID: os.Getenv("AZURE_TENANT_ID"),
    Authority: fmt.Sprintf("%s/%s/v2.0", 
        os.Getenv("AZURE_AUTHORITY_HOST"),
        os.Getenv("AZURE_TENANT_ID")),
}
```

## Examples

### System Assigned Identity
```go
// Create provider for system assigned identity
provider, err := entraid.NewManagedIdentityCredentialsProvider(entraid.ManagedIdentityCredentialsProviderOptions{
    CredentialsProviderOptions: entraid.CredentialsProviderOptions{},
    ManagedIdentityProviderOptions: identity.ManagedIdentityProviderOptions{
        ManagedIdentityType: identity.SystemAssignedIdentity,
        Scopes: []string{"https://redis.azure.com/.default"},
    },
})
```

### User Assigned Identity
```go
// Create provider for user assigned identity
provider, err := entraid.NewManagedIdentityCredentialsProvider(entraid.ManagedIdentityCredentialsProviderOptions{
    CredentialsProviderOptions: entraid.CredentialsProviderOptions{},
    ManagedIdentityProviderOptions: identity.ManagedIdentityProviderOptions{
        ManagedIdentityType: identity.UserAssignedObjectID,
        UserAssignedObjectID: os.Getenv("AZURE_USER_ASSIGNED_MANAGED_ID"),
        Scopes: []string{"https://redis.azure.com/.default"},
    },
})
```

### Client Secret Authentication
```go
// Create provider for client secret authentication
provider, err := entraid.NewConfidentialCredentialsProvider(entraid.ConfidentialCredentialsProviderOptions{
    ConfidentialIdentityProviderOptions: identity.ConfidentialIdentityProviderOptions{
        ClientID: os.Getenv("AZURE_CLIENT_ID"),
        ClientSecret: os.Getenv("AZURE_CLIENT_SECRET"),
        CredentialsType: identity.ClientSecretCredentialType,
        Authority: identity.AuthorityConfiguration{
            AuthorityType: identity.AuthorityTypeMultiTenant,
            TenantID: os.Getenv("AZURE_TENANT_ID"),
        },
        Scopes: []string{"https://redis.azure.com/.default"},
    },
})
```

### Client Certificate Authentication
```go
// Create provider for client certificate authentication
cert, err := tls.LoadX509KeyPair("cert.pem", "key.pem")
if err != nil {
    log.Fatal(err)
}

provider, err := entraid.NewConfidentialCredentialsProvider(entraid.ConfidentialCredentialsProviderOptions{
    ConfidentialIdentityProviderOptions: identity.ConfidentialIdentityProviderOptions{
        ClientID: os.Getenv("AZURE_CLIENT_ID"),
        CredentialsType: identity.ClientCertificateCredentialType,
        Authority: identity.AuthorityConfiguration{
            AuthorityType: identity.AuthorityTypeMultiTenant,
            TenantID: os.Getenv("AZURE_TENANT_ID"),
        },
        Scopes: []string{"https://redis.azure.com/.default"},
        ClientCert: []*x509.Certificate{cert.Leaf},
        ClientPrivateKey: cert.PrivateKey,
    },
})
```

### Default Azure Identity
```go
// Create a default credentials provider
provider, err := entraid.NewDefaultAzureCredentialsProvider(entraid.DefaultAzureCredentialsProviderOptions{
    DefaultAzureIdentityProviderOptions: identity.DefaultAzureIdentityProviderOptions{
        Scopes: []string{"https://redis.azure.com/.default"},
    },
})
```

### Any azcore.TokenCredential
Use `NewTokenCredentialCredentialsProvider` when none of the built-in providers creates the credential you need. For example, `DefaultAzureCredential` always uses the identity in `AZURE_CLIENT_ID`. To use Workload Identity with a different identity federated to the same service account, pass its client ID:
```go
provider, err := entraid.NewTokenCredentialCredentialsProvider(entraid.TokenCredentialCredentialsProviderOptions{
    TokenCredentialIdentityProviderOptions: identity.TokenCredentialIdentityProviderOptions{
        NewCredential: func() (azcore.TokenCredential, error) {
            return azidentity.NewWorkloadIdentityCredential(&azidentity.WorkloadIdentityCredentialOptions{
                ClientID: os.Getenv("REDIS_CLIENT_ID"),
            })
        },
        Scopes: []string{identity.RedisScopeDefault},
    },
})
```

### Shared Provider and Shutdown

Several clients share one provider, closing one client keeps the other working,
and the provider is closed last. See
[examples/entraid/provider_lifecycle](examples/entraid/provider_lifecycle) and
[Provider ownership and shutdown](#provider-ownership-and-shutdown).

### Advanced Usage with Custom Identity Provider

This example shows how to implement your own IdentityProvider while leveraging our TokenManager and StreamingCredentialsProvider. This is useful when you need to authenticate with a custom token source but want to benefit from our token management and streaming capabilities.

```go
package main

import (
    "context"
    "fmt"
    "log"
    "os"
    "strings"
    "time"

    "github.com/redis/go-redis-entraid/entraid"
    "github.com/redis/go-redis-entraid/entraid/identity"
    "github.com/redis/go-redis-entraid/entraid/manager"
    "github.com/redis/go-redis-entraid/entraid/shared"
    "github.com/redis/go-redis/v9"
)

// CustomIdentityProvider implements the IdentityProvider interface
type CustomIdentityProvider struct {
    // Add any fields needed for your custom authentication
    tokenEndpoint string
    clientID      string
    clientSecret  string
}

// RequestToken implements the IdentityProvider interface
func (p *CustomIdentityProvider) RequestToken(ctx context.Context) (shared.IdentityProviderResponse, error) {
    // Implement your custom token retrieval logic here
    // This could be calling your own auth service, using a different auth protocol, etc.
    
    // For this example, we'll simulate getting a JWT token
    token := "your.jwt.token"
    
    // Create a response using NewIDPResponse
    return shared.NewIDPResponse(shared.ResponseTypeRawToken, token)
}

func main() {
    // Create your custom identity provider
    customProvider := &CustomIdentityProvider{
        tokenEndpoint: "https://your-auth-endpoint.com/token",
        clientID:      os.Getenv("CUSTOM_CLIENT_ID"),
        clientSecret:  os.Getenv("CUSTOM_CLIENT_SECRET"),
    }

    // Create token manager with your custom provider
    tokenManager, err := manager.NewTokenManager(customProvider, manager.TokenManagerOptions{
        // Configure token refresh behavior
        ExpirationRefreshRatio: 0.7,
        LowerRefreshBound:     time.Second * 10,
        RetryOptions: manager.RetryOptions{
            MaxAttempts:        3,
            InitialDelay:       time.Second,
            MaxDelay:          time.Second * 10,
            BackoffMultiplier: 2.0,
            IsRetryable: func(err error) bool {
                return strings.Contains(err.Error(), "network error") ||
                    strings.Contains(err.Error(), "timeout")
            },
        },
        RequestTimeout: time.Second * 30,
    })
    if err != nil {
        log.Fatalf("Failed to create token manager: %v", err)
    }

    // Create credentials provider using our StreamingCredentialsProvider
    provider, err := entraid.NewCredentialsProvider(tokenManager, entraid.CredentialsProviderOptions{
        // Add any additional options needed
        OnReAuthenticationError: func(err error) error {
            log.Printf("Re-authentication error: %v", err)
            return err
        },
    })
    if err != nil {
        log.Fatalf("Failed to create credentials provider: %v", err)
    }

    // Create Redis client with your custom provider
    client := redis.NewClient(&redis.Options{
        Addr: os.Getenv("REDIS_ENDPOINT"),
        StreamingCredentialsProvider: provider,
    })
    defer client.Close()

    // Test the connection
    ctx := context.Background()
    if err := client.Ping(ctx).Err(); err != nil {
        log.Fatalf("Failed to connect to Redis: %v", err)
    }
    log.Println("Connected to Redis with custom identity provider!")
}
```

Key points about this implementation:

1. **Custom Identity Provider**:
   - Implements the `IdentityProvider` interface with `RequestToken` method
   - Returns a response using `shared.NewIDPResponse` with `ResponseTypeRawToken`
   - Handles your custom authentication logic

2. **Token Management**:
   - Uses our `TokenManager` for automatic token refresh
   - Benefits from our retry mechanisms
   - Handles token caching and lifecycle
   - Configurable refresh timing and retry behavior

3. **Streaming Credentials**:
   - Uses our `StreamingCredentialsProvider` for Redis integration
   - Handles connection authentication
   - Manages token streaming to Redis

4. **Error Handling**:
   - Implements proper error handling
   - Uses our error callback mechanisms
   - Provides logging and monitoring hooks

This approach gives you the flexibility of custom authentication while benefiting from our robust token management and Redis integration features.

## Testing

### Unit Testing
```go
func TestManagedIdentityProvider(t *testing.T) {
    // Create test provider
    provider, err := entraid.NewManagedIdentityCredentialsProvider(entraid.ManagedIdentityCredentialsProviderOptions{
        CredentialsProviderOptions: entraid.CredentialsProviderOptions{},
        ManagedIdentityProviderOptions: identity.ManagedIdentityProviderOptions{
            UserAssignedObjectID: "test-managed-id",
            ManagedIdentityType:  identity.UserAssignedObjectID,
            Scopes:               []string{identity.RedisScopeDefault},
        },
    })
    if err != nil {
        t.Fatalf("Failed to create provider: %v", err)
    }

    // Test token retrieval
    response, err := provider.RequestToken(context.Background())
    if err != nil {
        t.Fatalf("Failed to get token: %v", err)
    }

    // Check response type and get token
    switch response.Type() {
    case shared.ResponseTypeRawToken:
        token, err := response.(shared.RawTokenIDPResponse).RawToken()
        if err != nil {
            t.Fatalf("Failed to get raw token: %v", err)
        }
        if token == "" {
            t.Error("Expected non-empty token")
        }
    default:
        t.Errorf("Unexpected response type: %s", response.Type())
    }
}
```

### Integration Testing
```go
func TestRedisConnection(t *testing.T) {
    // Create provider
    provider, err := entraid.NewManagedIdentityCredentialsProvider(entraid.ManagedIdentityCredentialsProviderOptions{
        CredentialsProviderOptions: entraid.CredentialsProviderOptions{},
        ManagedIdentityProviderOptions: identity.ManagedIdentityProviderOptions{
            UserAssignedObjectID: os.Getenv("AZURE_USER_ASSIGNED_MANAGED_ID"),
            ManagedIdentityType:  identity.UserAssignedObjectID,
            Scopes:               []string{identity.RedisScopeDefault},
        },
    })
    if err != nil {
        t.Fatalf("Failed to create provider: %v", err)
    }

    // Create Redis client
    client := redis.NewClient(&redis.Options{
        Addr: os.Getenv("REDIS_ENDPOINT"),
        StreamingCredentialsProvider: provider,
    })
    defer client.Close()

    // Test connection
    ctx := context.Background()
    if err := client.Ping(ctx).Err(); err != nil {
        t.Fatalf("Failed to connect to Redis: %v", err)
    }
}
```

## FAQ

### Q: How do I handle token expiration?
A: The library handles token expiration automatically. Tokens are refreshed when they reach 70% of their lifetime (configurable via `ExpirationRefreshRatio`). You can also set a minimum time before expiration to trigger refresh using `LowerRefreshBound`. The token manager will automatically handle token refresh and caching.

### Q: How do I handle connection failures?
A: The library includes built-in retry mechanisms in the TokenManager. You can configure retry behavior using `RetryOptions`:
```go
RetryOptions: manager.RetryOptions{
    MaxAttempts:        3,
    InitialDelay:       time.Second,
    MaxDelay:          time.Second * 10,
    BackoffMultiplier: 2.0,
    IsRetryable: func(err error) bool {
        return strings.Contains(err.Error(), "network error") ||
            strings.Contains(err.Error(), "timeout")
    },
}
```

### Q: What happens if token refresh fails?
A: While Redis connections use the provider, the library retries according to `RetryOptions`. If all attempts fail, or the error is not retryable, the error is reported to the client and a new round starts after `MaxDelay`, or after `InitialDelay` if that is longer. If the cached token has more than one second of validity left, the provider returns it to new connections without waiting for the refresh. This helps during a token issuance outage only if Redis can still validate the token. Without a usable cached token, a new connection waits for the token request and can fail or time out. You can customize the retry behavior by:
1. Setting the maximum number of attempts
2. Configuring the initial and maximum delay between retries using `time.Duration` values
3. Setting the backoff multiplier for exponential backoff
4. Providing a custom function to determine which errors are retryable

### Q: How do I implement custom authentication?
A: You can create a custom identity provider by implementing the `IdentityProvider` interface:
```go
type IdentityProvider interface {
    // RequestToken requests a token from the identity provider.
    // The context is passed to the request to allow for cancellation and timeouts.
    // It returns the token, the expiration time, and an error if any.
    RequestToken(ctx context.Context) (IdentityProviderResponse, error)
}
```

The response types are defined as constants:
```go
const (
    // ResponseTypeAuthResult is the type of the auth result.
    ResponseTypeAuthResult = "AuthResult"
    // ResponseTypeAccessToken is the type of the access token.
    ResponseTypeAccessToken = "AccessToken"
    // ResponseTypeRawToken is the type of the response when you have a raw string.
    ResponseTypeRawToken = "RawToken"
)
```

The `IdentityProviderResponse` interface and related interfaces provide methods to access the authentication result:
```go
// IdentityProviderResponse is the base interface that defines the type method
type IdentityProviderResponse interface {
    // Type returns the type of identity provider response
    Type() string
}

// AuthResultIDPResponse defines the method for getting the auth result
type AuthResultIDPResponse interface {
    // AuthResult returns the Microsoft Authentication Library AuthResult.
    // Returns ErrAuthResultNotFound if the auth result is not set.
    AuthResult() (public.AuthResult, error)
}

// AccessTokenIDPResponse defines the method for getting the access token
type AccessTokenIDPResponse interface {
    // AccessToken returns the Azure SDK AccessToken.
    // Returns ErrAccessTokenNotFound if the access token is not set.
    AccessToken() (azcore.AccessToken, error)
}

// RawTokenIDPResponse defines the method for getting the raw token
type RawTokenIDPResponse interface {
    // RawToken returns the raw token string.
    // Returns ErrRawTokenNotFound if the raw token is not set.
    RawToken() (string, error)
}
```

You can create a new response using the `NewIDPResponse` function:
```go
// NewIDPResponse creates a new auth result based on the type provided.
// Type can be either AuthResult, AccessToken, or RawToken.
// Second argument is the result of the type provided in the first argument.
func NewIDPResponse(responseType string, result interface{}) (IdentityProviderResponse, error)
```

Here's an example of how to use these types in a custom identity provider:
```go
type CustomIdentityProvider struct {
    tokenEndpoint string
    clientID      string
    clientSecret  string
}

func (p *CustomIdentityProvider) RequestToken(ctx context.Context) (shared.IdentityProviderResponse, error) {
    // Get the token from your custom auth service
    token, err := p.getTokenFromCustomService()
    if err != nil {
        return nil, err
    }

    // Create a response based on the token type
    switch token.Type {
    case "jwt":
        return shared.NewIDPResponse(shared.ResponseTypeRawToken, token.Value)
    case "access_token":
        return shared.NewIDPResponse(shared.ResponseTypeAccessToken, token.Value)
    case "auth_result":
        return shared.NewIDPResponse(shared.ResponseTypeAuthResult, token.Value)
    default:
        return nil, fmt.Errorf("unsupported token type: %s", token.Type)
    }
}

// Example usage:
func main() {
    provider := &CustomIdentityProvider{
        tokenEndpoint: "https://your-auth-endpoint.com/token",
        clientID:      os.Getenv("CUSTOM_CLIENT_ID"),
        clientSecret:  os.Getenv("CUSTOM_CLIENT_SECRET"),
    }

    response, err := provider.RequestToken(context.Background())
    if err != nil {
        log.Fatalf("Failed to get token: %v", err)
    }

    switch response.Type() {
    case shared.ResponseTypeRawToken:
        token, err := response.(shared.RawTokenIDPResponse).RawToken()
        if err != nil {
            log.Fatalf("Failed to get raw token: %v", err)
        }
        log.Printf("Got raw token: %s", token)

    case shared.ResponseTypeAccessToken:
        token, err := response.(shared.AccessTokenIDPResponse).AccessToken()
        if err != nil {
            log.Fatalf("Failed to get access token: %v", err)
        }
        log.Printf("Got access token: %s", token.Token)

    case shared.ResponseTypeAuthResult:
        result, err := response.(shared.AuthResultIDPResponse).AuthResult()
        if err != nil {
            log.Fatalf("Failed to get auth result: %v", err)
        }
        log.Printf("Got auth result: %s", result.AccessToken)
    }
}
```

### Q: Can I customize how token responses are parsed?
A: Yes, you can provide a custom `IdentityProviderResponseParser` in the `TokenManagerOptions`. This allows you to handle custom token formats or implement special parsing logic.

### Q: What's the difference between managed identity types?
A: There are three main types of managed identities in Azure:

1. **System Assigned Managed Identity**:
   - Automatically created and managed by Azure
   - Tied directly to a specific Azure resource (VM, App Service, etc.)
   - Cannot be shared between resources
   - Automatically deleted when the resource is deleted
   - Best for single-resource applications with dedicated identity

2. **User Assigned Managed Identity**:
   - Created and managed independently of resources
   - Can be assigned to multiple Azure resources
   - Has its own lifecycle independent of resources
   - Can be shared across multiple resources
   - Best for applications that need a shared identity or run across multiple resources

3. **Default Azure Identity**:
   - Uses environment-based authentication
   - Automatically tries multiple authentication methods in sequence:
     1. Environment variables
     2. Managed Identity
     3. Visual Studio Code
     4. Azure CLI
     5. Visual Studio
   - Best for development and testing environments
   - Provides flexibility during development without changing code

The choice between these types depends on your specific use case:
- Use System Assigned for single-resource applications
- Use User Assigned for shared identity scenarios
- Use Default Azure Identity for development and testing

## Error Handling

### Renewal outages

The built-in manager retries token acquisition in bounded exponential-backoff
rounds. Exhausting `MaxAttempts` does not stop background renewal: the next
round starts after `max(MaxDelay, InitialDelay)`, without requiring a reconnect.
`IsRetryable` controls retries within a round; non-retryable failures still reach
credential listeners immediately, and a later round may recover.

While the cached token is unexpired, retryable round exhaustion is reported by
the credentials provider through Go's default `log/slog` logger at warning level,
not through Redis credential listeners' `OnError`. Configure `slog.SetDefault`
to route these diagnostics. Custom manager listeners may implement
`manager.TokenRenewalErrorListener`; otherwise they retain the existing
`OnError` behavior. Diagnostic callbacks must return promptly.

Refresh deadlines are not expiration deadlines. Cached reads continue to use a
valid token during renewal outages, retaining the existing one-second minimum
remaining validity for new authentication. Expired cached tokens are not returned.
If renewal has not succeeded at actual expiration, the manager reports
`manager.ErrTokenExpired` through `OnError`, including during an outstanding
request or backoff. Recovery remains active while subscribed; provider shutdown
cancels it. This does not bypass Redis authentication or add password/key fallback.

The existing provider and token-manager interfaces and the Go 1.23 module
minimum are unchanged. Go 1.26 consumers require no API migration.

### Available Errors

The library provides several error types that you can check against:

```go
// Import the shared package to access error types
import "github.com/redis/go-redis-entraid/shared"

// Returned by Subscribe and SubscribeWithContext after the provider is closed:
//   entraid.ErrCredentialsProviderClosed

// Available error types:
var (
    // ErrInvalidIDPResponse is returned when the response from the identity provider is invalid
    ErrInvalidIDPResponse = shared.ErrInvalidIDPResponse

    // ErrInvalidIDPResponseType is returned when the response type is not supported
    ErrInvalidIDPResponseType = shared.ErrInvalidIDPResponseType

    // ErrAuthResultNotFound is returned when trying to get an AuthResult that is not set
    ErrAuthResultNotFound = shared.ErrAuthResultNotFound

    // ErrAccessTokenNotFound is returned when trying to get an AccessToken that is not set
    ErrAccessTokenNotFound = shared.ErrAccessTokenNotFound

    // ErrRawTokenNotFound is returned when trying to get a RawToken that is not set
    ErrRawTokenNotFound = shared.ErrRawTokenNotFound
)
```

### Error Handling Example

Here's how to handle errors when working with identity provider responses:

```go
// Example of handling different response types and their errors
response, err := identityProvider.RequestToken(ctx)
if err != nil {
    // Handle request error
    return err
}

switch response.Type() {
case shared.ResponseTypeAuthResult:
    authResult, err := response.(shared.AuthResultIDPResponse).AuthResult()
    if err != nil {
        if errors.Is(err, shared.ErrAuthResultNotFound) {
            // Handle missing auth result
        }
        return err
    }
    // Use authResult...

case shared.ResponseTypeAccessToken:
    accessToken, err := response.(shared.AccessTokenIDPResponse).AccessToken()
    if err != nil {
        if errors.Is(err, shared.ErrAccessTokenNotFound) {
            // Handle missing access token
        }
        return err
    }
    // Use accessToken...

case shared.ResponseTypeRawToken:
    rawToken, err := response.(shared.RawTokenIDPResponse).RawToken()
    if err != nil {
        if errors.Is(err, shared.ErrRawTokenNotFound) {
            // Handle missing raw token
        }
        return err
    }
    // Use rawToken...
}
```

### Response Types

The library supports three types of identity provider responses:

1. **AuthResult** (`ResponseTypeAuthResult`)
   - Contains Microsoft Authentication Library AuthResult
   - Returns `ErrAuthResultNotFound` if not set

2. **AccessToken** (`ResponseTypeAccessToken`)
   - Contains Azure SDK AccessToken
   - Returns `ErrAccessTokenNotFound` if not set

3. **RawToken** (`ResponseTypeRawToken`)
   - Contains raw token string
   - Returns `ErrRawTokenNotFound` if not set