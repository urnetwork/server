package controller

import (
	"bytes"
	"context"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The ingest classifies the probed exit address with the ARIN database and
// stores the class beside the address's keyed hash, in the same write, with
// the database's build epoch: the residential lock's evidence of where a
// provider's traffic actually leaves. Each probe replaces it, a classifier
// that cannot answer leaves the address unclassified, and the address itself
// is still never stored.
func TestSubmitProviderEgressLocationStoresTheEgressClass(t *testing.T) {
	requireGeoLite2Database(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{5}, 32))()
		var mutex sync.Mutex
		class, epoch := model.ProviderEgressClassResidential, int64(1_764_000_000)
		classified := []netip.Addr{}
		defer Testing_SetProviderEgressClassifier(func(addr netip.Addr) (string, int64) {
			mutex.Lock()
			defer mutex.Unlock()
			classified = append(classified, addr)
			return class, epoch
		})()
		ctx := context.Background()
		clientId := testEgressProvider(ctx)
		// a connection without ARIN flags, as the rollup writes it
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_client_location_reliability (client_id, update_block_number) VALUES ($1, 1)`,
				clientId,
			))
		})
		admitted := func() bool {
			admitted, err := model.ResidentialExitClientIds(ctx, []server.Id{clientId}, server.NowUtc())
			connect.AssertEqual(t, err, nil)
			return admitted[clientId]
		}

		read := func() (egressClass string, classEpoch int64, classObservedAt time.Time, keyObservedAt time.Time) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT egress_class, egress_class_epoch, egress_class_observed_at, egress_key_observed_at
						FROM provider_egress_location
						WHERE client_id = $1
					`,
					clientId,
				).Scan(&egressClass, &classEpoch, &classObservedAt, &keyObservedAt))
			})
			return
		}
		submit := func(observedAt time.Time) {
			_, err := SubmitProviderEgressLocation(ctx, &SubmitProviderEgressLocationArgs{
				ClientId:   clientId,
				ExitIp:     testEgressCityExitIp,
				ObservedAt: observedAt,
			})
			connect.AssertEqual(t, err, nil)
		}

		observedAt := server.NowUtc().Add(-time.Minute)
		submit(observedAt)
		egressClass, classEpoch, classObservedAt, keyObservedAt := read()
		connect.AssertEqual(t, egressClass, model.ProviderEgressClassResidential)
		connect.AssertEqual(t, classEpoch, int64(1_764_000_000))
		connect.AssertEqual(t, classObservedAt.Equal(keyObservedAt), true)
		connect.AssertEqual(t, classified, []netip.Addr{netip.MustParseAddr(testEgressCityExitIp)})
		connect.AssertEqual(t, admitted(), true)

		// the next probe finds the address in hosting space
		mutex.Lock()
		class, epoch = model.ProviderEgressClassExcluded, 1_764_100_000
		mutex.Unlock()
		submit(observedAt.Add(30 * time.Second))
		egressClass, classEpoch, _, _ = read()
		connect.AssertEqual(t, egressClass, model.ProviderEgressClassExcluded)
		connect.AssertEqual(t, classEpoch, int64(1_764_100_000))

		// an older probe replayed late changes nothing
		mutex.Lock()
		class = model.ProviderEgressClassResidential
		mutex.Unlock()
		submit(observedAt.Add(-time.Minute))
		egressClass, _, _, _ = read()
		connect.AssertEqual(t, egressClass, model.ProviderEgressClassExcluded)

		// the lock admits the provider only while the stored class is residential
		connect.AssertEqual(t, admitted(), false)

		if text := testEgressLocationRowText(ctx, clientId); strings.Contains(text, testEgressCityExitIp) {
			t.Fatalf("the stored row holds the exit address: %s", text)
		}
	})
}

// The production classifier never panics the ingest and never calls an
// address residential without a database that says so: an address the
// process cannot classify is stored unclassified.
func TestClassifyProviderEgressFailsUnclassified(t *testing.T) {
	// a documentation address: whatever database this process opened, or
	// none, it is not a verified subscriber
	egressClass, epoch := classifyProviderEgress(netip.MustParseAddr("192.0.2.1"))
	connect.AssertEqual(t, egressClass == model.ProviderEgressClassResidential, false)
	if egressClass == model.ProviderEgressClassUnclassified {
		connect.AssertEqual(t, epoch, int64(0))
	}
}
