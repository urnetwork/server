//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// §20.7's Pro lapse and renewal over the published DNS and TLS paths. Only
// the downgrade pass's clock advances. The stock world's certificate row and
// device-pinned TLS stand in for ACME issuance.
func TestE2eQuotaDowngradeAndRenewal(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		names := newQuotaDowngradeNames(t, "quota-renewal", 1, nil)
		defer names.close()
		ctx, world, network := names.ctx, names.world, names.network
		renew := func() {
			if err := world.VerifyNetwork(ctx, network, true, names.tls); err != nil {
				t.Fatal(err)
			}
		}
		renew()
		names.publish()
		names.checkSuspension(func() time.Time {
			lapse := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
			if err := worldEndQuotaProBalance(ctx, network.NetworkId, lapse); err != nil {
				t.Fatal(err)
			}
			return lapse
		}, renew)
	})
}

// The two hosts a network publishes, the first of which a Community network's limits hold.
const quotaDowngradeKeepHost, quotaDowngradeOverHost = "alpha", "zeta"

// A verified Community network whose limits hold one DNS record and one published name, and Pro's two, with what
// publishing both and reading them from outside needs.
type quotaDowngradeNames struct {
	t       testing.TB
	ctx     context.Context
	world   *World
	cache   *sidecar.AclGateCache
	network *WorldNetwork
	device  *sidecart3.T3Device
	tls     *WorldTlsSettings
	zone    *sidecar.DnsZone
	pin     *bridge.AuthPin
	spki    []byte
	gated   bool
	closes  []func()
}

// The network of name on deviceCount devices, in a world of its own that closing hears unless it is nil.
func newQuotaDowngradeNames(t testing.TB, name string, deviceCount int, closing *caseClose) *quotaDowngradeNames {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.CaseClose = closing
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge, WorldBlockDns, WorldBlockDnsedge}
	settings.T3 = sidecart3.DefaultT3WorldSettings()
	settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
	settings.T3.SidecarLimits.LimitKeyValues["dns_entries"] = 1
	settings.T3.SidecarLimits.LimitKeyValues["tls_endpoints"] = 1
	settings.ProSidecarLimits["dns_entries"] = 2
	settings.ProSidecarLimits["tls_endpoints"] = 2
	features := "[" + strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ") + "]"
	settings.SidecarYamlLines = []string{
		fmt.Sprintf("  auth_features: {api: %s, evs: %s, gkm: %s, mxedge: %s, compute: %s}", features, features, features, features, features),
	}
	self := &quotaDowngradeNames{t: t, world: NewWorld(t, settings), tls: DefaultWorldTlsSettings()}
	self.closes = append(self.closes, self.world.Close)
	ctx, cancel := self.world.StepContext(t.Context(), 4*time.Minute)
	self.ctx = ctx
	self.closes = append(self.closes, cancel)

	// Wait for this cache with the other gates when the owner files policy.
	cache, closeCache, err := self.world.t3.AddGate("quota-downgrade")
	if err != nil {
		self.close()
		t.Fatal(err)
	}
	self.cache = cache
	self.closes = append(self.closes, closeCache)
	if self.network, err = self.world.AddNetworkBeforeMove(ctx, name, deviceCount, nil); err != nil {
		self.close()
		t.Fatal(err)
	}
	self.device = self.network.Owner()
	if err := worldAgeNetwork(ctx, self.network.NetworkId, 30*24*time.Hour); err != nil {
		self.close()
		t.Fatal(err)
	}
	// Leave an ordinary paid data balance when the Pro entitlement lapses.
	if err := self.world.VerifyNetwork(ctx, self.network, false, self.tls); err != nil {
		self.close()
		t.Fatal(err)
	}
	return self
}

// Ends what the case opened, the newest first.
func (self *quotaDowngradeNames) close() {
	for _, end := range slices.Backward(self.closes) {
		end()
	}
	self.closes = nil
}

func (self *quotaDowngradeNames) serverName(host string) string {
	return worldTlsServerName(host, self.zone.Apex())
}

// Saves the document: every member administers both hosts' records, and each named host is published standing. more is
// the document's other sections, each with a comma before it.
func (self *quotaDowngradeNames) savePolicy(more string, hosts ...string) {
	self.t.Helper()
	grants := []string{`{"src":["autogroup:member"],"dst":["dns:alpha","dns:zeta","dns:third"],"allow":["admin"]}`}
	for _, host := range hosts {
		grants = append(grants, fmt.Sprintf(
			`{"src":["autogroup:member"],"dst":["dns:%s","sock:tls/443/%s"],"allow":["publish","listen"],"audience":"public","app_mode":"raw"}`, host, host))
	}
	pin, err := self.world.SaveAclPolicy(self.ctx, self.network, self.device, strings.TrimSuffix(worldAclPolicy(grants...), "}")+more+"}")
	if err != nil || pin == nil || pin.GetVersion() == 0 {
		self.t.Fatalf("saving the standing publishes: %v, %v", pin, err)
	}
	self.pin = pin
	if self.zone != nil {
		return
	}
	dnsClient, err := self.device.Sidecar().Dns()
	if err != nil {
		self.t.Fatal(err)
	}
	zone, err := dnsClient.Zone(self.ctx)
	if err != nil || zone == nil || zone.Apex() == "" {
		self.t.Fatalf("the network's zone: %v, %v", zone, err)
	}
	self.zone = zone
}

// Writes host's TXT record from the device.
func (self *quotaDowngradeNames) setRecord(host string) error {
	_, err := self.world.SetDnsRecord(self.ctx, self.device, &sidecar.DnsRecordUpsert{
		Name: dns.Fqdn(self.serverName(host)), Type: "TXT", Values: []string{"quota-" + host},
	}, nil)
	return err
}

// Installs the publishing device's approval gate, once.
func (self *quotaDowngradeNames) installGate() {
	self.t.Helper()
	if self.gated {
		return
	}
	if _, err := self.world.InstallApprovalGate(self.ctx, self.device); err != nil {
		self.t.Fatal(err)
	}
	self.gated = true
}

// Publishes both hosts and their records on the network's paid plan.
func (self *quotaDowngradeNames) publish() {
	t, ctx, world, device := self.t, self.ctx, self.world, self.device
	t.Helper()
	self.savePolicy("", quotaDowngradeKeepHost, quotaDowngradeOverHost)
	for _, host := range []string{quotaDowngradeKeepHost, quotaDowngradeOverHost} {
		if err := self.setRecord(host); err != nil {
			t.Fatalf("writing the TXT for %s: %v", host, err)
		}
	}
	if err := world.IssueTlsCertificateRow(ctx, device, self.zone, self.tls); err != nil {
		t.Fatal(err)
	}
	if err := world.StartSockets(ctx, device); err != nil {
		t.Fatal(err)
	}
	self.installGate()
	spki, err := worldTlsKeySpkiSha256(device)
	if err != nil {
		t.Fatal(err)
	}
	self.spki = spki
}

// Waits until host's record is public and a visitor reaches the device under that name.
func (self *quotaDowngradeNames) awaitPublic(host string) {
	t, name, request := self.t, self.serverName(host), []byte("fixture visitor")
	t.Helper()
	if _, err := self.world.AwaitDnsAnswer(self.ctx, name, dns.TypeTXT, func(answer *dns.Msg) bool {
		return answer != nil && answer.Authoritative && dnsAnswerHoldsSignedTxt(answer, name, "quota-"+host)
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := self.world.AwaitTlsVisit(self.ctx, name, self.spki, request, []byte("quota-"+host+": "+string(request)), self.tls); err != nil {
		t.Fatalf("visiting %s on the device's key: %v", name, err)
	}
}

// Serves both hosts, ends the plan and follows them past the 14 days: the newer record and the last host are withheld
// with nothing else touched, and the renewal returns both. lapse ends the plan and answers when.
func (self *quotaDowngradeNames) checkSuspension(lapsePlan func() time.Time, renewPlan func()) {
	t, ctx, world, network, device, cache, tlsSettings := self.t, self.ctx, self.world, self.network, self.device, self.cache, self.tls
	t.Helper()
	const keepHost, overHost = quotaDowngradeKeepHost, quotaDowngradeOverHost
	serverName, awaitPublic, pin, spki := self.serverName, self.awaitPublic, self.pin, self.spki
	request := []byte("fixture visitor")
	stopKeep := startQuotaDowngradeEcho(t, ctx, world, device, keepHost, serverName(keepHost), tlsSettings, false)
	defer stopKeep()
	stopOver := startQuotaDowngradeEcho(t, ctx, world, device, overHost, serverName(overHost), tlsSettings, false)
	defer stopOver()
	awaitPublic(keepHost)
	awaitPublic(overHost)

	// Use the taskworker's production translation of the same verified
	// ACL view. In this in-process world the test owns the source.
	names := func(ctx context.Context, id server.Id, at time.Time) ([]*model.TlsPublishedName, error) {
		snapshot, status := cache.State(sidecar.Id(id))
		if id != network.NetworkId || status != sidecar.AclGateLoaded || snapshot == nil ||
			snapshot.Acl == nil || snapshot.Pin.GetVersion() != pin.GetVersion() {
			return nil, fmt.Errorf("verified quota policy unavailable for %s at version %d", id, pin.GetVersion())
		}
		return model.TlsPublishedNamesOf(ctx, id, snapshot.Acl.PublishedNames(at)), nil
	}
	published, err := names(ctx, network.NetworkId, server.NowUtc())
	if err != nil {
		t.Fatal(err)
	}
	standing := map[string]string{}
	for _, name := range published {
		if name.Port == 443 && name.ExpireTime.IsZero() {
			standing[name.Host] = name.Name
		}
	}
	if len(standing) != 2 || standing[keepHost] != serverName(keepHost) || standing[overHost] != serverName(overHost) {
		t.Fatalf("the verified standing publishes: %v", standing)
	}
	model.SetTlsPublishedNamesSource(names)
	defer model.SetTlsPublishedNamesSource(nil)

	lapse := lapsePlan()
	if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
		t.Fatalf("tier on lapse = %s, want Community", tier)
	}
	if at, from, ok := model.NetworkDowngradeTime(ctx, network.NetworkId); !ok || from != model.NetworkTierPro || !at.Equal(lapse) {
		t.Fatalf("the committed Pro lapse: %s, %s, %t", at, from, ok)
	}

	// Storage follows the tier at every pass and no clock. The bytes the network kept on the hosted store from before
	// its move are over Pro's limit, which is none of them (§48.11), and never over Community's, which has no limit.
	// Whether the pass or an evs usage batch before it moved the mark is no part of the plan, so the mark is held.
	pass := func(at time.Time, storageOver bool, want model.ApplyNetworkDowngradesResult) {
		t.Helper()
		result, err := model.ApplyNetworkDowngrades(ctx, at, nil)
		want.LookedCount, want.StorageOverCorrected = 1, result.StorageOverCorrected
		if err != nil || result != want {
			t.Fatalf("downgrade pass at %s: %+v, %v, want %+v", at, result, err, want)
		}
		state, err := model.GetNetworkQuotaState(ctx, network.NetworkId)
		if err != nil || state == nil || state.StoredByteCount <= 0 || state.StorageOver != storageOver {
			t.Fatalf("the network's stored bytes after the pass at %s: %+v, %v, want over its storage limit %t", at, state, err, storageOver)
		}
		if count := model.DnsEntryCount(ctx, network.NetworkId); count != 2 {
			t.Fatalf("the two enrolled DNS records after the pass: %d", count)
		}
	}
	boundary := lapse.Add(14 * 24 * time.Hour)
	pass(boundary.Add(-time.Minute), false, model.ApplyNetworkDowngradesResult{})
	requireQuotaDowngradeSuspension(t, ctx, world, network.NetworkId, "")
	awaitPublic(keepHost)
	awaitPublic(overHost)

	pass(boundary, false, model.ApplyNetworkDowngradesResult{DnsWithheldCount: 1, TlsSuspendedCount: 1})
	requireQuotaDowngradeSuspension(t, ctx, world, network.NetworkId, overHost)
	// with its own record withheld the name is the zone's *'s, whose TXT is the null SPF every zone holds (§12.7)
	if _, err := world.AwaitDnsAnswer(ctx, serverName(overHost), dns.TypeTXT, func(answer *dns.Msg) bool {
		return answer != nil && answer.Authoritative && dnsAnswerHoldsSignedTxt(answer, serverName(overHost), dnsCertsNullSpf)
	}, nil); err != nil {
		t.Fatal(err)
	}
	awaitQuotaDowngradeTlsRefusal(t, ctx, world, serverName(overHost), spki, request, tlsSettings)
	awaitPublic(keepHost)
	stopOver()

	renewPlan()
	if _, _, ok := model.NetworkDowngradeTime(ctx, network.NetworkId); ok {
		t.Fatal("the renewed Pro network still has a downgrade time")
	}
	pass(lapse.Add(20*24*time.Hour), true, model.ApplyNetworkDowngradesResult{DnsReleasedCount: 1, TlsLiftedCount: 1})
	requireQuotaDowngradeSuspension(t, ctx, world, network.NetworkId, "")
	stopRenewed := startQuotaDowngradeEcho(t, ctx, world, device, overHost, serverName(overHost), tlsSettings, true)
	defer stopRenewed()
	awaitPublic(keepHost)
	awaitPublic(overHost)
}

func startQuotaDowngradeEcho(
	t testing.TB,
	ctx context.Context,
	world *World,
	device *sidecart3.T3Device,
	host string,
	serverName string,
	settings *WorldTlsSettings,
	renewed bool,
) func() {
	t.Helper()
	listenCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		listener, err := world.Listen(listenCtx, device, "tls/443/"+host, &sidecar.SocketListenSettings{AppMode: "raw"}, settings)
		if err == nil {
			echo, err := worldServeTlsEcho(device, listener, serverName, func(line []byte) []byte {
				return fmt.Appendf(nil, "quota-%s: %s\n", host, line)
			}, settings)
			if err != nil {
				listener.Close()
				t.Fatal(err)
			}
			return func() {
				listener.Close()
				echo.Wait()
			}
		}
		// A renewed device may reach sockets before its suspension view
		// sees the removal. Bound the wait for that specific response.
		if !renewed || !errors.Is(err, sidecar.ErrSocketDenied) {
			t.Fatalf("listening on %s: %v", host, err)
		}
		select {
		case <-listenCtx.Done():
			t.Fatalf("reopening %s after renewal: %v", host, listenCtx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

func awaitQuotaDowngradeTlsRefusal(
	t testing.TB,
	ctx context.Context,
	world *World,
	name string,
	spki []byte,
	request []byte,
	settings *WorldTlsSettings,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		_, err := world.VisitTls(ctx, name, spki, request, settings)
		var remote *net.OpError
		if errors.As(err, &remote) && remote.Op == "remote error" && remote.Err.Error() == "tls: unrecognized name" {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for the TLS edge to refuse %s: %v (last visit: %v)", name, ctx.Err(), err)
		case <-time.After(settings.RetryInterval):
		}
	}
}

func requireQuotaDowngradeSuspension(t testing.TB, ctx context.Context, world *World, id server.Id, host string) {
	t.Helper()
	rows, err := model.GetTlsSuspensions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, row := range rows {
		if row.NetworkId != sidecar.Id(id) {
			continue
		}
		count += 1
		if row.Host != host || row.Reason != model.TlsSuspensionReasonQuotaDowngrade || !row.Until.IsZero() {
			t.Fatalf("unexpected durable TLS suspension: %+v", row)
		}
	}
	fields, err := world.t3.Host().Redis.HashGetAll(ctx, sidecar.TlsKillKey(sidecar.Id(id)))
	if err != nil {
		t.Fatal(err)
	}
	if host == "" {
		if count != 0 || len(fields) != 0 {
			t.Fatalf("TLS suspensions before withholding or after renewal: %d rows, %d fields", count, len(fields))
		}
		return
	}
	var entry sidecar.TlsKillEntry
	err = json.Unmarshal(fields[host], &entry)
	if count != 1 || len(fields) != 1 || err != nil || entry.Host != host ||
		entry.Reason != model.TlsSuspensionReasonQuotaDowngrade || !entry.Until.IsZero() {
		t.Fatalf("the downgrade's TLS suspension: %d rows, %d fields, %+v, %v", count, len(fields), entry, err)
	}
}
