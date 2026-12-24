// A stream grant never outlives the connection authority it was minted under,
// at the end of an endpoint credential's acceptance.
package model

import (
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// An endpoint whose credential reaches its horizon within one grant's lease
// has a connection authority that ends there: its lease caps every renewal at
// the horizon, and at the horizon retires the transport and the authority. A
// grant minted before then, and the resident's republication 30 s later, must
// end no later than that authority. Both endpoints are admitted through their
// real leases, whose checks read the session store, and the grants are read
// as a resident reads them, at explicit times.
func TestStreamGrantNeverOutlivesItsEndpointCredentialHorizon(t *testing.T) {
	defer session.Testing_SetRejectExpired(true)()
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		network, user := server.NewId(), server.NewId()
		deviceA, deviceB, clientA, clientB := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, network, "grant-horizon", user)
		Testing_CreateDevice(ctx, network, deviceA, clientA, "a", "test")
		Testing_CreateDevice(ctx, network, deviceB, clientB, "b", "test")
		a := session.NewByJwt(network, user, "grant-horizon", false, false).Client(deviceA, clientA)
		b := session.NewByJwt(network, user, "grant-horizon", false, false).Client(deviceB, clientB)
		sidA, sidB := server.NewId(), server.NewId()
		a.SessionId, b.SessionId = &sidA, &sidB
		// A's credential expires in 30 s, so with the clock leeway its horizon
		// is about a minute away, within one grant's lease
		a.ExpiresAt = gojwt.NewNumericDate(now.Add(30 * time.Second))
		for _, credential := range []*session.ByJwt{a, b} {
			if _, err := session.RegisterNetworkSession(ctx, credential, "password", nil, false, now); err != nil {
				t.Fatal(err)
			}
		}
		closes := make(chan int, 2)
		leaseA, err := session.StartConnectionAuthorizationLease(ctx, a, server.NewId(), 1, nil, func(code int) { closes <- code })
		if err != nil {
			t.Fatal(err)
		}
		defer leaseA.Close()
		leaseB, err := session.StartConnectionAuthorizationLease(ctx, b, server.NewId(), 1, nil, func(code int) { closes <- code })
		if err != nil {
			t.Fatal(err)
		}
		defer leaseB.Close()

		authorityA, err := session.ReadConnectionAuthority(ctx, clientA, nil, now)
		if err != nil || authorityA == nil {
			t.Fatal("endpoint A's lease published no authority", authorityA, err)
		}
		// the lease never renews it past its horizon
		end := authorityA.Deadline
		if now.Add(session.AuthorizationLeaseDuration).UnixMilli() <= end {
			t.Fatalf("endpoint A's authority ends %d ms after now, not within a grant's lease", end-now.UnixMilli())
		}

		streamId := server.NewId()
		if err := storeStreamParticipants(ctx, streamId, newStreamKey(clientA, clientB, nil)); err != nil {
			t.Fatal(err)
		}
		// the grant, then the resident's republication of it
		for _, mint := range []time.Time{now, now.Add(30 * time.Second)} {
			grant, err := AuthorizeStream(ctx, streamId, mint)
			if err != nil || !grant.Allowed || grant.Legacy {
				t.Fatal("the stream was not granted while both authorities hold", grant, err)
			}
			if end < grant.DeadlineUnixMillis {
				t.Fatalf("a grant minted %d ms before endpoint A's authority ends runs %d ms past it", end-mint.UnixMilli(), grant.DeadlineUnixMillis-end)
			}
			if end < mint.UnixMilli()+int64(grant.LeaseMillis) {
				t.Fatalf("a grant minted %d ms before endpoint A's authority ends has a lease of %d ms", end-mint.UnixMilli(), grant.LeaseMillis)
			}
		}

		// at the horizon the lease retires the transport and the authority
		leaseA.Testing_Expire(time.UnixMilli(end))
		select {
		case code := <-closes:
			if code != session.AuthorizationExpiredCloseCode {
				t.Fatalf("endpoint A's transport closed with %d, want %d", code, session.AuthorizationExpiredCloseCode)
			}
		default:
			t.Fatal("endpoint A's lease did not retire at its horizon")
		}
		retired, err := AuthorizeStream(ctx, streamId, time.UnixMilli(end))
		if err != nil || retired.Allowed || retired.Outcome != StreamAuthorizationOutcomeWithdrawn {
			t.Fatal("the stream was not withdrawn with endpoint A's authority", retired, err)
		}
	})
}
