//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/hex"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"google.golang.org/protobuf/proto"
)

type userNet5Checkpoint uint64

const (
	userNet5FirstSession userNet5Checkpoint = iota
	userNet5PolicyRestored
	userNet5ViewerReturned
	userNet5CheckpointCount
)

type userNet5Qualification struct {
	seed       uint64
	checkpoint userNet5Checkpoint
	chaos      bool
	checked    bool
	faults     int
	completed  bool
}

func readUserNet5Qualification(t testing.TB) *userNet5Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "fixture" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("NET-5 scheduling requires the fixture stack, an explicit chaos mode and a canonical decimal seed")
	}
	return &userNet5Qualification{
		seed: seed, checkpoint: userNet5Checkpoint(seed) % userNet5CheckpointCount, chaos: chaos == "1",
	}
}

// Keep the watch, signed share and each device's wire in place. Only full
// mode omits the phone at the existing platform gatherer seam before the
// same instance returns with new TXT. No cache is emptied by the fixture.
func (run *userNet5Qualification) checkResponder(t testing.TB, ctx context.Context, world *ItBridgeWorld,
	host, viewer *itBridgeDevice, viewerSdk *sdk.SidecarDiscovery, resolver netip.Addr,
	phone *sidecar.DaemonBridgeLanDevice, name, revision string, endpoint netip.AddrPort,
	publish func(name, revision string), checkPhone func(*sidecar.DaemonBridgeLanDevice, string, string) netip.AddrPort,
) {
	t.Helper()
	if run.checked || host.SidecarId() == viewer.SidecarId() || !host.t3.Sidecar().Admitted() || !viewer.t3.Sidecar().Admitted() {
		t.Fatal("NET-5 needs one checkpoint on distinct admitted fixture devices")
	}
	hostWire, viewerWire := host.currentWire(), viewer.currentWire()
	ruleId, err := hex.DecodeString(phone.RuleId)
	if err != nil {
		t.Fatal(err)
	}
	readRule := func() *sidecar.BridgeLedgerRule {
		t.Helper()
		step, cancel := context.WithTimeout(ctx, userNet5WatchBound)
		defer cancel()
		rule, err := world.awaitRule(step, host, ruleId, false)
		if err != nil || rule == nil || !rule.Active() || rule.Route == nil || rule.Owner != host.SidecarId() ||
			rule.Standing || rule.ApprovalId == (sidecar.Id{}) || rule.ApprovalUses != 1 ||
			!bridgeWirePrefixIs(rule.Route.GetExposedPrefix(), netip.PrefixFrom(endpoint.Addr(), 32)) {
			t.Fatalf("NET-5 checkpoint did not read the signed, single-use phone route: %+v (%v)", rule, err)
		}
		if host.currentWire() != hostWire || viewer.currentWire() != viewerWire ||
			!hostWire.bridge.DiscoveryReach(connect.Id(viewer.SidecarId()), endpoint, connect.IpProtocolTcp) ||
			!slices.Equal(viewerWire.bridge.RouteTargets(endpoint.Addr()), []connect.Id{connect.Id(host.SidecarId())}) {
			t.Fatal("NET-5 checkpoint changed a peer wire or lost the authorized route")
		}
		return rule
	}
	before := readRule()
	assertUnchangedRule := func() {
		t.Helper()
		after := readRule()
		if after.NewestAt != before.NewestAt || after.ApprovalId != before.ApprovalId || !proto.Equal(after.Route, before.Route) {
			t.Fatal("the fixture record change replaced the original approved share")
		}
	}
	readControl := func(withdrawn bool) netip.AddrPort {
		t.Helper()
		reply := userNet5List(t, ctx, viewerSdk)
		if len(reply.Remote) != 1 || reply.Remote[0].SidecarId != host.SidecarId() || reply.Remote[0].Name != userNet5Host {
			t.Fatalf("NET-5 lost the enrolled host's control on the viewer: %+v", reply.Remote)
		}
		instances := reply.Remote[0].Instances
		if withdrawn && len(instances) != 1 {
			t.Fatalf("NET-5 retained SDK instances besides the control after the phone snapshot withdrew: %+v", instances)
		}
		for _, instance := range instances {
			if instance.Name == userNet5Control && instance.Service == userNet5Service && instance.Own &&
				instance.Withheld == "" && instance.Port == endpoint.Port() {
				address, err := netip.ParseAddr(instance.Address)
				if err == nil && address == world.hostAddresses[0] {
					return netip.AddrPortFrom(address, instance.Port)
				}
			}
		}
		t.Fatalf("NET-5 did not find the host's own control at its original address and port: %+v", instances)
		return netip.AddrPort{}
	}
	control := readControl(false)
	if warm := checkPhone(phone, name, revision); warm != endpoint {
		t.Fatalf("NET-5 warm checkpoint reached %s, want %s", warm, endpoint)
	}
	t.Logf("NET-5 checkpoint %d re-read the original instance, endpoint, TXT and SDK view on the same admitted viewer", run.checkpoint)
	owner := dns.Fqdn(name + "." + userNet5Service + "." + userNet5Zone)
	target := dns.Fqdn(userNet5Phone + "." + userNet5Host + "." + userNet5Zone)
	if run.chaos {
		publish("", "")
		awaitUserNet5Browse(t, ctx, viewer, resolver, userNet5Control)
		for _, queryType := range []uint16{dns.TypeSRV, dns.TypeTXT, dns.TypeA} {
			queryName := owner
			if queryType == dns.TypeA {
				queryName = target
			}
			reply := userNet5Query(t, ctx, viewer, resolver, queryName, queryType)
			if reply.Rcode != dns.RcodeNameError || len(reply.Answer) != 0 || len(reply.Extra) != 0 {
				t.Fatalf("NET-5 retained a withdrawn phone record while its control remained: %s", reply)
			}
		}
		if readControl(true) != control {
			t.Fatal("the independent control changed across the synthetic phone disappearance")
		}
		assertUnchangedRule()
		t.Logf("NET-5 checkpoint %d observed one missing synthetic phone snapshot in DNS and SDK while the control and signed share remained", run.checkpoint)
	}
	readRevision := func(want string) {
		t.Helper()
		step, cancel := context.WithTimeout(ctx, userNet5WatchBound)
		defer cancel()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			reply := userNet5Query(t, step, viewer, resolver, owner, dns.TypeTXT)
			if reply.Rcode == dns.RcodeSuccess && len(reply.Answer) == 1 {
				if txt, ok := reply.Answer[0].(*dns.TXT); ok && txt.Hdr.Name == owner && slices.Equal(txt.Txt, []string{"revision=" + want}) {
					break
				}
			}
			select {
			case <-step.Done():
				t.Fatalf("NET-5 did not get the exact new TXT revision %q for %s: %s", want, name, reply)
			case <-ticker.C:
			}
		}
		if reopened := checkPhone(phone, name, want); reopened != endpoint || readControl(false) != control {
			t.Fatal("the record change did not preserve the original phone and control endpoints")
		}
		assertUnchangedRule()
	}
	replacement := "scheduled-" + strconv.FormatUint(run.seed, 10)
	publish(name, replacement)
	readRevision(replacement)
	t.Logf("NET-5 checkpoint %d verified the exact updated instance, endpoint, TXT and SDK view", run.checkpoint)
	publish(name, revision)
	readRevision(revision)
	t.Logf("NET-5 checkpoint %d verified the restored original instance, endpoint, TXT and SDK view", run.checkpoint)
	if run.chaos {
		run.faults++
	}
	run.checked = true
}

func (run *userNet5Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if run.chaos {
		wantFaults = 1
	}
	if !run.completed || !run.checked || run.faults != wantFaults {
		t.Fatalf("NET-5 completed=%t checked=%t and recorded %d additional fixture faults, want %d",
			run.completed, run.checked, run.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"NET-5","leg":"stack","variant":"fixture","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(run.seed, 10), run.chaos, run.faults)
}
