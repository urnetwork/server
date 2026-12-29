package oauth

// Per-caller rate limiting for the authorization server's writable endpoints.
//
// Dynamic client registration is openly writable by design (rfc 7591): anyone
// can POST a metadata document and get a client id. Without a limit that is a
// free way to fill the client table. The oauth spec deprecates dcr in favor of
// client id metadata documents precisely because it is awkward to operate, but
// we support it for clients that predate cimd, so it needs a bound.
//
// A client id metadata document registers a client too, and is fetched from a
// url the caller names: any request to the token, revocation, consent or
// approval endpoint that names a client id no row holds (or whose row has gone
// stale, or whose host keeps failing) makes this server fetch it and store a
// row. So each fetch is metered against the caller the same way. A client's
// own users meet its cached row; only a caller naming new documents, or one
// whose document host keeps failing, spends the budget.
//
// Counter ownership and infrastructure exclusions live in server/ip_ratelimit.go
// so every writable route follows the same address-family and bypass rules.
//
// It differs in one way, deliberately: connect DELAYS a caller over the limit,
// because a connection can afford to wait. An http endpoint cannot -- holding
// the request open is itself the resource being exhausted -- so this rejects
// and the handler answers 429.

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

func DefaultRateLimitSettings() *RateLimitSettings {
	return &RateLimitSettings{
		// dcr is a setup-time call: a legitimate client registers once and
		// reuses the id, so even a handful an hour is generous
		RegistrationBurstDuration: 1 * time.Hour,
		RegistrationBurstCount:    20,
		// a client id metadata document is cached for cimdCacheDuration, so
		// a caller fetches one only when it names a client new to the server
		CimdFetchBurstDuration: 1 * time.Hour,
		CimdFetchBurstCount:    20,
	}
}

type RateLimitSettings struct {
	RegistrationBurstDuration time.Duration
	RegistrationBurstCount    int
	CimdFetchBurstDuration    time.Duration
	CimdFetchBurstCount       int
}

var rateLimitSettings = DefaultRateLimitSettings()

// Reports whether a registration from this caller is within the limit.
//
// A redis failure allows the request. The limit protects a table from being
// filled, not a secret from being guessed, so failing open on an infrastructure
// outage is the right trade: refusing every registration because redis blipped
// would be a worse outage than the abuse it prevents.
func AllowRegistration(ctx context.Context, clientAddress string) bool {
	result, err := server.CheckRateLimitWindow(
		ctx,
		clientAddress,
		server.RateLimitWindowSettings{
			Namespace: "oauth",
			Name:      "registration",
			Duration:  rateLimitSettings.RegistrationBurstDuration,
			Limit:     int64(rateLimitSettings.RegistrationBurstCount),
		},
	)
	if err != nil {
		// A malformed address cannot be safely metered. A Redis failure still
		// fails open because this protects table growth, not authentication.
		if _, parseErr := server.NewRateLimitClient(clientAddress); parseErr != nil {
			return false
		}
		glog.Errorf("[oauth]rate limit unavailable, allowing: %s\n", err)
		return true
	}
	if !result.Allowed {
		if glog.V(1) {
			glog.Infof("[oauth]registration rate limit @%d\n", result.Count)
		}
	}
	return result.Allowed
}

// A client id metadata document fetch over its caller's limit.
var ErrCimdFetchLimited = errors.New("client id metadata document fetch rate limited")

type cimdFetchCallerKey struct{}

// Returns ctx whose client id metadata document fetches are metered against
// the caller's address. The http handlers set it; a fetch under a context with
// no caller (an internal one) is not metered.
func withCimdFetchCaller(ctx context.Context, clientAddress string) context.Context {
	return context.WithValue(ctx, cimdFetchCallerKey{}, clientAddress)
}

// Reports whether a fetch under ctx is within its caller's limit. Fails open
// on a redis failure, as registration does, and refuses a caller whose
// address cannot be metered.
func allowCimdFetch(ctx context.Context) bool {
	clientAddress, ok := ctx.Value(cimdFetchCallerKey{}).(string)
	if !ok {
		return true
	}
	result, err := server.CheckRateLimitWindow(
		ctx,
		clientAddress,
		server.RateLimitWindowSettings{
			Namespace: "oauth",
			Name:      "cimd_fetch",
			Duration:  rateLimitSettings.CimdFetchBurstDuration,
			Limit:     int64(rateLimitSettings.CimdFetchBurstCount),
		},
	)
	if err != nil {
		if _, parseErr := server.NewRateLimitClient(clientAddress); parseErr != nil {
			return false
		}
		glog.Errorf("[oauth]rate limit unavailable, allowing a metadata fetch: %s\n", err)
		return true
	}
	if !result.Allowed {
		if glog.V(1) {
			glog.Infof("[oauth]metadata fetch rate limit @%d\n", result.Count)
		}
	}
	return result.Allowed
}

// The window a caller over the fetch limit must wait out, for the Retry-After
// header.
func cimdFetchRetryAfterSeconds() string {
	return strconv.Itoa(int(rateLimitSettings.CimdFetchBurstDuration / time.Second))
}
