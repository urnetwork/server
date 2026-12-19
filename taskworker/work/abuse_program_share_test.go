// The hourly scanner sees live share leases independently of grants.
// All hostnames are synthetic and only the fake threat API is used.
package work

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// One confirmed share and one unconfirmed sibling on the same network
// exercise both host isolation and the second hourly pass.
func TestAbuseScanHitKillsShareHost(t *testing.T) {
	requireAbuseScanStore(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		pushTestAbuseScanConfig(t, testAbuseScanConfig)
		network, label := newTestAbuseScanZone(t, ctx)
		setTestAbuseScanPublished(t, nil, label)
		const first = "programs-xzc4wjqf"
		const second = "programs-xzc4wjqf.design"
		model.SetTlsLiveNamesSource(func(ctx context.Context, id server.Id) ([]string, error) {
			if id != network {
				return nil, nil
			}
			return []string{"tls/443/" + first, "tls/443/" + second}, nil
		})
		zone := "." + label + "." + testAbuseScanRoot
		clock := newTestAbuseScanClock(server.NowUtc())
		api := newTestAbuseWebRiskApi(clock.now)
		api.list(server.WebRiskThreatTypeSocialEngineering, first+zone+"/")
		api.listPrefix(server.WebRiskThreatTypeSocialEngineering, second+zone+"/")
		scan := newAbuseWebRiskScan(testAbuseWebRiskSettings(), testAbuseWebRiskDeps(clock, api, defaultAbuseScanIntake()))
		for pass := range 2 {
			result := scan.run(ctx)
			if result.Idle || result.Failed || result.More || result.ConfirmedCount != 1 ||
				result.NameCount != 2 || result.ActedCount != 1-pass || result.ReportedCount != 1 {
				t.Fatalf("share scan pass %d: %+v", pass, result)
			}
			if testAbuseScanKillCount(t, ctx, first+zone) != 1 ||
				testAbuseScanKillCount(t, ctx, second+zone) != 0 || testAbuseScanCaseCount(t, ctx) != 1 {
				t.Fatalf("pass %d did not isolate the one confirmed live share", pass)
			}
			clock.advance(time.Hour)
		}
	})
}
