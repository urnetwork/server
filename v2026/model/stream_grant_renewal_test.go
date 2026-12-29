// Stream grants across their endpoints' lease renewals, on the stand-in Redis
// (stream_authorization_outcome_test.go) and a fake clock: each endpoint's
// real lease renews and publishes its connection authority, and the test
// republishes the grant as connect's resident does, every 30 s and late.
package model

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// As connect's resident republishes its streams' grants.
const streamGrantRepublishInterval = 30 * time.Second

// The most a republication comes late here: the resident's sweep tick and
// its reads of the stream's records, with room to spare.
const streamGrantRepublishLateness = 2 * time.Second

// When a grant's receiver ends it: its deadline less the receiver's clock
// margin, or its lease from the mint, whichever comes first, as connect's
// stream manager admits a grant with a clock anchored at the mint.
func streamGrantReceiverEnd(mint time.Time, grant StreamAuthorization) time.Time {
	end := time.UnixMilli(grant.DeadlineUnixMillis).Add(-connect.StreamAuthorizationClockMargin)
	if lease := mint.Add(time.Duration(grant.LeaseMillis) * time.Millisecond); lease.Before(end) {
		end = lease
	}
	return end
}

// A tagged endpoint whose credential expires at expiresAt, admitted through
// its real lease with a check that always answers. retired gets the time the
// lease retires the transport at the credential's horizon.
func startStreamGrantEndpoint(t *testing.T, ctx context.Context, expiresAt time.Time, retired chan<- time.Time) (server.Id, *session.AuthorizationLease) {
	t.Helper()
	clientId, sessionId := server.NewId(), server.NewId()
	credential := session.NewByJwt(server.NewId(), server.NewId(), "grant-renewal", false, false).Client(server.NewId(), clientId)
	credential.SessionId = &sessionId
	credential.ExpiresAt = gojwt.NewNumericDate(expiresAt)
	answer := func(context.Context, *session.ByJwt) error { return nil }
	lease, err := session.Testing_StartConnectionAuthorizationLeaseWithAuthority(ctx, credential, server.NewId(), 1, nil, answer, func(code int) {
		if code != session.AuthorizationExpiredCloseCode {
			t.Errorf("a healthy lease retired its transport with %d", code)
		}
		retired <- time.Now()
	})
	if err != nil {
		t.Fatal(err)
	}
	return clientId, lease
}

// While both endpoints' leases renew, the resident's republications keep the
// stream granted without a gap, whatever the phase of the republications
// against the renewals, and each grant runs a full lease while the
// credentials' horizons are far. A grant that ended with its authority's
// renewal deadline would lapse here: the authority renews every 60 s to 90 s
// ahead, and the receiver ends a grant its clock margin early.
func TestStreamGrantDoesNotLapseWhileItsEndpointsRenew(t *testing.T) {
	defer session.Testing_SetRejectExpired(true)()
	newStreamTestRedis(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		start := time.Now()
		retired := make(chan time.Time, 2)
		clientA, leaseA := startStreamGrantEndpoint(t, ctx, start.Add(2*time.Hour), retired)
		defer leaseA.Close()
		clientB, leaseB := startStreamGrantEndpoint(t, ctx, start.Add(2*time.Hour), retired)
		defer leaseB.Close()
		streamId := server.NewId()
		if err := storeStreamParticipants(ctx, streamId, newStreamKey(clientA, clientB, nil)); err != nil {
			t.Fatal(err)
		}
		first, err := session.ReadConnectionAuthority(ctx, clientA, nil, start)
		if err != nil || first == nil {
			t.Fatal("endpoint A's lease published no authority", first, err)
		}

		// 40 republications, each 32 s after the last, cross every phase of
		// the 60 s renewals
		beyondRenewal := false
		for i := range 40 {
			mint := time.Now()
			grant, err := AuthorizeStream(ctx, streamId, mint)
			if err != nil || !grant.Allowed {
				t.Fatalf("republication %d at %s was refused: %+v %v", i, mint.Sub(start), grant, err)
			}
			next := mint.Add(streamGrantRepublishInterval + streamGrantRepublishLateness)
			if end := streamGrantReceiverEnd(mint, grant); !next.Before(end) {
				t.Fatalf("the grant of republication %d at %s lapses at %s, before the next at %s", i, mint.Sub(start), end.Sub(start), next.Sub(start))
			}
			if grant.LeaseMillis != uint32(session.AuthorizationLeaseDuration/time.Millisecond) || grant.DeadlineUnixMillis != mint.Add(session.AuthorizationLeaseDuration).UnixMilli() {
				t.Fatalf("republication %d at %s was shortened far from the horizons: %+v", i, mint.Sub(start), grant)
			}
			authority, err := session.ReadConnectionAuthority(ctx, clientA, nil, mint)
			if err != nil || authority == nil {
				t.Fatalf("at %s endpoint A's authority is not held: %v", mint.Sub(start), err)
			}
			beyondRenewal = beyondRenewal || authority.Deadline < grant.DeadlineUnixMillis
			time.Sleep(time.Until(next))
			synctest.Wait()
		}
		if !beyondRenewal {
			t.Error("no grant ran past its endpoint's renewal deadline, so the republications never crossed a renewal")
		}
		last, err := session.ReadConnectionAuthority(ctx, clientA, nil, time.Now())
		if err != nil || last == nil || last.Deadline < first.Deadline+(20*time.Minute).Milliseconds() {
			t.Fatal("endpoint A's lease did not keep renewing its authority", first, last, err)
		}
		select {
		case at := <-retired:
			t.Fatal("a lease retired its transport at", at.Sub(start))
		default:
		}
	})
}

// An endpoint's credential reaches its horizon while its lease renews: every
// grant, the resident's republications in the last lease before the horizon
// included, ends no later than the horizon, where the lease retires the
// authority; until then the stream stays granted without a gap, but for the
// receiver's clock margin before the horizon; after it the stream is
// withdrawn.
func TestStreamGrantRunsToItsEndpointCredentialHorizon(t *testing.T) {
	defer session.Testing_SetRejectExpired(true)()
	newStreamTestRedis(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		start := time.Now()
		retired := make(chan time.Time, 2)
		clientA, leaseA := startStreamGrantEndpoint(t, ctx, start.Add(4*time.Minute), retired)
		defer leaseA.Close()
		clientB, leaseB := startStreamGrantEndpoint(t, ctx, start.Add(2*time.Hour), retired)
		defer leaseB.Close()
		streamId := server.NewId()
		if err := storeStreamParticipants(ctx, streamId, newStreamKey(clientA, clientB, nil)); err != nil {
			t.Fatal(err)
		}
		authority, err := session.ReadConnectionAuthority(ctx, clientA, nil, start)
		if err != nil || authority == nil || authority.Horizon == 0 {
			t.Fatal("endpoint A's lease published no horizon", authority, err)
		}
		horizon := time.UnixMilli(authority.Horizon)
		if want := start.Add(4*time.Minute + 30*time.Second); !horizon.Equal(want) {
			t.Fatalf("endpoint A's horizon is %s, want %s", horizon.Sub(start), want.Sub(start))
		}

		capped := 0
		var retiredAt time.Time
		for i := 0; ; i += 1 {
			mint := time.Now()
			grant, err := AuthorizeStream(ctx, streamId, mint)
			if err != nil {
				t.Fatal(err)
			}
			if !mint.Before(horizon) {
				if grant.Allowed || grant.Outcome != StreamAuthorizationOutcomeWithdrawn {
					t.Fatalf("at %s, past endpoint A's horizon, the stream was not withdrawn: %+v", mint.Sub(start), grant)
				}
				break
			}
			if !grant.Allowed {
				t.Fatalf("republication %d at %s was refused before endpoint A's horizon: %+v", i, mint.Sub(start), grant)
			}
			if horizon.UnixMilli() < grant.DeadlineUnixMillis || horizon.Before(mint.Add(time.Duration(grant.LeaseMillis)*time.Millisecond)) {
				t.Fatalf("republication %d at %s runs %s past endpoint A's horizon", i, mint.Sub(start), time.UnixMilli(grant.DeadlineUnixMillis).Sub(horizon))
			}
			if mint.Add(session.AuthorizationLeaseDuration).Before(horizon) && grant.LeaseMillis != uint32(session.AuthorizationLeaseDuration/time.Millisecond) {
				t.Fatalf("republication %d at %s was shortened a full lease before the horizon: %+v", i, mint.Sub(start), grant)
			}
			if horizon.Before(mint.Add(session.AuthorizationLeaseDuration)) {
				capped += 1
			}
			next := mint.Add(streamGrantRepublishInterval + streamGrantRepublishLateness)
			want := next
			if margin := horizon.Add(-connect.StreamAuthorizationClockMargin); margin.Before(want) {
				want = margin
			}
			if end := streamGrantReceiverEnd(mint, grant); end.Before(want) {
				t.Fatalf("the grant of republication %d at %s lapses at %s, before %s", i, mint.Sub(start), end.Sub(start), want.Sub(start))
			}
			time.Sleep(time.Until(next))
			synctest.Wait()
			select {
			case retiredAt = <-retired:
			default:
			}
		}
		if capped < 2 {
			t.Errorf("only %d republications came within a lease of the horizon", capped)
		}
		if retiredAt.IsZero() || retiredAt.Before(horizon) {
			t.Fatalf("endpoint A's lease retired at %s, want its horizon %s", retiredAt.Sub(start), horizon.Sub(start))
		}
		if retiredAt.After(horizon.Add(time.Second)) {
			t.Fatalf("endpoint A's lease retired at %s, more than a second after its horizon %s", retiredAt.Sub(start), horizon.Sub(start))
		}
	})
}
