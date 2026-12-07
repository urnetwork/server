package controller

import (
	"bytes"
	"context"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The ingest stores the probed exit address's carrier beside its class, in
// the same write: the address's autonomous system and organization, and the
// ARIN database's mobile mark. Each probe replaces it, an older probe
// replayed late changes nothing, and the address itself is still never
// stored.
func TestSubmitProviderEgressLocationStoresTheCarrier(t *testing.T) {
	requireGeoLite2Database(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{5}, 32))()
		defer Testing_SetProviderEgressClassifier(func(addr netip.Addr) (string, int64) {
			return model.ProviderEgressClassResidential, 1_764_000_000
		})()
		var mutex sync.Mutex
		carrier := model.ProviderEgressCarrier{Asn: 64496, AsnOrg: "Synthetic Mobile", Mobile: true}
		looked := []netip.Addr{}
		defer Testing_SetProviderEgressCarrierLookup(func(addr netip.Addr) *model.ProviderEgressCarrier {
			mutex.Lock()
			defer mutex.Unlock()
			looked = append(looked, addr)
			lookedUp := carrier
			return &lookedUp
		})()
		ctx := context.Background()
		clientId := testEgressProvider(ctx)

		read := func() (asn int64, org string, mobile bool) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT egress_asn, egress_asn_org, egress_mobile FROM provider_egress_location WHERE client_id = $1`,
					clientId,
				).Scan(&asn, &org, &mobile))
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
		onCarrier := func(asn uint32) bool {
			admitted, err := model.ProviderCarrierClientIds(ctx, asn, []server.Id{clientId}, server.NowUtc())
			connect.AssertEqual(t, err, nil)
			return admitted[clientId]
		}

		observedAt := server.NowUtc().Add(-time.Minute)
		submit(observedAt)
		asn, org, mobile := read()
		connect.AssertEqual(t, asn, int64(64496))
		connect.AssertEqual(t, org, "Synthetic Mobile")
		connect.AssertEqual(t, mobile, true)
		connect.AssertEqual(t, looked, []netip.Addr{netip.MustParseAddr(testEgressCityExitIp)})
		connect.AssertEqual(t, onCarrier(64496), true)

		// the next probe finds the address on a fixed network
		mutex.Lock()
		carrier = model.ProviderEgressCarrier{Asn: 64497, AsnOrg: "Synthetic Fixed", Mobile: false}
		mutex.Unlock()
		submit(observedAt.Add(30 * time.Second))
		asn, org, mobile = read()
		connect.AssertEqual(t, asn, int64(64497))
		connect.AssertEqual(t, org, "Synthetic Fixed")
		connect.AssertEqual(t, mobile, false)
		connect.AssertEqual(t, onCarrier(64496), false)
		connect.AssertEqual(t, onCarrier(64497), false)

		// an older probe replayed late changes nothing
		mutex.Lock()
		carrier = model.ProviderEgressCarrier{Asn: 64496, AsnOrg: "Synthetic Mobile", Mobile: true}
		mutex.Unlock()
		submit(observedAt.Add(-time.Minute))
		asn, _, mobile = read()
		connect.AssertEqual(t, asn, int64(64497))
		connect.AssertEqual(t, mobile, false)

		if text := testEgressLocationRowText(ctx, clientId); strings.Contains(text, testEgressCityExitIp) {
			t.Fatalf("the stored row holds the exit address: %s", text)
		}
	})
}

// The production lookup never panics the ingest: an address no database
// places is announced by no system and on no mobile network, which no carrier
// filter matches.
func TestLookupProviderEgressCarrierFailsEmpty(t *testing.T) {
	// a documentation address: whatever databases this process opened, or
	// none, it has no autonomous system
	carrier := lookupProviderEgressCarrier(netip.MustParseAddr("192.0.2.1"))
	connect.AssertEqual(t, carrier != nil, true)
	connect.AssertEqual(t, carrier.Asn, uint32(0))
	connect.AssertEqual(t, carrier.AsnOrg, "")
}
