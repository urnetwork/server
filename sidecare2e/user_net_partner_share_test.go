//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/device"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

// Two enrolled companies share one private TCP service. The two partner
// devices carry traffic through the production contract gate and host policy.
func TestE2eUserNet4Traffic(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserNet4Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	closing := newCaseClose(t, "NET-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		lan := netip.MustParsePrefix("192.0.2.0/28")
		companySettings := func(name string, clients int) *ItBridgeSettings {
			settings := DefaultItBridgeSettings()
			settings.Pro = true
			settings.NetworkName = name
			settings.DeviceNamePrefix = name + "-"
			settings.ClientCount = clients
			settings.SubnetCount = 1
			settings.SubnetPrefixes = []netip.Prefix{lan}
			settings.CampusPrefix = netip.Prefix{}
			settings.ForwardCount = 0
			settings.ForwardHostCount = 0
			return settings
		}
		acmeSettings := companySettings("acme", 1)
		if qualification != nil {
			acmeSettings.Seed = qualification.seed
			acmeSettings.HostedConfig = true
		}
		acmeSettings.ForwardCount, acmeSettings.ForwardHostCount = 1, 1
		acmeSettings.ForwardPortBase, acmeSettings.ForwardUdpEvery = 443, 0
		acmeSettings.ShareTargets = true
		acmeSettings.World = DefaultWorldSettings()
		acmeSettings.World.NetworkCount = 0
		acmeSettings.World.AclContractGate = true
		acmeSettings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockDns}
		acmeSettings.World.T3 = sidecart3.DefaultT3WorldSettings()
		// the head's ledger names the device that took the share, which alone may renew its signer: a writer folds the
		// aliases it opens
		acmeSettings.World.T3.FollowerBridgeBodyJudge = true
		acmeSettings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		acmeSettings.World.ProSidecarLimits["config_bases_per_min"] = 6000

		closing.join(acmeSettings.World)
		acme := NewItBridgeWorld(t, acmeSettings)
		defer acme.world.Close()
		defer acme.Close()
		ctx, cancel := acme.world.StepContext(t.Context(), acme.world.HostsSettings().CaseTimeout)
		defer cancel()
		if err := worldAgeNetwork(ctx, acme.network.NetworkId, acmeSettings.ShareNetworkAge); err != nil {
			t.Fatal(err)
		}
		acme.world.T3().OnClose(itBridgeInstallAbuseStanding(acme.world.T3().Context()))
		// one after the other, so that its log's order is the case's
		for _, target := range slices.Concat(acme.forwards, acme.routes()) {
			if err := acme.Join(ctx, target); err != nil {
				acme.FailProgress(t, "file Acme's private LAN and build forward", err, nil)
			}
		}
		zone, err := worldDeviceZone(ctx, acme.owner.t3)
		if err != nil {
			t.Fatal(err)
		}

		globexSettings := companySettings("globex", 2)
		globexSettings.Seed = acmeSettings.Seed + 1
		globex := acme.AddPeer(t, globexSettings)
		defer globex.Close()
		if err := globex.JoinAll(ctx); err != nil {
			globex.FailProgress(t, "file Globex's private LAN", err, nil)
		}
		hear := func() {
			t.Helper()
			for _, company := range []*ItBridgeWorld{acme, globex} {
				hearUserNetLog(ctx, t, closing, company.owner.t3.Follower().Client())
			}
		}
		hear()
		if qualification != nil {
			if acme.world.Settings().FakeGkm {
				t.Fatal("NET-4 hosted requires the original configuration repos on real EVS and GKM")
			}
			t.Log("NET-4 bootstrapped both original configurations on private hosted EVS and GKM")
		}
		build := acme.forwards[0]
		share := acme.NewShare(globex, []*itBridgeTarget{build}, globex.clients)
		saveUserNet4AcceptingPolicy(t, ctx, share, zone.Label)
		hear()
		if err := share.Open(ctx); err != nil {
			globex.FailProgress(t, "invite, accept, preview and approve the build share", err, nil)
		}
		hear()
		alias := share.addressOf(share.targets[0])
		if share.ShareId() == (sidecar.Id{}) || !globex.block.Contains(alias.Addr()) || alias.Port() != 443 || !share.targets[0].alias.IsSingleIP() {
			t.Fatalf("Globex received an unexpected alias: %s", alias)
		}
		shareKeySha256 := assertUserNet4Scope(t, share, build, alias)
		assertUserNet4SealedTables(t, ctx, share)
		if qualification != nil {
			t.Log("NET-4 verified the owner-approved share and its sealed target and alias tables")
		}
		qualification.checkConfig(t, ctx, acme.world, acme.owner, acme.clients[0], net4ApprovedGrant, func(head *sidecar.ConfigHead) []byte {
			return userNet4ApprovedGrantBytes(t, head, share)
		}, nil, build)

		// The two companies each use the same private address. Through each
		// company's own TUN it still reaches that company's own service.
		overlap := netip.AddrPortFrom(netip.MustParseAddr("192.0.2.2"), acmeSettings.SubnetServicePort)
		for _, company := range []*ItBridgeWorld{acme, globex} {
			local := openNet2Lan(t, ctx, company, company.clients[0], overlap)
			local.replyFrom(t, company.subnets[0])
			_ = local.conn.Close()
		}

		old := readUserNet4Signer(t, ctx, globex.owner, share.ShareId())
		oldCert, err := bridge.VerifyShareCert(old.CertSigned, &bridge.ShareCertCheck{
			ShareId: share.ShareId().Bytes(), ShareKeySha256: shareKeySha256, NowMs: time.Now().UnixMilli(),
		})
		if err != nil || oldCert.GetConfigGeneration() != old.Generation {
			t.Fatalf("verify the original share signer under Acme's pinned key: %v", err)
		}
		reaches := make(chan device.BridgeReachEvent, 16)
		stopReach := build.device.currentWire().bridge.AddReachCallback(func(event device.BridgeReachEvent) {
			select {
			case reaches <- event:
			default:
			}
		})
		defer stopReach()
		first := openUserNet4PartnerStreams(t, ctx, share, alias)
		assertUserNet4Reach(t, ctx, share, build, reaches)
		assertUserNet4OwnSubject(t, share, build, globex.clients[0], globex.clients[1])
		if qualification != nil {
			t.Log("NET-4 verified both original partner streams and their approved peer identities")
		}
		qualification.checkConfig(t, ctx, acme.world, globex.owner, globex.clients[0], net4OriginalCertificate, func(head *sidecar.ConfigHead) []byte {
			return userNet4CertificateBytes(t, head, share.ShareId(), shareKeySha256, old)
		}, first, build)
		for _, flow := range first {
			_ = flow.conn.Close()
		}

		hear()
		newSigner := rotateUserNet4Signer(t, ctx, globex, share.ShareId(), old.Generation)
		hear()
		newCert, err := bridge.VerifyShareCert(newSigner.CertSigned, &bridge.ShareCertCheck{
			ShareId: share.ShareId().Bytes(), ShareKeySha256: shareKeySha256, NowMs: time.Now().UnixMilli(),
			Generation: newSigner.Generation,
		})
		if err != nil || newCert.GetConfigGeneration() != newSigner.Generation ||
			bytes.Equal(newCert.GetSignerPublicKey(), oldCert.GetSignerPublicKey()) {
			t.Fatalf("the rotated certificate did not pin a fresh signer at generation %d: %v", newSigner.Generation, err)
		}

		// The userspace fixture recreates the share windows after rotation.
		// Their delegations are signed from the newly adopted verified head.
		for _, laptop := range globex.clients {
			laptop.stopWire()
			if err := laptop.startWire(); err != nil {
				globex.FailProgress(t, "reopen a Globex laptop with the rotated signer", err, nil)
			}
		}
		if err := globex.AwaitAdopted(ctx, globex.tip()); err != nil {
			globex.FailProgress(t, "adopt the rotated share signer on the laptops", err, nil)
		}
		if err := share.awaitCompiled(ctx, true); err != nil {
			globex.FailProgress(t, "readopt the same build alias", err, nil)
		}
		assertUserNet4Scope(t, share, build, alias)
		held := openUserNet4PartnerStreams(t, ctx, share, alias)
		assertUserNet4Reach(t, ctx, share, build, reaches)
		if qualification != nil {
			t.Log("NET-4 verified both partner streams under the rotated share signer")
		}
		qualification.checkConfig(t, ctx, acme.world, globex.owner, globex.clients[1], net4RotatedCertificate, func(head *sidecar.ConfigHead) []byte {
			return userNet4CertificateBytes(t, head, share.ShareId(), shareKeySha256, newSigner)
		}, held, build)

		hear()
		withdrawUserNet4Share(t, ctx, share, build, held)
		hear()
		assertUserNet4AliasesGone(t, share, alias)
		if qualification != nil {
			t.Log("NET-4 verified the original stream resets and removed alias after withdrawal")
		}
		for _, laptop := range globex.clients {
			local := openNet2Lan(t, ctx, globex, laptop, overlap)
			local.replyFrom(t, globex.subnets[0])
			_ = local.conn.Close()
		}

		// Close the wire before opening its on-disk posture as an independent
		// witness. The only traffic here used legitimate current certificates.
		stopReach()
		build.device.stopWire()
		assertUserNet4GenerationFloor(t, build.device, share.ShareId(), shareKeySha256, old, newSigner)
		acme.Check(t)
		globex.Check(t)
		// the hosted run's configuration repos are on evs, which each company draws for. This world keeps its heads in
		// memory otherwise (ItBridgeSettings.HostedConfig), so nothing crosses evs, and a line of it would be a finding
		draws := map[string]int64{}
		if !acme.world.Settings().FakeGkm {
			draws[sidecar.QuotaMeterEvs] = 1
		}
		// the case's end but for the ledgers, which are settled once every device is closed
		closing.expect(&caseNetwork{
			network: acme.network.T3Network, client: acme.owner.t3.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				acme.owner.SidecarId(): "Acme's admin", acme.subnets[0].device.SidecarId(): "Acme's router",
				build.device.SidecarId(): "Acme's build host", acme.clients[0].SidecarId(): "Acme's laptop",
			},
			draws: draws,
			statements: []string{
				"sidecar_admit by Acme's admin", "sidecar_admit by Acme's admin", "sidecar_admit by Acme's admin",
				// the build host it shares, and the way there
				"bridge_address by Acme's build host", "bridge_map by Acme's build host", "bridge_route by Acme's router",
				// the share, and its end
				"grant_activate by Acme's admin", "grant_revoke by Acme's admin",
			},
		}, &caseNetwork{
			network: globex.network.T3Network, client: globex.owner.t3.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				globex.owner.SidecarId(): "Globex's admin", globex.subnets[0].device.SidecarId(): "Globex's router",
				globex.clients[0].SidecarId(): "Globex's first laptop", globex.clients[1].SidecarId(): "Globex's second laptop",
			},
			draws: draws,
			// what its laptops opened over the share, whose contracts its balance pays alone
			carried: true,
			statements: []string{
				"sidecar_admit by Globex's admin", "sidecar_admit by Globex's admin", "sidecar_admit by Globex's admin",
				"bridge_route by Globex's router",
				// the share's alias, set and then taken away
				"bridge_alias by Globex's admin", "bridge_alias by Globex's admin",
			},
		})
		closing.finish(ctx, t)
		acme.Reconcile(ctx, t)
		assertUserNet4Payer(t, ctx, acme, globex)
		if qualification != nil {
			qualification.finish(t, acme.world)
		}
	})
}

const (
	net4ApprovedGrant       = "after the owner-approved grant"
	net4OriginalCertificate = "with the original partner streams"
	net4RotatedCertificate  = "with the rotated partner streams"
)

// Tracks the original hosted journey and the single EVS interruption in a full phase.
type userNet4Qualification struct {
	seed       uint64
	checkpoint string
	chaos      bool
	faults     int
	completed  bool
}

// A direct replay can use the original bridge fixture without a scheduled cadence.
func readUserNet4Qualification(t testing.TB) *userNet4Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("NET-4 scheduling requires the hosted stack, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{net4ApprovedGrant, net4OriginalCertificate, net4RotatedCertificate}
	return &userNet4Qualification{seed: seed, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// An independently enrolled reader opens the publisher's exact verified config
// base on hosted EVS. A full phase then observes the outage and reopens it.
func (self *userNet4Qualification) checkConfig(t testing.TB, ctx context.Context, world *World, publisher, reader *itBridgeDevice,
	checkpoint string, readShare func(*sidecar.ConfigHead) []byte, flows []*net2LanConnection, build *itBridgeTarget,
) {
	t.Helper()
	if self == nil || self.checkpoint != checkpoint {
		return
	}
	evs := world.Block(WorldBlockEvs)
	if world.Settings().FakeGkm || self.faults != 0 || evs == nil || evs.RunCount() != 1 {
		t.Fatal("NET-4 requires the original private hosted configuration before the selected check")
	}
	publishingFollower, readingFollower := publisher.t3.Follower(), reader.t3.Follower()
	if publisher.world != reader.world || reader.SidecarId() == publisher.SidecarId() ||
		!publisher.t3.Sidecar().Admitted() || !reader.t3.Sidecar().Admitted() || publishingFollower == nil || readingFollower == nil {
		t.Fatal("NET-4 requires distinct admitted publisher and reader devices of the same company")
	}
	publishedState, readingState := publishingFollower.VerifiedState(), readingFollower.VerifiedState()
	if publishedState == nil || readingState == nil {
		t.Fatal("NET-4 requires verified config state on both enrolled devices")
	}
	base, readingBase := publishedState.Base(), readingState.Base()
	configRepoId := publishedState.Genesis().GetConfigRepoId()
	if base.GetConfigVersion() == 0 || len(base.GetConfigHeadSha256()) != sha256.Size ||
		!bytes.Equal(readingState.Genesis().GetConfigRepoId(), configRepoId) ||
		readingBase.GetConfigVersion() != base.GetConfigVersion() ||
		!bytes.Equal(readingBase.GetConfigHeadSha256(), base.GetConfigHeadSha256()) {
		t.Fatal("the publishing owner and independent reader did not verify the same config repo, version and chain")
	}
	repoId, err := sidecar.IdFromBytes(configRepoId)
	if err != nil {
		t.Fatalf("open the reader's verified configuration repo: %v", err)
	}
	client, err := reader.t3.EvsClient()
	if err != nil {
		t.Fatalf("open the enrolled device's EVS client: %v", err)
	}
	repo := client.Repo(repoId)
	read := func() (*sidecar.ConfigHead, uint64, [sha256.Size]byte, error) {
		// A separate reader for each attempt forces an authenticated tip and empty replay cache.
		heads, err := sidecar.NewEvsConfigHeadReader(&sidecar.EvsConfigHeadReaderArgs{Repo: repo})
		if err != nil {
			return nil, 0, [sha256.Size]byte{}, err
		}
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return heads.CurrentConfigHead(window)
	}
	verify := func() []byte {
		t.Helper()
		head, version, chain, err := read()
		if err != nil || head == nil || version != base.GetConfigVersion() || !bytes.Equal(chain[:], base.GetConfigHeadSha256()) {
			t.Fatalf("the enrolled device did not reopen its original signed config %s: %v", checkpoint, err)
		}
		data := readShare(head)
		if len(data) == 0 {
			t.Fatalf("the enrolled device did not read the signed share record %s", checkpoint)
		}
		return data
	}
	before := verify()
	t.Logf("NET-4 %s verified the signed share record at config version %d", checkpoint, base.GetConfigVersion())
	if !self.chaos {
		return
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the owned EVS block %s: %v", checkpoint, err)
	}
	head, version, chain, err := read()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if head != nil || version != 0 || chain != ([sha256.Size]byte{}) || !ok ||
		unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("the enrolled reader did not see a retryable EVS 503 with no configuration %s: %v", checkpoint, err)
	}
	for _, flow := range flows {
		flow.replyFrom(t, build)
	}
	if _, available := evs.Status(); available || evs.RunCount() != 1 {
		t.Fatal("the private EVS block changed before the authorized reads finished")
	}
	t.Logf("NET-4 %s observed retryable EVS HTTP 503 with no configuration and verified %d established partner streams", checkpoint, len(flows))
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the owned EVS block on its existing stores %s: %v", checkpoint, err)
	}
	if evs.RunCount() != 2 || !bytes.Equal(verify(), before) {
		t.Fatalf("the enrolled device did not recover the original signed share record after one restart %s", checkpoint)
	}
	self.faults++
	t.Logf("NET-4 %s recovered the signed share record at config version %d", checkpoint, base.GetConfigVersion())
}

// Binds the stored config's grant to the exact decision spend and the approved share preview.
func userNet4ApprovedGrantBytes(t testing.TB, head *sidecar.ConfigHead, share *itBridgeShare) []byte {
	t.Helper()
	data, err := head.ReadFile(sidecar.ConfigHeadBridgeShareGrantPath(share.ShareId()))
	if err != nil {
		t.Fatalf("read the owner-approved grant from the signed configuration: %v", err)
	}
	var grant bridge.BridgeShareGrant
	if err := proto.Unmarshal(data, &grant); err != nil || sidecar.CheckBridgeShareGrant(&grant) != nil ||
		!bytes.Equal(grant.GetShareId(), share.ShareId().Bytes()) || !bytes.Equal(grant.GetGrantId(), share.grantId) ||
		!bytes.Equal(grant.GetAcceptingNetworkId(), share.y.network.NetworkId.Bytes()) ||
		!worldAdmissionKeyMatchesHash(share.preview.SharePublicKey, grant.GetShareKeySha256()) ||
		grant.GetTargetTableVersion() != share.preview.TargetTableVersion || !bytes.Equal(grant.GetTargetTableSha256(), share.preview.TargetTableSha256) ||
		grant.GetAliasTableVersion() != share.preview.AliasTableVersion || !bytes.Equal(grant.GetAliasTableSha256(), share.preview.AliasTableSha256) {
		t.Fatal("the signed configuration did not contain the exact owner-approved grant and sealed table pins")
	}
	return data
}

// Reads only the signed certificate bytes as evidence of the accepting network's current signer.
func userNet4CertificateBytes(t testing.TB, head *sidecar.ConfigHead, shareId sidecar.Id, shareKeySha256 []byte,
	expected *sidecar.BridgeShareSignerFile,
) []byte {
	t.Helper()
	signer, err := sidecar.ReadBridgeShareSigner(head, shareId)
	if err != nil || signer == nil || signer.Generation != expected.Generation || !bytes.Equal(signer.CertSigned, expected.CertSigned) {
		t.Fatalf("the enrolled partner did not read the original signed certificate: %v", err)
	}
	if _, err := bridge.VerifyShareCert(signer.CertSigned, &bridge.ShareCertCheck{
		ShareId: shareId.Bytes(), ShareKeySha256: shareKeySha256, NowMs: time.Now().UnixMilli(), Generation: expected.Generation,
	}); err != nil {
		t.Fatalf("verify the current partner certificate against the owner-approved share key: %v", err)
	}
	return signer.CertSigned
}

// Confirms the original withdrawal and escrow checks and the selected restart count.
func (self *userNet4Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if self.faults != wantFaults {
		t.Fatalf("NET-4 verified %d additional EVS outages, want %d", self.faults, wantFaults)
	}
	for _, block := range world.blocks {
		wantRuns := 1
		if block.Name() == WorldBlockEvs {
			wantRuns += wantFaults
		}
		if runs := block.RunCount(); block.currentRun() == nil || runs != wantRuns {
			t.Fatalf("NET-4 %s started %d times, want %d and a running block", block.Name(), runs, wantRuns)
		}
	}
	self.completed = true
	t.Log("NET-4 completed the original share, signer rotation, withdrawal, persisted generation floor and dialer escrow checks")
}

// Emits the stock receipt after the original test and its fixture cleanup succeed.
func (self *userNet4Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("NET-4 did not complete its hosted stock journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"NET-4","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
}

// Preserve Globex's existing private LAN rule while adding only its two
// laptops to the accepting policy, using the same enrolled label resolver
// as the S8 share fixture.
func saveUserNet4AcceptingPolicy(t testing.TB, ctx context.Context, share *itBridgeShare, label string) {
	t.Helper()
	document := struct {
		Grants []map[string]any `json:"grants"`
	}{}
	if err := json.Unmarshal([]byte(share.y.policy), &document); err != nil {
		t.Fatal(err)
	}
	selectors := []string{}
	for _, laptop := range share.reachers {
		selectors = append(selectors, "sidecar:"+laptop.SidecarId().String())
	}
	document.Grants = append(document.Grants, map[string]any{
		"src": selectors, "dst": []string{"network:" + label}, "allow": []string{"dial"},
	})
	source, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	subjects := &sidecar.AclWriterSubjects{Networks: []*sidecar.Sidecar{share.x.owner.t3.Sidecar()}}
	if err := share.y.saveDocument(ctx, string(source), subjects); err != nil {
		share.y.FailProgress(t, "save Globex's accepting policy", err, nil)
	}
	share.y.policy = string(source)
	if err := share.y.AwaitAdopted(ctx, share.y.tip()); err != nil {
		share.y.FailProgress(t, "adopt Globex's accepting policy", err, nil)
	}
}

// The approving admin, the build hook and both laptops must agree on the
// sole host, TCP port and alias.
func assertUserNet4Scope(t testing.TB, share *itBridgeShare, build *itBridgeTarget, alias netip.AddrPort) []byte {
	t.Helper()
	shareId := share.ShareId().Bytes()
	hostPrefix := netip.PrefixFrom(share.x.addressOf(build).Addr(), 32)
	preview := share.preview
	if preview.AcceptingNetworkId != sidecar.Id(share.y.network.NetworkId) || len(preview.Targets) != 1 {
		t.Fatal("Ana's preview must identify Globex and the single proposed target")
	}
	target := preview.Targets[0]
	if target.GetIndex() != 0 || !bytes.Equal(target.GetHostSidecarId(), build.device.SidecarId().Bytes()) ||
		!bytes.Equal(target.GetHostIdentityPublicKey(), build.device.t3.Sidecar().Identity().IdentityPublicKey) ||
		!bridgeWirePrefixIs(target.GetPrefix(), hostPrefix) || !userNet4OnlyTcp443(target.GetProtocol(), target.GetPorts()) {
		t.Fatal("Ana's accepted preview must name only her build server on TCP 443")
	}
	hostRules, err := compiledBridgeRules(build.device)
	if err != nil {
		t.Fatal(err)
	}
	if len(hostRules.GetShares()) != 1 {
		t.Fatal("the build host must enforce exactly one partner share")
	}
	hostShare := hostRules.GetShares()[0]
	if !bytes.Equal(hostShare.GetShareId(), shareId) ||
		!bytes.Equal(hostShare.GetAcceptingNetworkId(), share.y.network.NetworkId.Bytes()) ||
		!bytes.Equal(hostShare.GetGrantId(), share.grantId) || len(hostShare.GetTargets()) != 1 ||
		!worldAdmissionKeyMatchesHash(preview.SharePublicKey, hostShare.GetShareKeySha256()) {
		t.Fatal("Acme's hook compiled a different share, admitting network, grant or key")
	}
	mapped := hostShare.GetTargets()[0]
	if mapped.GetIndex() != target.GetIndex() || mapped.GetLength() != 32 ||
		mapped.GetAliasHostBits() != itBridgeIpv4(alias.Addr())&0xffff ||
		!bridgeWirePrefixIs(mapped.GetTarget(), hostPrefix) || !userNet4OnlyTcp443(mapped.GetProtocol(), mapped.GetPorts()) {
		t.Fatal("Acme's hook must map only the approved alias and TCP port")
	}
	for _, laptop := range share.reachers {
		rules, err := compiledBridgeRules(laptop)
		if err != nil {
			t.Fatal(err)
		}
		linkCount := 0
		for _, entry := range rules.GetEntries() {
			for _, link := range entry.GetLinks() {
				if !bytes.Equal(link.GetShareId(), shareId) {
					continue
				}
				linkCount++
				if !bridgeWirePrefixIs(entry.GetPrefix(), netip.PrefixFrom(alias.Addr(), 32)) ||
					!bytes.Equal(link.GetTargetSidecarId(), build.device.SidecarId().Bytes()) {
					t.Fatalf("%s compiled a partner link outside the approved alias", laptop.name)
				}
			}
		}
		if linkCount != 1 {
			t.Fatalf("%s compiled %d links for the build share, want one", laptop.name, linkCount)
		}
	}
	return bytes.Clone(hostShare.GetShareKeySha256())
}

func userNet4OnlyTcp443(protocol uint32, ports []*bridge.BridgePortRange) bool {
	return protocol == 6 && len(ports) == 1 && ports[0].GetFirst() == 443 && ports[0].GetLast() == 443
}

// Compare the row's sealed tables to the hashes Ana confirmed, without
// exposing the invitation secret or reading another tenant's endpoints.
func assertUserNet4SealedTables(t testing.TB, ctx context.Context, share *itBridgeShare) {
	t.Helper()
	row, err := model.GetNetworkBridgeShare(ctx, server.Id(share.ShareId()))
	if err != nil || row == nil {
		t.Fatalf("read the two fixture networks' share row: %v", err)
	}
	preview := share.preview
	if row.NetworkId != share.x.network.NetworkId || row.InvitedNetworkId == nil || *row.InvitedNetworkId != share.y.network.NetworkId ||
		row.AcceptStatus != model.NetworkBridgeShareAcceptStatusActive ||
		row.TargetTableVersion != int64(preview.TargetTableVersion) || row.AliasTableVersion != int64(preview.AliasTableVersion) ||
		len(row.TargetTable) == 0 || len(row.AliasTable) == 0 ||
		!bytes.Equal(sidecar.BridgeShareTableSha256(row.TargetTable), preview.TargetTableSha256) ||
		!bytes.Equal(sidecar.BridgeShareTableSha256(row.AliasTable), preview.AliasTableSha256) ||
		bytes.Contains(row.TargetTable, preview.Targets[0].GetHostIdentityPublicKey()) {
		t.Fatal("the persisted row must carry only the matching sealed target and alias tables for this share")
	}
}

// The grant's native reach events identify each laptop independently of the
// client label echoed by the test service.
func assertUserNet4Reach(t testing.TB, ctx context.Context, share *itBridgeShare, build *itBridgeTarget, events <-chan device.BridgeReachEvent) {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	seen := map[connect.Id]bool{}
	for len(seen) < len(share.reachers) {
		select {
		case event := <-events:
			if !bytes.Equal(event.GrantId[:], share.grantId) {
				continue
			}
			if event.Kind != device.BridgeReachKindForward || event.TargetPort != build.service.TcpAddress().Port() ||
				event.SourceNetwork != connect.Id(share.y.network.NetworkId) || event.PolicyVersion == 0 || event.StreamCount == 0 ||
				!slices.ContainsFunc(share.reachers, func(laptop *itBridgeDevice) bool { return connect.Id(laptop.SidecarId()) == event.Peer }) {
				t.Fatalf("the Acme hook reported an unexpected subject or mapped service: %+v", event)
			}
			seen[event.Peer] = true
		case <-step.Done():
			t.Fatalf("Acme's hook did not witness both authorized laptop identities: %v", seen)
		}
	}
}

func openUserNet4PartnerStreams(t testing.TB, ctx context.Context, share *itBridgeShare, alias netip.AddrPort) []*net2LanConnection {
	t.Helper()
	flows := make([]*net2LanConnection, 0, len(share.reachers))
	for _, laptop := range share.reachers {
		flow := openNet2Lan(t, ctx, share.y, laptop, alias)
		flow.replyFrom(t, share.targets[0].target)
		flows = append(flows, flow)
	}
	return flows
}

// Acme's revocation must end both observed flows before Globex releases its
// alias. Reusing the baseline timeline keeps the delivery checks in force.
func withdrawUserNet4Share(t testing.TB, ctx context.Context, share *itBridgeShare, build *itBridgeTarget, flows []*net2LanConnection) {
	t.Helper()
	incarnation := share.timeline.newest()
	share.timeline.update(func() { incarnation.WithdrawAt = time.Now() })
	origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
	revoked, err := share.x.owner.filer.RevokeShare(ctx, origin, share.ShareId())
	if err != nil || revoked == nil || !bytes.Equal(revoked.GrantId, share.grantId) {
		t.Fatalf("Acme's revocation did not name the live grant: %v", err)
	}
	for _, flow := range flows {
		flow.expectClosed(t)
	}
	waitNet2LanClosed(t, ctx, build.service)
	released, err := share.y.owner.filer.ReleaseShare(ctx, origin, share.ShareId())
	if err != nil || released != 1 {
		t.Fatalf("Globex released %d aliases, want its one alias: %v", released, err)
	}
	share.timeline.update(func() {
		incarnation.WithdrawnAt = time.Now()
		incarnation.WithdrawPin = share.x.tip()
	})
	if err := share.awaitCompiled(ctx, false); err != nil {
		share.y.FailProgress(t, "withdraw the released alias and the revoked grant", err, nil)
	}
	share.timeline.update(func() { incarnation.WithdrawAdoptedAt = time.Now() })
}

func assertUserNet4AliasesGone(t testing.TB, share *itBridgeShare, alias netip.AddrPort) {
	t.Helper()
	shareId := share.ShareId().Bytes()
	prefix := netip.PrefixFrom(alias.Addr(), 32)
	for _, laptop := range share.reachers {
		rules, err := compiledBridgeRules(laptop)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range rules.GetEntries() {
			if bridgeWirePrefixIs(entry.GetPrefix(), prefix) {
				t.Fatalf("%s retained a route entry for the released build alias %s", laptop.name, alias)
			}
			for _, link := range entry.GetLinks() {
				if bytes.Equal(link.GetShareId(), shareId) {
					t.Fatalf("%s retained a link for the withdrawn build share %s", laptop.name, share.ShareId())
				}
			}
		}
	}
}

// Read a ShareCert from the accepting device's verified config head.
func readUserNet4Signer(t testing.TB, ctx context.Context, peer *itBridgeDevice, shareId sidecar.Id) *sidecar.BridgeShareSignerFile {
	t.Helper()
	follower := peer.t3.Follower()
	state := follower.VerifiedState()
	if state == nil || state.Base() == nil {
		t.Fatal("the accepting device holds no verified config base")
	}
	base := state.Base()
	head, err := follower.Heads().ReadConfigHead(ctx, base.GetConfigVersion(), base.GetConfigHeadSha256())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := sidecar.ReadBridgeShareSigner(head, shareId)
	if err != nil || signer == nil {
		t.Fatalf("read the accepting network's signed share certificate: %v", err)
	}
	return signer
}

// Hal legitimately rotates the accepting config key. The shipped signer
// renewer certifies a new signing key using Hal's existing sealed ShareKey.
func rotateUserNet4Signer(t testing.TB, ctx context.Context, globex *ItBridgeWorld, shareId sidecar.Id, previous uint64) *sidecar.BridgeShareSignerFile {
	t.Helper()
	owner := globex.owner.t3
	follower := owner.Follower()
	repoId, err := sidecar.IdFromBytes(follower.VerifiedState().Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := owner.Gkm.RotateRepo(ctx, repoId)
	if err != nil || rotated == nil || rotated.Generation() != previous+1 {
		t.Fatalf("rotate Globex's config key from generation %d: %v", previous, err)
	}
	directory, err := owner.Sidecar().LocalStore().Directory(itBridgeShareKeyDirectory, itBridgeShareKeyDirectory)
	if err != nil {
		t.Fatal(err)
	}
	store, err := sidecar.NewBridgeShareKeyLocalStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := sidecar.NewBridgeShareKeyring(&sidecar.BridgeShareKeyringArgs{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	writer := &itBridgeHeadWriter{world: globex, device: globex.owner}
	renewer, err := sidecar.NewBridgeShareSignerRenewer(&sidecar.BridgeShareSignerRenewerArgs{
		Keyring: keys, Config: follower.Client(), Heads: follower.Heads(),
		Writer:  func() sidecar.BridgeShareSignerWriter { return writer },
		CatchUp: follower.Client().CatchUp,
		// the filer's own judge reads the list; the case's share stands and has no end
		Renewable: func(ctx context.Context, shareId sidecar.Id) (int64, error) {
			share, err := model.GetNetworkBridgeShare(ctx, server.Id(shareId))
			if err != nil {
				return 0, err
			}
			if share.AcceptStatus != model.NetworkBridgeShareAcceptStatusActive {
				return 0, errors.New("the share is not active")
			}
			return 0, nil
		},
		Generation: func(ctx context.Context) (uint64, error) {
			key, err := follower.CurrentConfigKey(ctx)
			if err != nil {
				return 0, err
			}
			return key.Generation(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if renewed, err := renewer.Renew(ctx, shareId); err != nil || !renewed {
		t.Fatalf("renew the existing share's signer after key rotation: renewed=%t, err=%v", renewed, err)
	}
	signer := readUserNet4Signer(t, ctx, globex.owner, shareId)
	if signer.Generation != rotated.Generation() {
		t.Fatalf("the signed head holds generation %d after the key client rotated to %d", signer.Generation, rotated.Generation())
	}
	return signer
}

// The host role learned this floor from real partner flow admission. Run
// the production verifier offline on the genuine earlier certificate.
func assertUserNet4GenerationFloor(t testing.TB, host *itBridgeDevice, shareId sidecar.Id, shareKeySha256 []byte, old, newest *sidecar.BridgeShareSignerFile) {
	t.Helper()
	store, err := device.NewFilePostureStore(host.postureDirectory)
	if err != nil {
		t.Fatal(err)
	}
	posture, _ := device.NewPosture(store, nil)
	floor, ok := posture.ShareCertGeneration(shareId.Bytes())
	if !ok || floor != newest.Generation {
		t.Fatalf("the build host persisted share generation %d, want the one it admitted %d", floor, newest.Generation)
	}
	check := &bridge.ShareCertCheck{
		ShareId: shareId.Bytes(), ShareKeySha256: shareKeySha256, NowMs: time.Now().UnixMilli(), Generation: floor,
	}
	if _, err := bridge.VerifyShareCert(newest.CertSigned, check); err != nil {
		t.Fatalf("the persisted floor refuses the certificate just admitted: %v", err)
	}
	if _, err := bridge.VerifyShareCert(old.CertSigned, check); !errors.Is(err, bridge.ErrShareCertGeneration) {
		t.Fatalf("the earlier genuine certificate returned %v at generation %d", err, floor)
	}
}

// Acme's hook decides by who is behind a flow, so no laptop of Globex's can speak for another: its Sidecar signs a share
// link for itself alone, whoever its device role says is asking.
func assertUserNet4OwnSubject(t testing.TB, share *itBridgeShare, build *itBridgeTarget, laptop, other *itBridgeDevice) {
	t.Helper()
	windowClientPublicKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	request := &sidecar.BridgeDelegationRequest{
		NetworkId: laptop.t3.Sidecar().Identity().NetworkId, SubjectSidecarId: other.SidecarId(), WindowClientId: sidecar.Id(connect.NewId()),
		WindowClientPublicKey: windowClientPublicKey, TargetSidecarId: build.device.SidecarId(), NotAfter: time.Now().Add(time.Hour), ShareId: share.ShareId(),
	}
	if forged, err := laptop.t3.Sidecar().SignWindowDelegation(request); !errors.Is(err, sidecar.ErrBridgeDelegationRefused) || forged != nil {
		t.Errorf("%s signed a share link for %s: %v", laptop.name, other.name, err)
	}
	request.SubjectSidecarId = laptop.SidecarId()
	encoded, err := laptop.t3.Sidecar().SignWindowDelegation(request)
	if err != nil {
		t.Fatalf("%s signs a share link of its own: %v", laptop.name, err)
	}
	signed, delegation := &bridge.Signed{}, &bridge.WindowDelegation{}
	if err := errors.Join(proto.Unmarshal(encoded, signed), proto.Unmarshal(signed.GetBody(), delegation)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(delegation.GetSubjectSidecarId(), laptop.SidecarId().Bytes()) || !bytes.Equal(delegation.GetShareId(), share.ShareId().Bytes()) {
		t.Errorf("%s's share link names another subject or share", laptop.name)
	}
}

// Observe durable settled escrow from both directions of real traffic.
func assertUserNet4Payer(t testing.TB, ctx context.Context, acme, globex *ItBridgeWorld) {
	t.Helper()
	payer := globex.network.NetworkId
	contracts, err := itBridgeShareContracts(ctx, acme.network.NetworkId, []server.Id{payer})
	if err != nil {
		t.Fatal(err)
	}
	var dialedPaid, companionPaid int64
	for _, contract := range contracts {
		payout := contract.PaidByteCount()
		if contract.DialerNetworkId() != payer || !contract.Settled() || len(contract.EscrowByteCounts) != 1 ||
			contract.EscrowByteCounts[payer] <= 0 || contract.PayoutByteCounts[payer] != payout ||
			contract.PayoutByteCounts[acme.network.NetworkId] != 0 || contract.ServiceDebitRowCount != 0 {
			t.Fatalf("a partner contract did not settle exclusively against Globex: %s", contract.Describe())
		}
		if contract.CompanionContractId == nil {
			dialedPaid += payout
		} else {
			companionPaid += payout
		}
	}
	if dialedPaid <= 0 || companionPaid <= 0 {
		t.Fatalf("want a positive Globex charge in both directions, got %d/%d bytes", dialedPaid, companionPaid)
	}
}
