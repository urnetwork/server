//go:build sidecar_pending

package dnshost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

// sidecartest.RunDnsRestoreStoreSuite on Postgres (D-TEST-2): labels through dns_label, open cases
// through abuse_case, admin events through network_admin_event, and the running and stopped
// authorities through dns_ns.
func TestRestoreStoreRunsItsSuite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		sidecartest.RunDnsRestoreStoreSuite(t, &sidecartest.DnsRestoreStoreSubject{
			Store: &RestoreStore{},
			NewRoot: func(ctx context.Context) (string, error) {
				id := server.NewId().String()
				root := "r" + strings.ReplaceAll(id[len(id)-12:], "-", "") + ".example."
				return root, model.EnsureDnsRoot(ctx, root)
			},
			NewNetwork: func(ctx context.Context, root string) (string, sidecar.Id, error) {
				networkId := server.NewId()
				model.Testing_CreateNetwork(ctx, networkId, "restore-"+strings.ReplaceAll(networkId.String()[24:], "-", ""), server.NewId())
				label, err := model.EnsureNetworkLabel(ctx, networkId, root)
				return label, sidecar.Id(networkId), err
			},
			OpenCase: func(ctx context.Context, networkId sidecar.Id) error {
				id := server.Id(networkId)
				var err error
				server.Tx(ctx, func(tx server.PgTx) {
					_, _, err = model.OpenAbuseCaseInTx(ctx, tx, &model.AbuseCaseArgs{
						NetworkId:     &id,
						Category:      model.AbuseCategoryPhishing,
						Target:        model.AbuseTarget{Kind: model.AbuseTargetKindHost, Name: "www.restore.example"},
						ReporterClass: model.AbuseReporterClassWebRisk,
						JoinKind:      model.AbuseJoinKindHost,
						JoinKey:       "www.restore.example",
					}, server.NowUtc(), model.DefaultAbuseSettings())
				})
				return err
			},
			AdminEventCount: func(ctx context.Context, networkId sidecar.Id, incidentId sidecar.Id) (int, error) {
				count := 0
				for _, event := range model.GetNetworkAdminEvents(ctx, server.Id(networkId), 0, 0) {
					if event.Action == model.AdminEventActionDnsRestore && event.TargetId != nil && *event.TargetId == server.Id(incidentId) {
						count += 1
					}
				}
				return count, nil
			},
		})
	})
}

// A sidecar.Logger that ends a run once the step logs that its restore transaction committed, so a test stops
// the step there with no clock: what follows is the wait for NS that never serve.
type restoreCancelLogger struct {
	cancel context.CancelFunc
}

// Discards.
func (self *restoreCancelLogger) Info(args ...any) {}

// Cancels the run at the step's commit line.
func (self *restoreCancelLogger) Infof(format string, args ...any) {
	if strings.Contains(fmt.Sprintf(format, args...), "lands at serial") {
		self.cancel()
	}
}

// Discards.
func (self *restoreCancelLogger) Warningf(format string, args ...any) {}

// Discards.
func (self *restoreCancelLogger) Errorf(format string, args ...any) {}

// No verbose level is on.
func (self *restoreCancelLogger) V(level int32) sidecar.Verbose {
	return sidecar.NewNoopLogger().V(level)
}

// NewRestoreStep reads every block's report from the store's own Redis (owner decision 808; QD-1458's sixth
// answer), and no SOA at the glue: an NS no block reports behind is stopped, and the restore lands above every
// block's served serial, one behind no NS the furthest ahead.
func TestNewRestoreStepReadsEveryBlocksReport(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		server.Testing_EnableKeyspaceNotifications(ctx)
		redis := sidecarhost.NewRedis(nil)
		store, err := NewStore(redis)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		root := edgeReportsTestRoot()
		settings, err := dnsservice.LoadDnsSettings([]byte(`roots: [` + strings.TrimSuffix(root, ".") + `]
ns: [ns1, ns2]
signatures_per_second: 500
rrl: {responses_per_second: 20}
tcp: {connections_per_source: 8}
root_records:
  ` + strings.TrimSuffix(root, ".") + `: {glue: {ns1: [192.0.2.53], ns2: [198.51.100.53]}}
`))
		if err != nil {
			t.Fatal(err)
		}
		reports, err := NewEdgeReports(redis)
		if err != nil {
			t.Fatal(err)
		}
		keep := time.Duration(settings.Api.EdgeReportKeepSeconds) * time.Second
		for _, entry := range []*dnsservice.DnsEdgeReport{
			{Format: dnsservice.DnsFormat, Host: "edge-b", Block: "g1", Ns: []string{"ns2"}, ServedSerial: 4000, ReportTime: server.NowUtc()},
			{Format: dnsservice.DnsFormat, Host: "edge-c", Block: "g1", ServedSerial: 5000, ReportTime: server.NowUtc()},
		} {
			if err := reports.RecordEdgeReport(ctx, root, entry, keep); err != nil {
				t.Fatal(err)
			}
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		step, err := NewRestoreStep(store, settings, nil, &restoreCancelLogger{cancel: cancel})
		if err != nil {
			t.Fatal(err)
		}
		if err := step.SetRestoring(ctx, root, true); err != nil {
			t.Fatal(err)
		}
		progress, err := step.Run(runCtx, root, sidecar.NewId())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the run ended with %v", err)
		}
		if want := 5000 + dnsservice.DnsRestoreSerialJump; progress.RestoreSerial != want {
			t.Errorf("restore serial %d, want %d", progress.RestoreSerial, want)
		}
		if !slices.Equal(progress.StoppedNs, []string{"ns1"}) {
			t.Errorf("stopped %v, want ns1, which no block reports behind", progress.StoppedNs)
		}
		if stopped, err := model.GetStoppedDnsNameServers(ctx, root); err != nil || !slices.Equal(stopped, []string{"ns1"}) {
			t.Errorf("dns_ns holds %v stopped: %v", stopped, err)
		}
	})
}
