//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// WEB-6's names over time, in the network's own zone: a host staff suspend stops answering and comes back, an alias
// Dana releases is nobody's again, and a name a restored database lost is taken back by the key of its certificate and
// by nobody else. A second world has a desktop that serves the network's mail and watches its zone from outside: an MX
// nobody of the network set raises its alarm.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The effect kind the close reads from each network's console: the RRsets its people wrote.
const web6RecordEffect = "zone record"

// Tunables of the two cases.
type web6NamesSettings struct {
	// How long each case's steps may take in all.
	CaseTimeout time.Duration
	// How often a wait asks again, and its bound.
	RetryInterval time.Duration
	Timeout       time.Duration
	// The TTL of the records Dana sets.
	RecordTtl uint32
	// How often the desktop's zone watch passes, production's 6 h, and the least it waits.
	WatchInterval time.Duration
	// How many whole passes a quiet watch is held to.
	QuietPassCount int64
}

func defaultWeb6NamesSettings() *web6NamesSettings {
	return &web6NamesSettings{
		CaseTimeout:    6 * time.Minute,
		RetryInterval:  200 * time.Millisecond,
		Timeout:        time.Minute,
		RecordTtl:      120,
		WatchInterval:  2 * time.Second,
		QuietPassCount: 2,
	}
}

// Two networks with a certificate each, in a world whose zone the case's people edit through the API.
type web6NamesWorld struct {
	stack    *dnsCertsStack
	world    *World
	settings *web6NamesSettings
	run      *userVariantRun
	closing  *caseClose
	// Dana, whose names the case is about, and Kai, a stranger who wants them.
	dana *web6Publisher
	kai  *web6Publisher
	// the newest signed serial the edge answered
	serial uint64
}

// A network with its zone, its Owner's console credential and the device that holds its certificate.
type web6Publisher struct {
	*dnsCertsPublisher
	network    *WorldNetwork
	zone       *sidecar.NetworkDns
	apex       string
	credential string
	leaf       []byte
}

// A host is suspended and comes back, an alias is released for good, and a lost name is reclaimed.
func TestE2eUserWeb6Names(t *testing.T) {
	run := newUserVariantRun(t, "WEB-6", userVariantHosted)
	closing := newCaseClose(t, "WEB-6", defaultPebbleCaseCloseSettings("WEB-6"))
	closing.leaveOut("a zone's records, its answers and staff's actions carry no metered byte", sidecartest.CaseCheckMoney)
	closing.leaveOut("the zone's edits are no statements of the network's log: the case reads the journal and the admin events of each", sidecartest.CaseCheckRecord)
	closing.leaveOut("Dana's console is the API, whose answers the case reads in the step that changes them", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultWeb6NamesSettings()
		certs := defaultDnsCertsSettings()
		certs.NetworkCount = 2
		certs.CertDeviceCount = 1
		certs.PebbleNonceRejectPercent = 0
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge}
		closing.join(worldSettings)
		stack := newDnsCertsStackForWorld(t, certs, worldSettings)
		defer stack.World.Close()
		// the DNS API checks the bearers of the edge, of the certs worker and of the monitor, and a device's order at
		// api's certs routes carries its service token
		for kind, source := range map[string]string{"dns_internal_credential": WorldBlockDns + " request head", "service_token": "api request head"} {
			if err := stack.World.T3().Net().Capture().ExpectCredential(kind, sidecartest.PrivacyClassHandler, source); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := stack.World.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		root := strings.TrimSuffix(stack.Keys.root, ".")
		defer server.Testing_PushAbuseConfig(fmt.Sprintf(
			"protected_names: {roots: [%q], platform: [platform.fixture.example]}\nappeal_url: https://appeals.fixture.example/case\n", root))()
		_, staff, _ := installLifeReportCredentials(t)
		defer controller.InstallAbuseEffects()()
		mailbox := &lifeReportMailbox{}
		defer controller.SetAbuseRecordMailer(mailbox)()

		self := &web6NamesWorld{stack: stack, world: stack.World, settings: settings, run: run, closing: closing}
		self.addPublishers(ctx, t)
		closing.Effects().Read(web6RecordEffect, self.landedRecords)
		self.suspendAndRestoreHost(ctx, t, closing, staff)
		self.releaseAlias(ctx, t)
		self.reclaimLostName(ctx, t)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Dana's and Kai's networks, each with a certificate for its label from the private authority and a visitor served.
func (self *web6NamesWorld) addPublishers(ctx context.Context, t testing.TB) {
	t.Helper()
	certs := self.stack.settings
	networks := []*dnsCertsNetwork{}
	for _, name := range []string{"dana", "kai"} {
		network, err := self.world.AddNetwork(ctx, name, 1, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Tls.CertsResource = self.world.T3().Api().ServiceOrigin("certs")
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := worldAgeNetwork(ctx, network.NetworkId, certs.NetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := self.world.VerifyNetwork(ctx, network, true, nil); err != nil {
			t.Fatal(err)
		}
		if err := web6SavePolicy(ctx, self.world, self.closing, network, certs.DnsAclGrant, certs.TlsAclGrant(time.Now().Add(certs.TlsGrantLife))); err != nil {
			self.world.FailProgress(t, "save "+name+"'s DNS and TLS grants", err, nil)
		}
		zone := userWebDnsZone(t, ctx, self.world, network)
		networks = append(networks, &dnsCertsNetwork{WorldNetwork: network, Root: zone.Root, Apex: dns.CanonicalName(zone.Apex())})
	}
	issued := dnsCertsCertificatesPhase(t, self.stack, certs, networks)
	if len(issued) != len(networks) {
		t.Fatalf("%d of %d publishers hold a certificate", len(issued), len(networks))
	}
	publishers := []*web6Publisher{}
	for i, publisher := range issued {
		certificate, err := publisher.Order()
		if err != nil {
			t.Fatal(err)
		}
		network := networks[i].WorldNetwork
		publishers = append(publishers, &web6Publisher{
			dnsCertsPublisher: publisher,
			network:           network,
			zone:              userWebDnsZone(t, ctx, self.world, network),
			apex:              networks[i].Apex,
			credential:        "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign(),
			leaf:              certificate.Certificate[0],
		})
	}
	self.dana, self.kai = publishers[0], publishers[1]
}

// Saves grants as the network's policy with a private note its Owner leaves above them, and reads both back on the
// Owner's device: the policy is sealed in the network's config, so the note is a canary no server may hold.
func web6SavePolicy(ctx context.Context, world *World, closing *caseClose, network *WorldNetwork, grants ...string) error {
	note := world.T3().Net().Capture().CanaryText("a note in a network's policy")
	source := "// " + note + "\n" + worldAclPolicy(grants...)
	pin, err := world.SaveAclPolicy(ctx, network, network.Owner(), source)
	if err != nil {
		return err
	}
	if err := network.Sync(ctx, pin.GetVersion()); err != nil {
		return err
	}
	follower := network.Owner().Follower()
	base := follower.Client().State().Base()
	head, err := follower.Heads().ReadConfigHead(ctx, base.GetConfigVersion(), base.GetConfigHeadSha256())
	if err != nil {
		return err
	}
	kept, err := head.ReadFile(sidecar.ConfigHeadPolicyPath)
	if err != nil {
		return err
	}
	if string(kept) != source {
		return fmt.Errorf("the Owner's device reads another policy than it saved, of %d bytes", len(kept))
	}
	closing.Screens().Showed(network.Name+"'s desktop", "policy", string(kept))
	return nil
}

// Every RRset a person of either network holds in its zone, as its console lists them.
func (self *web6NamesWorld) landedRecords(ctx context.Context) ([]string, error) {
	landed := []string{}
	for _, publisher := range []*web6Publisher{self.dana, self.kai} {
		status, raw, err := self.world.T3().Api().Call(ctx, http.MethodGet, sidecar.NetworkDnsPath, publisher.credential, nil)
		if err != nil || status != http.StatusOK {
			return nil, fmt.Errorf("read %s's zone: HTTP %d, %v", publisher.network.Name, status, err)
		}
		zone := &sidecar.NetworkDns{}
		if err := json.Unmarshal(raw, zone); err != nil {
			return nil, err
		}
		for _, set := range zone.RecordSets {
			if set.Kind == string(dnsservice.DnsRecordKindUser) {
				landed = append(landed, web6RecordKey(set.Name, set.Type))
			}
		}
	}
	return landed, nil
}

func web6RecordKey(name string, recordType string) string {
	return dns.CanonicalName(name) + " " + recordType
}

// One question to the edge until its answer holds as many records of its own type as want, and the verified answer.
func (self *web6NamesWorld) awaitAnswer(ctx context.Context, t testing.TB, name string, rrType uint16, want int) *dns.Msg {
	t.Helper()
	answer, err := self.world.AwaitDnsAnswer(ctx, name, rrType, func(answer *dns.Msg) bool {
		held := 0
		for _, rr := range answer.Answer {
			if rr.Header().Rrtype == rrType {
				held++
			}
		}
		return held == want
	}, self.stack.settings.Dns)
	if err != nil {
		t.Fatalf("%s %s with %d records: %v, last %v", name, dns.TypeToString[rrType], want, err, answer)
	}
	if 0 < want {
		if err := self.stack.Keys.Verify(answer, dns.CanonicalName(name), rrType, time.Now()); err != nil {
			t.Fatalf("verify %s %s: %v", name, dns.TypeToString[rrType], err)
		}
	}
	return answer
}

// The edge's signed serial, which never goes back and has reached minimum.
func (self *web6NamesWorld) awaitSerial(ctx context.Context, t testing.TB, minimum uint64) {
	t.Helper()
	self.serial = userWebDnsAwaitSerial(t, ctx, self.world, self.stack.Keys, minimum, self.serial, self.stack.settings.Dns)
}

// Staff suspend one of Dana's hosts after a visitor's report. It answers nothing of any type, not even what the zone's
// wildcard answers for a name with no records, while her other name goes on; once staff lift it, it answers what Dana
// had set, with no edit of hers.
func (self *web6NamesWorld) suspendAndRestoreHost(ctx context.Context, t testing.TB, closing *caseClose, staff string) {
	t.Helper()
	host, other := "notes."+self.dana.apex, "inbox."+self.dana.apex
	records := []dns.RR{
		&dns.TXT{Hdr: dns.RR_Header{Name: host, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: self.settings.RecordTtl}, Txt: []string{"the notes host"}},
		&dns.MX{Hdr: dns.RR_Header{Name: other, Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: self.settings.RecordTtl}, Preference: 10, Mx: "mx.remote.example."},
	}
	for _, upsert := range []*sidecar.DnsRecordUpsert{
		{Name: host, Type: "TXT", Ttl: self.settings.RecordTtl, Values: []string{`"the notes host"`}},
		{Name: other, Type: "MX", Ttl: self.settings.RecordTtl, Values: []string{"10 mx.remote.example."}},
	} {
		saved, err := self.world.SetDnsRecord(ctx, self.dana.network.Owner(), upsert, self.stack.settings.Dns)
		if err != nil {
			t.Fatalf("save Dana's %s at %s: %v", upsert.Type, upsert.Name, err)
		}
		closing.Effects().Did(web6RecordEffect, web6RecordKey(upsert.Name, upsert.Type))
		self.awaitSerial(ctx, t, saved.Version)
	}
	userWebDnsReadRecords(t, ctx, self.world, self.stack.Keys, records, self.stack.settings.Dns)

	reported := strings.TrimSuffix(host, ".")
	lifeReportPost(t, ctx, self.world, &handlers.AbuseReportArgs{
		Category: string(model.AbuseCategoryPhishing), Urls: []string{"https://" + reported + "/"},
	}, "")
	var joined controller.AbuseStaffJoinResult
	lifeReportStaffCall(t, ctx, self.world, staff, http.StatusOK, map[string]any{
		"kind": "lookup_join", "join_kind": string(model.AbuseJoinKindHost), "join_key": reported,
	}, &joined)
	if len(joined.Cases) != 1 || joined.Cases[0].NetworkId == nil || *joined.Cases[0].NetworkId != self.dana.network.NetworkId {
		t.Fatalf("the report of %s joined %+v", reported, joined.Cases)
	}
	caseId := joined.Cases[0].CaseId
	before := self.serial
	var suspended controller.AbuseStaffActionResult
	lifeReportStaffCall(t, ctx, self.world, staff, http.StatusOK, map[string]any{
		"kind": "action", "case_id": caseId, "action_kind": string(model.AbuseActionKindHostSuspend), "target": reported,
		"reason": "The fixture host waits for its owner's answer.",
	}, &suspended)
	if suspended.Action == nil || !suspended.Inserted || !suspended.Applied {
		t.Fatalf("staff's suspension of %s: %+v", reported, suspended)
	}
	stopped := func(when string) {
		t.Helper()
		for _, rrType := range []uint16{dns.TypeTXT, dns.TypeA, dns.TypeAAAA, dns.TypeMX} {
			self.awaitAnswer(ctx, t, host, rrType, 0)
		}
		// signed, and naming nothing but the host asked
		userWebDnsCheckNoData(t, ctx, self.world, self.stack.Keys, host, dns.TypeTXT, self.stack.settings.Dns)
		userWebDnsReadRecords(t, ctx, self.world, self.stack.Keys, records[1:], self.stack.settings.Dns)
		t.Logf("%s, %s answers nothing and %s its MX", when, host, other)
	}
	stopped("suspended")
	self.awaitSerial(ctx, t, before+1)
	if self.run.Chaos {
		if err := self.world.Restart(WorldBlockDnsedge); err != nil {
			t.Fatalf("restart the edge while the host is suspended: %v", err)
		}
		self.awaitSerial(ctx, t, self.serial)
		stopped("suspended, with the edge started again")
		self.run.AddFaults(1)
	}
	self.requireCase(ctx, t, caseId, reported, model.AbuseReviewStateUpheld)

	before = self.serial
	var lifted controller.AbuseStaffActionResult
	lifeReportStaffCall(t, ctx, self.world, staff, http.StatusOK, map[string]any{
		"kind": "lift", "case_id": caseId, "action_id": suspended.Action.ActionId, "wrong": true, "reason": "The host is Dana's and is harmless.",
	}, &lifted)
	if !lifted.Inserted || !lifted.Applied {
		t.Fatalf("staff's lift for %s: %+v", reported, lifted)
	}
	self.awaitAnswer(ctx, t, host, dns.TypeTXT, 1)
	userWebDnsReadRecords(t, ctx, self.world, self.stack.Keys, records, self.stack.settings.Dns)
	self.awaitSerial(ctx, t, before+1)
	self.requireCase(ctx, t, caseId, reported, model.AbuseReviewStateLiftedWrong)
}

// Dana's console names the case, its one suspension and how that stands.
func (self *web6NamesWorld) requireCase(ctx context.Context, t testing.TB, caseId server.Id, host string, state model.AbuseReviewState) {
	t.Helper()
	var cases model.AbuseNetworkCasesResult
	lifeReportJson(t, ctx, self.world, http.MethodGet, "/abuse/cases", self.dana.credential, http.StatusOK, nil, &cases)
	if len(cases.Cases) != 1 || cases.Cases[0].CaseId != caseId || len(cases.Cases[0].Actions) != 1 ||
		cases.Cases[0].Actions[0].Kind != model.AbuseActionKindHostSuspend || cases.Cases[0].Actions[0].Target != host ||
		cases.Cases[0].Actions[0].ReviewState != state {
		t.Fatalf("Dana's console shows of the suspension of %s: %+v", host, cases.Cases)
	}
}

// Dana's network name becomes a public alias of her zone, and she releases it. From then on no authority may issue for
// it, and nobody takes it again: not Dana, and not Kai.
func (self *web6NamesWorld) releaseAlias(ctx context.Context, t testing.TB) {
	t.Helper()
	name := self.networkName(ctx, t, self.dana.network.NetworkId)
	full := name + "." + strings.TrimSuffix(self.stack.Keys.root, ".")
	var claimed, released sidecar.DnsAliasAnswer
	self.call(ctx, t, self.dana, sidecar.NetworkDnsAliasClaimPath, &sidecar.DnsAliasClaimRequest{Name: name}, http.StatusOK, &claimed)
	if claimed.Name != full || claimed.State != sidecar.DnsAliasStateLive || claimed.TombstoneTime != nil || claimed.Disclosure == "" {
		t.Fatalf("Dana's claim of %s: %+v", full, claimed)
	}
	before := self.serial
	self.call(ctx, t, self.dana, sidecar.NetworkDnsAliasReleasePath, &sidecar.DnsAliasReleaseRequest{Name: name}, http.StatusOK, &released)
	if released.Name != full || released.State != sidecar.DnsAliasStateRetiring || released.TombstoneTime == nil || !time.Now().Before(*released.TombstoneTime) {
		t.Fatalf("Dana's release of %s: %+v", full, released)
	}
	answer := self.awaitAnswer(ctx, t, full+".", dns.TypeCAA, 1)
	for _, rr := range answer.Answer {
		if caa, ok := rr.(*dns.CAA); ok && (caa.Tag != "issue" || caa.Value != ";") {
			t.Fatalf("a released name still lets an authority issue: %v", caa)
		}
	}
	self.awaitSerial(ctx, t, before+1)
	if refusal := self.call(ctx, t, self.dana, sidecar.NetworkDnsAliasClaimPath, &sidecar.DnsAliasClaimRequest{Name: name}, http.StatusConflict, nil); !strings.Contains(refusal, "never reassigned") {
		t.Fatalf("Dana's second claim of %s was refused with %s", full, refusal)
	}
	self.call(ctx, t, self.kai, sidecar.NetworkDnsAliasClaimPath, &sidecar.DnsAliasClaimRequest{Name: name}, http.StatusConflict, nil)
	var again sidecar.DnsAliasAnswer
	self.call(ctx, t, self.dana, sidecar.NetworkDnsAliasReleasePath, &sidecar.DnsAliasReleaseRequest{Name: name}, http.StatusOK, &again)
	if again.State != sidecar.DnsAliasStateRetiring || again.TombstoneTime == nil || !again.TombstoneTime.Equal(*released.TombstoneTime) {
		t.Fatalf("a second release of %s answered %+v, not the first's end %v", full, again, released.TombstoneTime)
	}
}

// The database is one restored from before Dana's label: the replay of the certificate log finds the name again, held
// for nobody. Kai, who can read the public certificate, cannot take it with his own key, nor with Dana's proof. Her
// device's key takes it back, and the zone, its records and the visitor's way in are hers as before.
func (self *web6NamesWorld) reclaimLostName(ctx context.Context, t testing.TB) {
	t.Helper()
	root := strings.TrimSuffix(self.stack.Keys.root, ".")
	name := strings.TrimSuffix(self.dana.apex, ".")
	label := strings.TrimSuffix(name, "."+root)
	incidentId := sidecar.NewId()
	proof, err := self.dana.Device.Sidecar().TlsSignLabelReclaim(ctx, name, incidentId)
	if err != nil {
		t.Fatalf("sign the reclaim with the certificate's key: %v", err)
	}
	if _, err := self.kai.Device.Sidecar().TlsSignLabelReclaim(ctx, name, incidentId); !errors.Is(err, sidecar.ErrTlsNoIssuedCertificate) {
		t.Fatalf("Kai's device, which holds no certificate of %s, signed its reclaim: %v", name, err)
	}
	kaiKey, err := self.kai.Device.Sidecar().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	stolen, err := (&sidecar.DnsReclaimProof{Name: name, NetworkId: sidecar.Id(self.kai.network.NetworkId), IncidentId: incidentId}).Sign(kaiKey)
	if err != nil {
		t.Fatal(err)
	}
	request := func(networkId server.Id, leaf []byte, signature []byte) *sidecar.DnsLabelReclaimRequest {
		return &sidecar.DnsLabelReclaimRequest{Name: name, NetworkId: sidecar.Id(networkId), IncidentId: incidentId, Leaf: leaf, Signature: signature}
	}

	var lost int64
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(ctx, `DELETE FROM dns_label WHERE root = $1 AND label = $2 AND network_id = $3`,
			self.stack.Keys.root, label, self.dana.network.NetworkId))
		lost = tag.RowsAffected()
	})
	if lost != 1 {
		t.Fatalf("the restored database lost %d rows of %s, want one", lost, name)
	}
	inserted, err := model.ReplayDnsCtNames(ctx, self.stack.Keys.root, server.Id(incidentId),
		[]*model.DnsCtName{{Name: name, LeafSha256: sidecar.DnsReclaimLeafSha256(self.dana.leaf)}}, server.NowUtc())
	if err != nil || inserted != 1 {
		t.Fatalf("the replay of the certificate log put back %d names: %v", inserted, err)
	}
	if networkId, _, err := model.ResolveNetworkLabel(ctx, root, label, false); err == nil {
		t.Fatalf("a name held for nobody resolved to %s", networkId)
	}
	self.call(ctx, t, self.kai, sidecar.NetworkDnsLabelReclaimPath, request(self.kai.network.NetworkId, self.dana.leaf, stolen), http.StatusForbidden, nil)
	self.call(ctx, t, self.kai, sidecar.NetworkDnsLabelReclaimPath, request(self.dana.network.NetworkId, proof.LeafDer, proof.Signature), http.StatusForbidden, nil)
	var reclaimed sidecar.DnsLabelReclaimAnswer
	self.call(ctx, t, self.dana, sidecar.NetworkDnsLabelReclaimPath, request(self.dana.network.NetworkId, proof.LeafDer, proof.Signature), http.StatusOK, &reclaimed)
	if reclaimed.Name != name || reclaimed.Kind != model.DnsLabelKindLabel {
		t.Fatalf("Dana's reclaim of %s answered %+v", name, reclaimed)
	}
	self.call(ctx, t, self.dana, sidecar.NetworkDnsLabelReclaimPath, request(self.dana.network.NetworkId, proof.LeafDer, proof.Signature), http.StatusConflict, nil)

	networkId, kind, err := model.ResolveNetworkLabel(ctx, root, label, false)
	if err != nil || networkId != self.dana.network.NetworkId || kind != sidecar.NetworkLabelKind(model.DnsLabelKindLabel) {
		t.Fatalf("%s is %s's %s after the reclaim: %v", name, networkId, kind, err)
	}
	after := userWebDnsZone(t, ctx, self.world, self.dana.network)
	if dns.CanonicalName(after.Apex()) != self.dana.apex || after.EntryCount != 2 {
		t.Fatalf("Dana's zone after the reclaim is %s with %d records of hers", after.Apex(), after.EntryCount)
	}
	self.awaitSerial(ctx, t, self.serial)
	self.awaitAnswer(ctx, t, "notes."+self.dana.apex, dns.TypeTXT, 1)
	self.awaitAnswer(ctx, t, "inbox."+self.dana.apex, dns.TypeMX, 1)
	dnsCertsVisit(t, ctx, self.stack, self.stack.settings, self.dana.dnsCertsPublisher, self.dana.leaf)

	actions := map[string]int{}
	for _, event := range model.GetNetworkAdminEvents(ctx, self.dana.network.NetworkId, 0, 0) {
		if event.Result == model.AdminEventResultOk {
			actions[event.Action]++
		}
		if event.Action == model.AdminEventActionDnsLabelReclaim && (event.ActorKind != model.AdminEventActorUser || event.ActorId == nil || *event.ActorId != self.dana.network.OwnerUserId) {
			t.Fatalf("the reclaim's event does not name Dana: %+v", event.AdminEvent)
		}
	}
	for action, want := range map[string]int{
		model.AdminEventActionDnsRecords: 2, model.AdminEventActionDnsAliasClaim: 1, model.AdminEventActionDnsAliasRelease: 1, model.AdminEventActionDnsLabelReclaim: 1,
	} {
		if actions[action] != want {
			t.Errorf("Dana's admin events hold %d of %s, want %d", actions[action], action, want)
		}
	}
}

// network's name as its account holds it.
func (self *web6NamesWorld) networkName(ctx context.Context, t testing.TB, networkId server.Id) string {
	t.Helper()
	name := ""
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT network_name FROM network WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&name))
			}
		})
	})
	if name == "" {
		t.Fatalf("network %s has no name", networkId)
	}
	return name
}

// One request of publisher's Owner, asked again while api answers that it has not loaded the network yet. It returns
// the body as it came.
func (self *web6NamesWorld) call(ctx context.Context, t testing.TB, publisher *web6Publisher, path string, request any, wantStatus int, answer any) string {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, self.settings.Timeout)
	defer cancel()
	for {
		status, raw, err := self.world.T3().Api().Call(callCtx, http.MethodPost, path, publisher.credential, request)
		if err == nil && status == http.StatusServiceUnavailable && wantStatus != status {
			select {
			case <-time.After(self.settings.RetryInterval):
				continue
			case <-callCtx.Done():
			}
		}
		if err != nil || status != wantStatus {
			t.Fatalf("%s's POST %s answered HTTP %d, want %d: %s, %v", publisher.network.Name, path, status, wantStatus, raw, err)
		}
		if answer != nil {
			if err := json.Unmarshal(raw, answer); err != nil {
				t.Fatalf("decode %s: %v", path, err)
			}
		}
		return string(raw)
	}
}

// Asks check every interval until it answers nil or ctx ends, and then returns its last error.
func web6Wait(ctx context.Context, interval time.Duration, check func() error) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		err := check()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-ticker.C:
		}
	}
}

// One of the two public resolvers the desktop's watch asks, over the world's DNS edge.
type web6Resolver struct {
	forwarder sidecar.DnsWatchForwarder
	// the RRset a pass always asks, whose questions count the passes
	passName string
	passes   atomic.Int64
	offline  atomic.Bool
}

// See sidecar.DnsWatchForwarder.
func (self *web6Resolver) Forward(ctx context.Context, qType dnsmessage.Type, domain string) ([]byte, bool) {
	if qType == dnsmessage.TypeMX && dns.CanonicalName(domain) == self.passName {
		self.passes.Add(1)
	}
	if self.offline.Load() {
		return nil, false
	}
	return self.forwarder.Forward(ctx, qType, domain)
}

// A desktop that serves the network's mail, with its zone watch asking the two resolvers.
type web6Watch struct {
	settings  *web6NamesSettings
	desktop   *sidecart3.T3Device
	resolvers []*web6Resolver

	stateLock sync.Mutex
	alarms    []sidecar.SidecarDnsAlarm
}

// Adds the zone watch to desktop as ur daemon adds it, before its mail starts.
func startWeb6Watch(t testing.TB, world *World, desktop *sidecart3.T3Device, apex string, settings *web6NamesSettings) *web6Watch {
	t.Helper()
	self := &web6Watch{settings: settings, desktop: desktop}
	watch := sidecar.DefaultDnsWatchComponentSettings()
	watch.Watch.Interval, watch.Watch.Jitter = settings.WatchInterval, 0
	forwarders := &sidecar.DnsWatchForwarders{}
	for _, name := range []string{"resolver-a", "resolver-b"} {
		resolver := &web6Resolver{forwarder: world.dnssec.As(name), passName: apex}
		self.resolvers = append(self.resolvers, resolver)
		forwarders.Forwarders = append(forwarders.Forwarders, resolver)
	}
	watch.Doh.ForwarderFactory = func() (*sidecar.DnsWatchForwarders, error) { return forwarders, nil }
	remove := desktop.Sidecar().AddEventCallback(func(event sidecar.SidecarEvent) {
		if event.Kind == sidecar.SidecarEventDnsAlarm {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.alarms = append(self.alarms, event.DnsAlarm)
		}
	})
	world.T3().OnClose(remove)
	for _, component := range []sidecar.SidecarComponent{desktop.Sidecar().NewDnsComponent(), desktop.Sidecar().NewDnsWatchComponent(watch)} {
		if _, err := desktop.Sidecar().AddComponent(component); err != nil {
			t.Fatalf("add %s to the desktop: %v", component.Name(), err)
		}
	}
	return self
}

// The alarms raised so far.
func (self *web6Watch) heard() []sidecar.SidecarDnsAlarm {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.alarms)
}

// Waits until count passes began and ended after now, each asking the first resolver for the apex's MX once.
func (self *web6Watch) awaitPasses(ctx context.Context, t testing.TB, count int64) {
	t.Helper()
	// the pass under way may have asked already, and the last counted one must have ended
	target := self.resolvers[0].passes.Load() + count + 2
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.Timeout)
	defer cancel()
	if err := web6Wait(waitCtx, self.settings.RetryInterval, func() error {
		if passes := self.resolvers[0].passes.Load(); passes < target {
			return fmt.Errorf("%d of %d passes", passes, target)
		}
		return nil
	}); err != nil {
		t.Fatalf("the desktop's zone watch did not go on: %v", err)
	}
}

// A desktop of Dana's serves her network's mail and watches the zone from outside. Its passes are quiet while the zone
// answers what the network set. Then the zone answers an MX nobody of the network set, which would take her mail
// elsewhere, and the desktop alarms, though the network's console shows the same record; once it is gone, the passes are
// quiet again. With chaos one of the resolvers fails meanwhile: the desktop says its watch is degraded, and alarms.
func TestE2eUserWeb6ZoneWatch(t *testing.T) {
	run := newUserVariantRun(t, "WEB-6", userVariantHosted)
	closing := newCaseClose(t, "WEB-6", nil)
	closing.leaveOut("the desktop asks its resolvers and sends nothing metered", sidecartest.CaseCheckMoney)
	closing.leaveOut("an alarm is the desktop's event and no entry of a record", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case waits for each alarm in the step that causes it", sidecartest.CaseCheckScreen)
	closing.leaveOut("the case sets nothing itself: the forged record is not a person's, and it is taken away again", sidecartest.CaseCheckOnce)
	if err := closing.Surprises().Expect("the zone answers an MX nobody of the network set", sidecartest.CaseSurpriseAlarm, "dns_alarm", 1, 200); err != nil {
		t.Fatal(err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultWeb6NamesSettings()
		mail := defaultWorldSmokeMailSettings()
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		// the DNS API checks the edge's bearer
		if err := world.T3().Net().Capture().ExpectCredential("dns_internal_credential", sidecartest.PrivacyClassHandler, WorldBlockDns+" request head"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldAgeNetwork(ctx, network.NetworkId, defaultDnsCertsSettings().NetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
			t.Fatal(err)
		}
		desktop := network.Owner()
		if err := web6SavePolicy(ctx, world, closing, network, mail.AclGrants...); err != nil {
			world.FailProgress(t, "save the mail grants", err, nil)
		}
		if _, err := world.InstallApprovalGate(ctx, desktop); err != nil {
			t.Fatal(err)
		}
		zone, err := worldDeviceZone(ctx, desktop)
		if err != nil {
			t.Fatal(err)
		}
		apex := dns.CanonicalName(zone.Apex())
		watch := startWeb6Watch(t, world, desktop, apex, settings)
		client, err := world.StartMail(ctx, desktop, true, mail.Mail)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, desktop, client, mail.Mail); err != nil {
			world.FailProgress(t, "the network's mail", err, nil)
		}
		if _, err := world.AwaitMailReceiver(ctx, desktop, client, mail.Mail); err != nil {
			world.FailProgress(t, "the desktop's receiver", err, nil)
		}
		key, err := desktop.Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spkiSha256 := key.SpkiSha256()
		found, err := world.AwaitMailDns(ctx, strings.TrimSuffix(apex, "."), [][]byte{spkiSha256[:]}, nil)
		if err != nil {
			world.FailProgress(t, "the network's mail records", err, nil)
		}
		if found.MxHost != "mx."+strings.TrimSuffix(apex, ".") {
			t.Fatalf("the network's MX names %s", found.MxHost)
		}

		// a pass that began before the records were out may still alarm
		watch.awaitPasses(ctx, t, 1)
		quiet := func(when string) {
			t.Helper()
			before := len(watch.heard())
			watch.awaitPasses(ctx, t, settings.QuietPassCount)
			if alarms := watch.heard()[before:]; len(alarms) != 0 {
				t.Fatalf("%s, the desktop raised %v", when, alarms)
			}
			if desktop.Sidecar().Status().ZoneWatchDegraded {
				t.Fatalf("%s, the desktop calls its watch degraded", when)
			}
		}
		quiet("with the zone as the network set it")

		rightful := web6ZoneRecord(ctx, t, world, network, apex, "MX")
		if run.Chaos {
			watch.resolvers[1].offline.Store(true)
			watch.awaitPasses(ctx, t, 1)
			if !desktop.Sidecar().Status().ZoneWatchDegraded {
				t.Fatal("with a resolver down, the desktop does not call its watch degraded")
			}
			run.AddFaults(1)
		}
		before := len(watch.heard())
		web6WriteMx(ctx, t, zone.Root, network.NetworkId, apex, rightful.Ttl, "10 mx.elsewhere.example.")
		waitCtx, stopWait := context.WithTimeout(ctx, settings.Timeout)
		err = web6Wait(waitCtx, settings.RetryInterval, func() error {
			if alarms := watch.heard()[before:]; !slices.Contains(alarms, sidecar.SidecarDnsAlarmUnrequested) {
				return fmt.Errorf("the desktop raised %v", alarms)
			}
			return nil
		})
		stopWait()
		if err != nil {
			t.Fatalf("the zone answers an MX nobody set, with no alarm: %v", err)
		}
		if shown := web6ZoneRecord(ctx, t, world, network, apex, "MX"); !slices.Equal(shown.Values, []string{"10 mx.elsewhere.example."}) {
			t.Fatalf("the console shows %v beside the forged MX", shown.Values)
		}

		web6WriteMx(ctx, t, zone.Root, network.NetworkId, apex, rightful.Ttl, rightful.Values...)
		if _, err := world.AwaitDnsAnswer(ctx, apex, dns.TypeMX, func(answer *dns.Msg) bool {
			return slices.ContainsFunc(answer.Answer, func(rr dns.RR) bool {
				mx, ok := rr.(*dns.MX)
				return ok && dns.CanonicalName(mx.Mx) == "mx."+apex
			})
		}, nil); err != nil {
			t.Fatalf("the network's own MX did not come back: %v", err)
		}
		watch.resolvers[1].offline.Store(false)
		watch.awaitPasses(ctx, t, 1)
		quiet("with the network's own MX back")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The RRset of recordType the network's console shows at name.
func web6ZoneRecord(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, name string, recordType string) sidecar.DnsZoneRecordSet {
	t.Helper()
	for _, set := range userWebDnsZone(t, ctx, world, network).RecordSets {
		if dns.CanonicalName(set.Name) == name && set.Type == recordType {
			return set
		}
	}
	t.Fatalf("the zone shows no %s at %s", recordType, name)
	return sidecar.DnsZoneRecordSet{}
}

// Writes the MX at the apex as a server's operator could, past every person of the network.
func web6WriteMx(ctx context.Context, t testing.TB, root string, networkId server.Id, apex string, ttl uint32, values ...string) {
	t.Helper()
	if _, err := model.DnsWrite(ctx, &model.DnsWriteArgs{
		Root:      dns.CanonicalName(root),
		NetworkId: networkId,
		Upserts:   []dnsservice.DnsRecordSet{{Owner: apex, Type: dns.TypeMX, Ttl: ttl, Kind: dnsservice.DnsRecordKindSystem, Rdata: values}},
	}); err != nil {
		t.Fatalf("write %v at %s: %v", values, apex, err)
	}
}
