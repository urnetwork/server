package connect

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A renewal of the connection authority that is on its way to Redis when the
// transport ends must not leave the retired authority published. The test
// holds the lease's next renewal publication, ends the transport, waits until
// the transport's handler has returned (its authority retired), then lets the
// held publication reach Redis. The connection's authority must stay retired.
func TestConnectH3RenewalAtTransportEndCannotRepublishRetiredAuthority(t *testing.T) {
	testConnectRenewalAtTransportEndCannotRepublishRetiredAuthority(t, "h3")
}

// The same race on the H1 transport, as a guard: both transports end their
// connection authority through the lease.
func TestConnectH1RenewalAtTransportEndCannotRepublishRetiredAuthority(t *testing.T) {
	testConnectRenewalAtTransportEndCannotRepublishRetiredAuthority(t, "h1plus")
}

func testConnectRenewalAtTransportEndCannotRepublishRetiredAuthority(t *testing.T, carrier string) {
	environment := server.DefaultTestEnv()
	environment.RerunCount = 0
	environment.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		leases := make(chan *session.AuthorizationLease, 1)
		// the renewal's publication reached the interposer, and waits
		held := make(chan struct{}, 1)
		release := make(chan struct{})
		published := make(chan error, 1)
		ended := make(chan server.Id, 4)
		env := testing_newPeerDiscoveryEnvWithAllSettings(ctx, t, nil, func(settings *ConnectHandlerSettings) {
			settings.testingAfterAuthorizationLease = func(_ *session.ByJwt, lease *session.AuthorizationLease) {
				first := true
				lease.Testing_InterposePublish(func(publish func(context.Context, time.Time) error) func(context.Context, time.Time) error {
					return func(ctx context.Context, deadline time.Time) error {
						// only the lease's own goroutine publishes renewals
						if !first {
							return publish(ctx, deadline)
						}
						first = false
						held <- struct{}{}
						<-release
						// The publication was already sent when the transport
						// ended: a command on its way to Redis is not called
						// back by its caller's cancellation.
						publishCtx, publishCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
						defer publishCancel()
						err := publish(publishCtx, deadline)
						published <- err
						return err
					}
				})
				leases <- lease
			}
			settings.testingConnectionEnded = func(clientId server.Id) {
				ended <- clientId
			}
		})
		defer env.Close()

		claims, token := admissionSessionToken(t)
		clientId := *claims.ClientId
		_, closeClient, err := dialSessionAdmission(ctx, env, carrier, token, "")
		if err != nil {
			if closeClient != nil {
				closeClient()
			}
			t.Fatal(err)
		}
		var lease *session.AuthorizationLease
		select {
		case lease = <-leases:
		case <-ctx.Done():
			t.Fatal("the transport admitted no lease")
		}
		if authority := readTestConnectionAuthority(ctx, t, clientId); authority == nil {
			t.Fatal("the admitted transport published no connection authority")
		}

		// a renewal passes its check and its publication is on its way
		lease.Recheck()
		select {
		case <-held:
		case <-ctx.Done():
			t.Fatal("the lease did not renew its authority")
		}

		closeClient()
		select {
		case endedClientId := <-ended:
			if endedClientId != clientId {
				t.Fatal("another connection ended", endedClientId)
			}
		case <-ctx.Done():
			t.Fatal("the transport did not end")
		}
		if authority := readTestConnectionAuthority(ctx, t, clientId); authority != nil {
			t.Fatal("the ended transport left its connection authority published", authority.Generation)
		}

		close(release)
		select {
		case err := <-published:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("the held renewal did not publish")
		}
		if authority := readTestConnectionAuthority(ctx, t, clientId); authority != nil {
			t.Fatal("a renewal in flight at the transport's end republished its retired connection authority", authority.Generation)
		}
	})
}

func readTestConnectionAuthority(ctx context.Context, t testing.TB, clientId server.Id) *session.ConnectionAuthority {
	t.Helper()
	authority, err := session.ReadConnectionAuthority(ctx, clientId, nil, server.NowUtc())
	if err != nil {
		t.Fatal(err)
	}
	return authority
}
