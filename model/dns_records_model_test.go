//go:build sidecar_pending

package model

// §12.8's record API (dns_records_model.go; DNS-M5-12, §22.5's §12 row): a write and its admin event, the
// compare-and-swap losing, each refusal in its order with no journal row, entries at the limit under two writers on a
// barrier, and under a decision the gate's legs through the real write: a retry past not_after with a stale version
// answers the stored bytes with no write, two racers for one effect key write once, an action mismatch is refused
// and a decision is spent once. The abuse facts and the limits are fixtures (SetDnsRecordsAbuseGate,
// Testing_SetDnsLimits); the decisions are real, signed by approval_use_model_test.go's fixture devices.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// Limits by key, -1 for a key it does not hold; only dns_entries is lifted by a higher tier.
type testDnsLimits struct {
	stateLock sync.Mutex
	limits    map[string]int64
}

func (self *testDnsLimits) LimitInTx(ctx context.Context, tx server.PgTx, networkId server.Id, limitKey string) (int64, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if limit, ok := self.limits[limitKey]; ok {
		return limit, true
	}
	return -1, true
}

func (self *testDnsLimits) UpgradeInTx(ctx context.Context, tx server.PgTx, networkId server.Id, limitKey string, usedCount int64) bool {
	return limitKey == DnsEntriesLimitKey
}

func (self *testDnsLimits) set(limitKey string, limit int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.limits[limitKey] = limit
}

// One root, one network with its label, its abuse facts and the limits.
type testDnsRecordsWorld struct {
	root      string
	networkId server.Id
	apex      string
	abuse     *sidecartest.FakeAbuseGate
	limits    *testDnsLimits
}

// A world whose network stands at standing, verified or not, with no limit set.
func newTestDnsRecordsWorld(t testing.TB, ctx context.Context, standing sidecar.AbuseStanding, verified bool) *testDnsRecordsWorld {
	t.Helper()
	root := testDnsRoot(t, ctx)
	networkId, apex := testDnsNetwork(t, ctx, root)
	world := &testDnsRecordsWorld{
		root:      root,
		networkId: networkId,
		apex:      apex,
		abuse:     sidecartest.NewFakeAbuseGate(),
		limits:    &testDnsLimits{limits: map[string]int64{}},
	}
	world.abuse.Set(connect.Id(networkId), standing, verified)
	t.Cleanup(SetDnsRecordsAbuseGate(world.abuse))
	t.Cleanup(Testing_SetDnsLimits(world.limits))
	return world
}

// A write as the network's credential would send it.
func (self *testDnsRecordsWorld) write(ctx context.Context, request *sidecar.DnsRecordsRequest) ([]byte, error) {
	return WriteDnsRecords(ctx, &DnsRecordsWrite{
		Root:    self.root,
		Caller:  &DnsRecordsCaller{NetworkId: self.networkId, ActorKind: AdminEventActorSystem},
		Request: request,
	})
}

// The root's serial now.
func (self *testDnsRecordsWorld) serial(t testing.TB, ctx context.Context) uint64 {
	t.Helper()
	state, err := GetDnsRootState(ctx, self.root)
	if err != nil {
		t.Fatal(err)
	}
	return state.Serial
}

// One upsert of type with values at owner, and the TTL left to the default.
func testDnsUpsert(owner string, rrType string, values ...string) *sidecar.DnsRecordsRequest {
	return &sidecar.DnsRecordsRequest{Upserts: []sidecar.DnsRecordUpsert{{Name: owner, Type: rrType, Values: values}}}
}

// The version an answer names.
func testDnsAnswerVersion(t testing.TB, body []byte) uint64 {
	t.Helper()
	answer := &sidecar.DnsRecordsAnswer{}
	if err := json.Unmarshal(body, answer); err != nil {
		t.Fatalf("answer %q: %v", body, err)
	}
	return answer.Version
}

// err as the refusal it should be.
func testDnsApiError(t testing.TB, err error) *sidecar.DnsApiError {
	t.Helper()
	apiError := &sidecar.DnsApiError{}
	if !errors.As(err, &apiError) {
		t.Fatalf("not a refusal: %v", err)
	}
	return apiError
}

// A value the zone would hold only a part of, as a DKIM key given with no quotes, is refused before anything is written,
// and the same text between quotes is kept whole.
func TestDnsRecordsRefuseAValueTheZoneWouldCut(t *testing.T) {
	root, owner := "root.example.", "mail._domainkey.lbl0000001.root.example."
	settings := DefaultDnsRecordsSettings()
	for _, value := range []string{"v=DKIM1; k=rsa; p=AAAA", `"v=DMARC1" ; p=reject`, "( one )", "v=spf1 include:_spf.example -all"} {
		_, err := parseDnsRecordsRequest(root, testDnsUpsert(owner, "TXT", value), 300, settings)
		if err == nil {
			t.Fatalf("%s was taken", value)
		}
		if apiError := testDnsApiError(t, err); apiError.Status != http.StatusBadRequest || apiError.Code != sidecar.DnsApiCodeInvalid {
			t.Errorf("%s: %+v", value, apiError)
		}
	}
	parsed, err := parseDnsRecordsRequest(root, testDnsUpsert(owner, "TXT", `"v=DKIM1; k=rsa; p=AAAA"`), 300, settings)
	if err != nil || len(parsed.upserts) != 1 || !slices.Equal(parsed.upserts[0].Rdata, []string{`"v=DKIM1; k=rsa; p=AAAA"`}) {
		t.Errorf("a quoted value: %+v, %v", parsed, err)
	}
	// the fields of another type are no strings
	parsed, err = parseDnsRecordsRequest(root, testDnsUpsert(owner, "MX", "10 mail.example."), 300, settings)
	if err != nil || len(parsed.upserts) != 1 || !slices.Equal(parsed.upserts[0].Rdata, []string{"10 mail.example."}) {
		t.Errorf("an MX: %+v, %v", parsed, err)
	}
}

// A write lands its RRsets in one serial with one admin event, the zone's set made on first need, the answer naming
// the version; GET /network/dns shows them with dns_entries' count; a delete removes one and a write of what the zone
// holds takes no serial.
func TestDnsRecordsWriteLandsAndShows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		world.limits.set(DnsEntriesLimitKey, 10)
		request := &sidecar.DnsRecordsRequest{
			Upserts: []sidecar.DnsRecordUpsert{
				{Name: "shop." + world.apex, Type: "A", Values: []string{"11.22.33.10", "11.22.33.11"}},
				{Name: "_note.shop." + world.apex, Type: "TXT", Ttl: 600, Values: []string{`"synthetic note"`}},
			},
		}
		body, err := world.write(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		version := testDnsAnswerVersion(t, body)
		if version != world.serial(t, ctx) {
			t.Fatalf("version %d, serial %d", version, world.serial(t, ctx))
		}
		view, err := GetNetworkDns(ctx, world.root, world.networkId)
		if err != nil {
			t.Fatal(err)
		}
		if view.Version != version || view.EntryCount != 2 || view.EntryLimit != 10 || view.Apex() != world.apex {
			t.Fatalf("view %+v", view)
		}
		kinds := map[string]string{}
		for _, recordSet := range view.RecordSets {
			kinds[recordSet.Name+" "+recordSet.Type] = recordSet.Kind
		}
		if kinds["shop."+world.apex+" A"] != "user" || kinds["_note.shop."+world.apex+" TXT"] != "user" || kinds[world.apex+" TXT"] != "system" {
			t.Fatalf("kinds %v", kinds)
		}
		events := GetNetworkAdminEvents(ctx, world.networkId, 0, 100)
		recordEvents := 0
		for _, event := range events {
			if event.Action == AdminEventActionDnsRecords {
				recordEvents += 1
			}
		}
		if recordEvents != 1 {
			t.Fatalf("%d record events", recordEvents)
		}

		// the same RRset again takes no serial
		again, err := world.write(ctx, testDnsUpsert("shop."+world.apex, "A", "11.22.33.11", "11.22.33.10"))
		if err != nil || testDnsAnswerVersion(t, again) != version || world.serial(t, ctx) != version {
			t.Fatalf("a write of what the zone holds: %s %v", again, err)
		}
		deleted, err := world.write(ctx, &sidecar.DnsRecordsRequest{
			ExpectVersion: &version,
			Deletes:       []sidecar.DnsRecordDelete{{Name: "shop." + world.apex, Type: "A"}},
		})
		if err != nil || testDnsAnswerVersion(t, deleted) <= version {
			t.Fatalf("a delete: %s %v", deleted, err)
		}
		if count := DnsEntryCount(ctx, world.networkId); count != 1 {
			t.Fatalf("%d entries after the delete", count)
		}
	})
}

// Two writers that read one version: the first wins, the second loses with 409 and writes nothing.
func TestDnsRecordsCompareAndSwapLoses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		view, err := GetNetworkDns(ctx, world.root, world.networkId)
		if err != nil {
			t.Fatal(err)
		}
		read := view.Version
		first := testDnsUpsert("alpha."+world.apex, "TXT", `"first"`)
		first.ExpectVersion = &read
		if _, err := world.write(ctx, first); err != nil {
			t.Fatal(err)
		}
		serial := world.serial(t, ctx)
		second := testDnsUpsert("bravo."+world.apex, "TXT", `"second"`)
		second.ExpectVersion = &read
		_, err = world.write(ctx, second)
		if apiError := testDnsApiError(t, err); apiError.Status != http.StatusConflict || apiError.Code != sidecar.DnsApiCodeVersionConflict {
			t.Fatalf("the loser: %+v", apiError)
		}
		if world.serial(t, ctx) != serial {
			t.Fatalf("the loser wrote")
		}
	})
}

// Each refusal answers in §12.8's order, a public name's verification before probation's types and the limits, and
// none writes a journal row.
func TestDnsRecordsRefusesInOrder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cases := []struct {
			name     string
			standing sidecar.AbuseStanding
			verified bool
			limits   map[string]int64
			// written first, standing, verified and with no limit
			before  func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest
			request func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest
			status  int
			code    string
			limit   string
			// what the message says, where the case holds it
			reason string
		}{
			{
				name:     "unverified public name",
				standing: sidecar.AbuseStandingProbation,
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("shop."+world.apex, "A", "11.22.33.10")
				},
				status: http.StatusPaymentRequired, code: sidecar.DnsApiCodeQuota, limit: DnsVerificationLimitKey,
			},
			{
				name:     "probation's types",
				standing: sidecar.AbuseStandingRestricted, verified: true,
				limits: map[string]int64{DnsEntriesLimitKey: 0},
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("shop."+world.apex, "CNAME", "target.example.")
				},
				status: http.StatusForbidden, code: sidecar.DnsApiCodeRefused,
			},
			{
				name:     "probation's count",
				standing: sidecar.AbuseStandingProbation, verified: true,
				limits: map[string]int64{DnsEntriesLimitKey: 10, DnsProbationEntriesLimitKey: 1},
				before: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("alpha."+world.apex, "TXT", `"a"`)
				},
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("bravo."+world.apex, "TXT", `"b"`)
				},
				status: http.StatusTooManyRequests, code: sidecar.DnsApiCodeQuota, limit: DnsProbationEntriesLimitKey,
			},
			{
				name:     "dns_entries",
				standing: sidecar.AbuseStandingStandard, verified: true,
				limits: map[string]int64{DnsEntriesLimitKey: 1, DnsChangesPerHourLimitKey: 0},
				before: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("alpha."+world.apex, "TXT", `"a"`)
				},
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("bravo."+world.apex, "TXT", `"b"`)
				},
				status: http.StatusPaymentRequired, code: sidecar.DnsApiCodeQuota, limit: DnsEntriesLimitKey,
			},
			{
				name:     "dns_changes_per_hour",
				standing: sidecar.AbuseStandingStandard, verified: true,
				limits: map[string]int64{DnsChangesPerHourLimitKey: 1},
				before: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("alpha."+world.apex, "TXT", `"a"`)
				},
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("alpha."+world.apex, "TXT", `"a again"`)
				},
				status: http.StatusTooManyRequests, code: sidecar.DnsApiCodeQuota, limit: DnsChangesPerHourLimitKey,
			},
			{
				name:     "§12.7's address rule",
				standing: sidecar.AbuseStandingStandard, verified: true,
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("shop."+world.apex, "A", "10.0.0.1")
				},
				status: http.StatusBadRequest, code: sidecar.DnsApiCodeInvalid,
			},
			{
				name:     "a system record",
				standing: sidecar.AbuseStandingStandard, verified: true,
				before: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("alpha."+world.apex, "TXT", `"a"`)
				},
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return &sidecar.DnsRecordsRequest{Deletes: []sidecar.DnsRecordDelete{{Name: world.apex, Type: "TXT"}}}
				},
				status: http.StatusBadRequest, code: sidecar.DnsApiCodeInvalid,
			},
			{
				name:     "a TXT at the apex, where the system's SPF is",
				standing: sidecar.AbuseStandingStandard, verified: true,
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert(world.apex, "TXT", `"site-verification=1"`)
				},
				status: http.StatusBadRequest, code: sidecar.DnsApiCodeInvalid, reason: "is the system's",
			},
			{
				// the system's v=spf1 -all is 11 bytes of the set
				name:     "990 bytes of TXT at the apex beside the system's",
				standing: sidecar.AbuseStandingStandard, verified: true,
				before: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("alpha."+world.apex, "TXT", `"a"`)
				},
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert(world.apex, "TXT", strings.TrimSpace(strings.Repeat(`"`+strings.Repeat("x", 198)+`" `, 5)))
				},
				status: http.StatusBadRequest, code: sidecar.DnsApiCodeInvalid, reason: "TXT would hold 1001 bytes, more than 1000",
			},
			{
				name:     "the screen",
				standing: sidecar.AbuseStandingStandard, verified: true,
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("paypal."+world.apex, "TXT", `"x"`)
				},
				status: http.StatusForbidden, code: sidecar.DnsApiCodeRefused,
			},
			{
				// held for review with a case (QD-235, ABUSE-M5-08)
				name:     "the screen's review",
				standing: sidecar.AbuseStandingStandard, verified: true,
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("paypal-login."+world.apex, "TXT", `"x"`)
				},
				status: http.StatusTooManyRequests, code: sidecar.DnsApiCodeQuota, limit: AbuseScreenReviewLimitKey,
			},
			{
				name:     "a name outside the zone",
				standing: sidecar.AbuseStandingStandard, verified: true,
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("www.another0."+world.root, "TXT", `"x"`)
				},
				status: http.StatusBadRequest, code: sidecar.DnsApiCodeInvalid,
			},
			{
				name:     "suspended",
				standing: sidecar.AbuseStandingSuspended, verified: true,
				request: func(world *testDnsRecordsWorld) *sidecar.DnsRecordsRequest {
					return testDnsUpsert("alpha."+world.apex, "TXT", `"a"`)
				},
				status: http.StatusForbidden, code: sidecar.DnsApiCodeRefused,
			},
		}
		for _, c := range cases {
			world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
			if c.before != nil {
				if _, err := world.write(ctx, c.before(world)); err != nil {
					t.Fatalf("%s: the write before: %v", c.name, err)
				}
			}
			world.abuse.Set(connect.Id(world.networkId), c.standing, c.verified)
			for limitKey, limit := range c.limits {
				world.limits.set(limitKey, limit)
			}
			serial := world.serial(t, ctx)
			_, err := world.write(ctx, c.request(world))
			apiError := testDnsApiError(t, err)
			if apiError.Status != c.status || apiError.Code != c.code {
				t.Errorf("%s: %+v, want %d %s", c.name, apiError, c.status, c.code)
			}
			if !strings.Contains(err.Error(), c.reason) {
				t.Errorf("%s: refused as %v, not for %q", c.name, err, c.reason)
			}
			if c.limit != "" && (apiError.Refusal == nil || apiError.Refusal.LimitKey != c.limit) {
				t.Errorf("%s: refusal %+v, want %s", c.name, apiError.Refusal, c.limit)
			}
			if c.limit == DnsChangesPerHourLimitKey && (apiError.Refusal == nil || apiError.Refusal.RetryAfterMs == 0) {
				t.Errorf("%s: no window to wait", c.name)
			}
			if world.serial(t, ctx) != serial {
				t.Errorf("%s: a refusal wrote", c.name)
			}
		}
	})
}

// A label from before its zone was drawn with it gets the zone's set in its first write, which may not take the place of
// the set's own SPF at the apex: refused, nothing lands, and the next write makes the zone whole.
func TestDnsRecordsFirstWriteKeepsTheSystemsApex(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, table := range []string{"network_dns_record", "network_dns_zone"} {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM `+table+` WHERE network_id = $1`, world.networkId))
			}
		})
		serial := world.serial(t, ctx)
		_, err := world.write(ctx, testDnsUpsert(world.apex, "TXT", `"site-verification=1"`))
		if apiError := testDnsApiError(t, err); apiError.Status != http.StatusBadRequest || !strings.Contains(err.Error(), "is the system's") {
			t.Fatalf("a first write took the apex's TXT: %v", err)
		}
		if world.serial(t, ctx) != serial {
			t.Fatal("the refusal wrote")
		}
		if _, err := world.write(ctx, testDnsUpsert("alpha."+world.apex, "TXT", `"a"`)); err != nil {
			t.Fatal(err)
		}
		set := testDnsSnapshotRows(t, ctx, world.root)[dnsservice.DnsRecordKey{Owner: world.apex, Type: dns.TypeTXT}]
		if len(set.Rdata) != 1 || set.Rdata[0] != `"v=spf1 -all"` {
			t.Fatalf("the zone's first set holds %+v at its apex", set)
		}
	})
}

// QD-807: a new owner's host labels take the host screen, the brand rules and §12.7's owners, not §12.5's reserved
// block. www, api, status and login write in the network's own zone, at the host, below an underscore label and
// under a wildcard, and show in GET /network/dns; a listed brand without its verified domain is refused 403 and
// writes once the network verifies one of the brand's domains; §12.7's owners, mx, mail, mta-sts, b, a system
// underscore owner and a word-number label, stay refused; no refusal writes a journal row. Labels keep the block: the
// draw's screen still refuses www and api below <root>.
func TestDnsRecordsScreenHostsInTheZone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		reservedHosts := []string{"www", "api", "status", "login"}
		for index, host := range reservedHosts {
			_, err := world.write(ctx, &sidecar.DnsRecordsRequest{
				Upserts: []sidecar.DnsRecordUpsert{
					{Name: host + "." + world.apex, Type: "A", Values: []string{fmt.Sprintf("11.22.33.%d", 10+index)}},
					{Name: "_note." + host + "." + world.apex, Type: "TXT", Values: []string{`"synthetic note"`}},
					{Name: "*." + host + "." + world.apex, Type: "A", Values: []string{fmt.Sprintf("11.22.34.%d", 10+index)}},
				},
			})
			if err != nil {
				t.Fatalf("%s: %v", host, err)
			}
		}
		view, err := GetNetworkDns(ctx, world.root, world.networkId)
		if err != nil {
			t.Fatal(err)
		}
		kinds := map[string]string{}
		for _, recordSet := range view.RecordSets {
			kinds[recordSet.Name+" "+recordSet.Type] = recordSet.Kind
		}
		for _, host := range reservedHosts {
			for _, key := range []string{host + "." + world.apex + " A", "_note." + host + "." + world.apex + " TXT", "*." + host + "." + world.apex + " A"} {
				if kinds[key] != "user" {
					t.Errorf("%s: kind %q", key, kinds[key])
				}
			}
		}

		refuse := func(owner string, status int, code string) {
			t.Helper()
			serial := world.serial(t, ctx)
			_, err := world.write(ctx, testDnsUpsert(owner, "TXT", `"x"`))
			if apiError := testDnsApiError(t, err); apiError.Status != status || apiError.Code != code {
				t.Errorf("%s: %+v, want %d %s", owner, apiError, status, code)
			}
			if world.serial(t, ctx) != serial {
				t.Errorf("%s: a refusal wrote", owner)
			}
		}
		// §12.7's owners, which the validator refuses before the screen and the screen would refuse too
		for _, owner := range []string{"mx", "mail", "mta-sts", "b", "_dmarc", "otter-4821", "_note.otter-4821"} {
			refuse(owner+"."+world.apex, http.StatusBadRequest, sidecar.DnsApiCodeInvalid)
		}
		// a listed brand, as a host and as the host of a deeper owner, until the network verifies its domain
		for _, owner := range []string{"paypal", "www-paypal", "_note.paypal"} {
			refuse(owner+"."+world.apex, http.StatusForbidden, sidecar.DnsApiCodeRefused)
		}
		var brandDomains []string
		for _, brand := range sidecar.ScreenBrands() {
			if brand.Brand == "paypal" {
				brandDomains = brand.Domains
			}
		}
		if len(brandDomains) == 0 {
			t.Fatal("the screen lists no domain for the brand")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_domain (network_id, domain, challenge, verify_time, check_time) VALUES ($1, $2, $3, $4, $4)`,
				world.networkId, brandDomains[0], "synthetic-challenge", server.NowUtc(),
			))
		})
		if _, err := world.write(ctx, testDnsUpsert("paypal."+world.apex, "TXT", `"x"`)); err != nil {
			t.Fatalf("the brand with its domain verified: %v", err)
		}

		// a label is still drawn from below <root>, where §12.5's block keeps www and api
		for _, label := range []string{"www", "api", "status", "login"} {
			if DefaultDnsNameScreen(label) {
				t.Errorf("the label draw's screen allows %s", label)
			}
		}
	})
}

// With no abuse facts installed every write answers unavailable, the closed direction.
func TestDnsRecordsUnavailableWithoutStanding(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		restore := SetDnsRecordsAbuseGate(nil)
		defer restore()
		_, err := world.write(ctx, testDnsUpsert("alpha."+world.apex, "TXT", `"a"`))
		if apiError := testDnsApiError(t, err); apiError.Status != http.StatusServiceUnavailable {
			t.Fatalf("%+v", apiError)
		}
	})
}

// The wait before a write has the gate itself read a network that nobody asked for, so the write judges by what it read. With
// no store.
func TestAwaitDnsStandingLoadsTheNetwork(t *testing.T) {
	clock := newTestAbuseClock()
	snapshot := testAbuseHardDenySnapshot(t, &testAbuseHardDenySource{}, clock)
	load := newTestAbuseGateLoad()
	networkId := server.NewId()
	load.put(networkId, testAbuseFacts(clock.Now(), 30*testAbuseDay, nil, true))
	gate, _ := testAbuseGate(t, snapshot, load, clock, nil)
	t.Cleanup(SetDnsRecordsAbuseGate(gate))
	awaitDnsStanding(t.Context(), networkId)
	standing, standingLoaded := gate.Standing(connect.Id(networkId))
	verified, verifiedLoaded := gate.Verified(connect.Id(networkId))
	if !standingLoaded || standing != AbuseStandingStandard || !verifiedLoaded || !verified {
		t.Fatalf("after the wait: standing %q loaded %t, verified %t loaded %t", standing, standingLoaded, verified, verifiedLoaded)
	}
}

// A gate that has loaded no network until a request waits for one, as NetworkAbuseGate after its process started.
type testDnsLoadingGate struct {
	*sidecartest.FakeAbuseGate
	loads bool
}

func (self *testDnsLoadingGate) AwaitStanding(ctx context.Context, networkId connect.Id) (sidecar.AbuseStanding, bool) {
	if self.loads {
		self.Set(networkId, sidecar.AbuseStandingStandard, true)
		return self.Standing(networkId)
	}
	<-ctx.Done()
	return "", false
}

// A network's first write, and its first claim of an alias, wait for the standing that they made the gate load, and land.
// Where the load does not end they answer unavailable once StandingWait has passed.
func TestDnsRecordsFirstWriteWaitsForTheStanding(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		for _, loads := range []bool{true, false} {
			for _, claims := range []bool{false, true} {
				world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
				gate := &testDnsLoadingGate{FakeAbuseGate: sidecartest.NewFakeAbuseGate(), loads: loads}
				restoreGate := SetDnsRecordsAbuseGate(gate)
				settings := DefaultDnsRecordsSettings()
				if !loads {
					settings.StandingWait = 20 * time.Millisecond
				}
				restoreSettings := Testing_SetDnsRecordsSettings(settings)
				var err error
				if claims {
					_, err = world.claimAlias(ctx, getTestNetworkName(t, ctx, world.networkId))
				} else {
					_, err = world.write(ctx, testDnsUpsert("alpha."+world.apex, "TXT", `"a"`))
				}
				restoreSettings()
				restoreGate()
				if loads && err != nil {
					t.Fatalf("claims %t: the first request was refused: %v", claims, err)
				}
				if !loads {
					if apiError := testDnsApiError(t, err); apiError.Status != http.StatusServiceUnavailable {
						t.Fatalf("claims %t: %+v, want unavailable", claims, apiError)
					}
				}
			}
		}
	})
}

// Two writers each adding one RRset when the network holds its limit less one: the per-network lock lets one count
// at a time, so one lands and the other is refused, whichever runs first.
func TestDnsRecordsEntriesAtTheLimitUnderTwoWriters(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		world.limits.set(DnsEntriesLimitKey, 1)

		firstLocked := make(chan struct{})
		releaseFirst := make(chan struct{})
		secondBefore := make(chan struct{})
		var stateLock sync.Mutex
		lockedCount := 0
		beforeCount := 0
		Testing_DnsRecordsBarrier = func(name string, networkId server.Id) {
			if networkId != world.networkId {
				return
			}
			stateLock.Lock()
			switch name {
			case DnsRecordsBarrierLocked:
				lockedCount += 1
			case DnsRecordsBarrierBefore:
				beforeCount += 1
			}
			first := name == DnsRecordsBarrierLocked && lockedCount == 1
			second := name == DnsRecordsBarrierBefore && beforeCount == 2
			stateLock.Unlock()
			if first {
				close(firstLocked)
				<-releaseFirst
			}
			if second {
				close(secondBefore)
			}
		}
		defer func() { Testing_DnsRecordsBarrier = nil }()

		errs := make(chan error, 2)
		go func() {
			_, err := world.write(ctx, testDnsUpsert("alpha."+world.apex, "TXT", `"a"`))
			errs <- err
		}()
		<-firstLocked
		go func() {
			_, err := world.write(ctx, testDnsUpsert("bravo."+world.apex, "TXT", `"b"`))
			errs <- err
		}()
		<-secondBefore
		close(releaseFirst)
		landed := 0
		refused := 0
		for range 2 {
			err := <-errs
			if err == nil {
				landed += 1
				continue
			}
			if apiError := testDnsApiError(t, err); apiError.Refusal != nil && apiError.Refusal.LimitKey == DnsEntriesLimitKey {
				refused += 1
			}
		}
		if landed != 1 || refused != 1 || DnsEntryCount(ctx, world.networkId) != 1 {
			t.Fatalf("%d landed, %d refused, %d entries", landed, refused, DnsEntryCount(ctx, world.networkId))
		}
	})
}

// A world for writes under a decision: approval_use_model_test.go's devices and state, its network in the DB with a
// label, the spend state installed as this process's gate states.
type testDnsDecisionWorld struct {
	*testDnsRecordsWorld
	approval *testApprovalWorld
	// the next writes say that their use may have been written before
	again bool
}

func newTestDnsDecisionWorld(t testing.TB, ctx context.Context) *testDnsDecisionWorld {
	t.Helper()
	approval := newTestApprovalWorld()
	root := testDnsRoot(t, ctx)
	Testing_CreateNetwork(ctx, approval.networkId, "dnsd-"+approval.networkId.String()[24:], server.NewId())
	label, err := EnsureNetworkLabel(ctx, approval.networkId, root)
	if err != nil {
		t.Fatal(err)
	}
	// the zone's system set first, so a test's write is its own one serial
	if _, err := EnsureNetworkZone(ctx, approval.networkId, root); err != nil {
		t.Fatal(err)
	}
	records := &testDnsRecordsWorld{
		root:      root,
		networkId: approval.networkId,
		apex:      label + "." + root,
		abuse:     sidecartest.NewFakeAbuseGate(),
		limits:    &testDnsLimits{limits: map[string]int64{}},
	}
	records.abuse.Set(connect.Id(approval.networkId), sidecar.AbuseStandingStandard, true)
	t.Cleanup(SetDnsRecordsAbuseGate(records.abuse))
	t.Cleanup(Testing_SetDnsLimits(records.limits))
	SetApprovalGateStates(func(ctx context.Context, networkId server.Id) (sidecar.SpendState, error) {
		return approval.state, nil
	})
	t.Cleanup(func() { SetApprovalGateStates(nil) })
	// a server gate judges a decision by the log it holds
	testDnsLogAtApi(ctx, approval.networkId)
	return &testDnsDecisionWorld{testDnsRecordsWorld: records, approval: approval}
}

// A dns_set of value at owner, A with ttl 300, or the template of owner and A with scope set.
func (self *testDnsDecisionWorld) action(t testing.TB, owner string, value string, template bool) *sidecar.StoredCanonicalAction {
	t.Helper()
	action := &protocol.CanonicalAction{Kind: uint32(sidecar.SidecarActionDnsSet), DnsName: owner, DnsType: "A", DnsValue: value, DnsTtl: 300}
	if template {
		action = &protocol.CanonicalAction{Kind: uint32(sidecar.SidecarActionDnsSet), Scope: true, DnsName: owner, DnsType: "A"}
	}
	stored, err := sidecar.NewCanonicalAction(action)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// The write of use under decision, with use's effect key, as the laptop sends it: its RRset value, which a test may
// make differ from the action's.
func (self *testDnsDecisionWorld) decisionWrite(ctx context.Context, approvalId sidecar.Id, decision []byte, use *sidecar.StoredCanonicalAction, template *sidecar.StoredCanonicalAction, value string, expect *uint64, now time.Time) ([]byte, error) {
	effectKey := sidecar.ApprovalEffectKey(approvalId, use.ActionId(approvalId))
	laptop := server.Id(self.approval.laptop.sidecarId)
	request := &sidecar.DnsRecordsRequest{
		ExpectVersion: expect,
		Upserts:       []sidecar.DnsRecordUpsert{{Name: use.Action.GetDnsName(), Type: "A", Ttl: 300, Values: []string{value}}},
		Approval:      &sidecar.DnsRecordsApproval{Decisions: [][]byte{decision}, Action: use.Bytes, Again: self.again},
	}
	if template != nil {
		request.Approval.Template = template.Bytes
	}
	return WriteDnsRecords(ctx, &DnsRecordsWrite{
		Root:      self.root,
		Caller:    &DnsRecordsCaller{NetworkId: self.networkId, SidecarId: &laptop, ActorKind: AdminEventActorSidecar, ActorId: &laptop},
		Request:   request,
		EffectKey: effectKey[:],
		Now:       now,
	})
}

// A decision's write commits and stores its answer; after the zone has moved on, a retry past not_after with the
// stale version it first named answers those same bytes and writes nothing.
func TestDnsRecordsDecisionRetryAnswersTheStoredBytes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsDecisionWorld(t, ctx)
		now := server.NowUtc()
		owner := "shop." + world.apex
		use := world.action(t, owner, "11.22.33.30", false)
		approvalId := sidecar.NewId()
		decision := world.approval.decision(t, use, approvalId, 1, now.Add(time.Hour), world.approval.phone)
		read, err := GetDnsZoneVersion(ctx, world.root, world.networkId)
		if err != nil {
			t.Fatal(err)
		}
		first, err := world.decisionWrite(ctx, approvalId, decision, use, nil, "11.22.33.30", &read, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.write(ctx, testDnsUpsert("other."+world.apex, "TXT", `"moves the zone"`)); err != nil {
			t.Fatal(err)
		}
		serial := world.serial(t, ctx)
		var stored []byte
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, "SELECT result FROM approval_use WHERE approval_id = $1", server.Id(approvalId)).Scan(&stored))
		})
		var legacyReader sidecar.DnsRecordsAnswer
		if !bytes.Equal(stored, first) || json.Unmarshal(stored, &legacyReader) != nil || legacyReader.Version == 0 {
			t.Fatalf("older gate's stored response %q differs from the client's %q", stored, first)
		}
		SetApprovalGateStates(nil)
		world.again = true
		retry, err := world.decisionWrite(ctx, approvalId, decision, use, nil, "11.22.33.30", &read, now.Add(2*time.Hour))
		if err != nil || string(retry) != string(first) {
			t.Fatalf("the retry: %q %v, want %q", retry, err, first)
		}
		if world.serial(t, ctx) != serial {
			t.Fatalf("the retry wrote")
		}
		if _, err = world.decisionWrite(ctx, approvalId, decision, use, nil, "11.22.33.30", nil, now); testDnsApiError(t, err).Status != http.StatusForbidden {
			t.Fatalf("a different zone precondition read the result: %v", err)
		}
	})
}

// On a network that keeps its own log the write of a use its device spent passes, as the device's plain write does, with
// no state of the network here, and takes no use. What is no policy still refuses it. The same use said to be written
// before writes nothing, over a later record or with none, since no row tells whether it was. While api holds the
// network's log and has not read it, the write waits.
func TestDnsRecordsDecisionWhereTheLogIsAtHome(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		world := newTestDnsDecisionWorld(t, ctx)
		SetApprovalGateStates(func(ctx context.Context, networkId server.Id) (sidecar.SpendState, error) {
			return nil, errors.New("the network's verified state is not loaded")
		})
		now := server.NowUtc()
		use := world.action(t, "shop."+world.apex, "11.22.33.30", false)
		approvalId := sidecar.NewId()
		decision := world.approval.decision(t, use, approvalId, 1, now.Add(time.Hour), world.approval.phone)
		write := func() ([]byte, error) {
			return world.decisionWrite(ctx, approvalId, decision, use, nil, "11.22.33.30", nil, now)
		}
		serial := world.serial(t, ctx)
		if _, err := write(); testDnsApiError(t, err).Status != http.StatusServiceUnavailable {
			t.Fatalf("a hosted log not read yet: %v", err)
		}
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true}))
		testingLogMoved(t, ctx, world.networkId)
		world.abuse.Set(connect.Id(world.networkId), sidecar.AbuseStandingSuspended, true)
		if _, err := write(); testDnsApiError(t, err).Status != http.StatusForbidden {
			t.Fatalf("a suspended network: %v", err)
		}
		if after := world.serial(t, ctx); after != serial {
			t.Fatalf("a refused write took serial %d", after)
		}
		world.abuse.Set(connect.Id(world.networkId), sidecar.AbuseStandingStandard, true)
		notAgain := func(when string) {
			t.Helper()
			serial := world.serial(t, ctx)
			world.again = true
			defer func() { world.again = false }()
			// the approval's time runs out in between
			for _, at := range []time.Time{now, now.Add(2 * time.Hour)} {
				_, err := world.decisionWrite(ctx, approvalId, decision, use, nil, "11.22.33.30", nil, at)
				if apiError := testDnsApiError(t, err); apiError.Status != http.StatusConflict || apiError.Code != sidecar.DnsApiCodeUseNotKept {
					t.Fatalf("a use written before, %s: %v", when, err)
				}
			}
			if after := world.serial(t, ctx); after != serial {
				t.Fatalf("a use written before, %s, took serial %d", when, after)
			}
		}
		notAgain("with no record")
		if _, err := write(); err != nil {
			t.Fatal(err)
		}
		if _, err := world.write(ctx, testDnsUpsert("shop."+world.apex, "A", "11.22.33.31")); err != nil {
			t.Fatal(err)
		}
		notAgain("over a later record")
		if rows := testApprovalRows(t, ctx, approvalId); len(rows) != 0 {
			t.Fatalf("rows %v", rows)
		}
	})
}

// Two requests for one effect key at once, held together between the spend check and the claim: one write, and both
// answer its bytes.
func TestDnsRecordsDecisionRacersWriteOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsDecisionWorld(t, ctx)
		now := server.NowUtc()
		use := world.action(t, "shop."+world.apex, "11.22.33.30", false)
		approvalId := sidecar.NewId()
		decision := world.approval.decision(t, use, approvalId, 1, now.Add(time.Hour), world.approval.phone)
		serial := world.serial(t, ctx)

		arrived := make(chan struct{}, 2)
		release := make(chan struct{})
		hookCtx := context.WithValue(ctx, approvalUseClaimHookKey{}, func() {
			arrived <- struct{}{}
			<-release
		})
		bodies := make(chan []byte, 2)
		errs := make(chan error, 2)
		for range 2 {
			go func() {
				body, err := world.decisionWrite(hookCtx, approvalId, decision, use, nil, "11.22.33.30", nil, now)
				bodies <- body
				errs <- err
			}()
		}
		<-arrived
		<-arrived
		close(release)
		answers := []string{}
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
			answers = append(answers, string(<-bodies))
		}
		if answers[0] != answers[1] {
			t.Fatalf("answers %v", answers)
		}
		if world.serial(t, ctx) != serial+1 {
			t.Fatalf("serial %d, want %d", world.serial(t, ctx), serial+1)
		}
	})
}

// A write whose RRset is not the decision's action is refused at the spend check and writes nothing (AD1, AU1).
func TestDnsRecordsDecisionMismatchRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsDecisionWorld(t, ctx)
		now := server.NowUtc()
		use := world.action(t, "shop."+world.apex, "11.22.33.30", false)
		approvalId := sidecar.NewId()
		decision := world.approval.decision(t, use, approvalId, 1, now.Add(time.Hour), world.approval.phone)
		serial := world.serial(t, ctx)
		_, err := world.decisionWrite(ctx, approvalId, decision, use, nil, "11.22.33.31", nil, now)
		if apiError := testDnsApiError(t, err); apiError.Status != http.StatusForbidden || apiError.Code != sidecar.DnsApiCodeRefused {
			t.Fatalf("%+v", apiError)
		}
		if world.serial(t, ctx) != serial {
			t.Fatalf("a mismatch wrote")
		}
		if rows := testApprovalRows(t, ctx, approvalId); len(rows) != 0 {
			t.Fatalf("rows %v", rows)
		}
	})
}

// A decision of two uses under a template spends each once: a third action it covers is 409 spent and writes
// nothing.
func TestDnsRecordsDecisionSpentOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsDecisionWorld(t, ctx)
		now := server.NowUtc()
		owner := "shop." + world.apex
		template := world.action(t, owner, "", true)
		approvalId := sidecar.NewId()
		decision := world.approval.decision(t, template, approvalId, 2, now.Add(time.Hour), world.approval.phone)
		for _, value := range []string{"11.22.33.30", "11.22.33.31"} {
			use := world.action(t, owner, value, false)
			if _, err := world.decisionWrite(ctx, approvalId, decision, use, template, value, nil, now); err != nil {
				t.Fatal(err)
			}
		}
		serial := world.serial(t, ctx)
		thirdUse := world.action(t, owner, "11.22.33.32", false)
		_, err := world.decisionWrite(ctx, approvalId, decision, thirdUse, template, "11.22.33.32", nil, now)
		if apiError := testDnsApiError(t, err); apiError.Status != http.StatusConflict || apiError.Code != sidecar.DnsApiCodeSpent {
			t.Fatalf("%+v", apiError)
		}
		if world.serial(t, ctx) != serial {
			t.Fatalf("a spent decision wrote")
		}
	})
}

// The DKIM CNAMEs GET /network/dns names for domain now, failing the test when the domain is not listed.
func testNetworkDnsDkimCnames(t testing.TB, ctx context.Context, root string, networkId server.Id, domain string) []sidecar.DnsDkimCname {
	t.Helper()
	view, err := GetNetworkDns(ctx, root, networkId)
	if err != nil {
		t.Fatal(err)
	}
	for _, customDomain := range view.CustomDomains {
		if customDomain.Domain == domain {
			return customDomain.DkimCnames
		}
	}
	t.Fatalf("%s is not among the custom domains %+v", domain, view.CustomDomains)
	return nil
}

// GET /network/dns names the CNAME a custom domain owes for a published selector of a sending sidecar, <sel>._domainkey
// .<domain> to <sel>._domainkey.<label>.<root>, while the resolver does not find the selector's key under the domain,
// and stops once the customer's CNAME, or a delegated _domainkey, answers it (QD-1130). A failed lookup or a record of
// another key reads owed; the network's own selector is never named nor looked up; a retired selector is owed nothing.
func TestNetworkDnsNamesOwedDkimCnamesUntilPublished(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newSmtpApiWorld(t, ctx)
		testSmtpVerifyDomain(ctx, world.networkId, testSmtpCustomDomain)
		// the token domain-verify mints at the first verification (§7.6), which GET /network/dns lists the domain by
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_domain SET acme_token = $3 WHERE network_id = $1 AND domain = $2`,
				world.networkId, testSmtpCustomDomain, strings.Repeat("a", 26),
			))
		})
		testSmtpCustomDomainTier(t, NetworkTierTeam)
		resolver := newTestDomainResolver()
		SetNetworkDomainResolver(resolver)
		t.Cleanup(func() { SetNetworkDomainResolver(nil) })

		if cnames := testNetworkDnsDkimCnames(t, ctx, world.root, world.networkId, testSmtpCustomDomain); len(cnames) != 0 {
			t.Fatalf("owed before any selector: %+v", cnames)
		}
		signer := newTestSmtpCustomDomainSigner(t, testSmtpCustomDomain)
		if _, err := testSmtpPublishSigner(t, ctx, world.caller, signer); err != nil {
			t.Fatal(err)
		}
		// the network's own selector, which its own zone answers
		if _, err := world.call(ctx, []string{smtpTestSelector()}, world.domain, nil); err != nil {
			t.Fatal(err)
		}
		name := signer.selector + ".ur._domainkey." + testSmtpCustomDomain
		owed := []sidecar.DnsDkimCname{{Name: name, Target: signer.selector + "._domainkey." + world.domain}}
		if cnames := testNetworkDnsDkimCnames(t, ctx, world.root, world.networkId, testSmtpCustomDomain); !slices.Equal(cnames, owed) {
			t.Fatalf("owed %+v, want %+v", cnames, owed)
		}
		resolver.stateLock.Lock()
		lookups := slices.Clone(resolver.lookups)
		resolver.stateLock.Unlock()
		if !slices.Equal(lookups, []string{name}) {
			t.Fatalf("looked up %v", lookups)
		}

		// a lookup that fails, and a record of another key, read owed
		resolver.fail(errors.New("synthetic resolver failure"))
		if cnames := testNetworkDnsDkimCnames(t, ctx, world.root, world.networkId, testSmtpCustomDomain); !slices.Equal(cnames, owed) {
			t.Fatalf("a failed lookup: %+v", cnames)
		}
		resolver.fail(nil)
		resolver.set(name, smtpDkimRecordValue(newTestSmtpCustomDomainSigner(t, testSmtpCustomDomain).publicKey(t)))
		if cnames := testNetworkDnsDkimCnames(t, ctx, world.root, world.networkId, testSmtpCustomDomain); !slices.Equal(cnames, owed) {
			t.Fatalf("another key: %+v", cnames)
		}

		// the customer's CNAME, which the resolver follows to the record the publish wrote
		resolver.set(name, smtpDkimRecordValue(signer.publicKey(t)))
		if cnames := testNetworkDnsDkimCnames(t, ctx, world.root, world.networkId, testSmtpCustomDomain); len(cnames) != 0 {
			t.Fatalf("owed once published: %+v", cnames)
		}

		// a rotation's new selector is owed in its turn, and the selector it retired is owed nothing
		resolver.set(name)
		next := newTestSmtpCustomDomainSigner(t, testSmtpCustomDomain)
		if _, err := testSmtpPublishSigner(t, ctx, world.caller, next); err != nil {
			t.Fatal(err)
		}
		_, err := PublishSmtpDkimKeys(ctx, world.caller, &sidecar.SmtpDkimKeysArgs{
			Retire: []*sidecar.SmtpDkimKeyRetire{{Selector: signer.selector, Domain: testSmtpCustomDomain}},
		}, smtpTestAllowed, server.NowUtc(), DefaultSmtpApiSettings())
		if err != nil {
			t.Fatal(err)
		}
		owed = []sidecar.DnsDkimCname{{Name: next.selector + ".ur._domainkey." + testSmtpCustomDomain, Target: next.selector + "._domainkey." + world.domain}}
		if cnames := testNetworkDnsDkimCnames(t, ctx, world.root, world.networkId, testSmtpCustomDomain); !slices.Equal(cnames, owed) {
			t.Fatalf("after the rotation %+v, want %+v", cnames, owed)
		}
	})
}

// With every lookup past the read's bound, or no time for one, each selector reads owed, never hidden.
func TestNetworkDnsOwedDkimCnamesUnlookedReadOwed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newSmtpApiWorld(t, ctx)
		testSmtpVerifyDomain(ctx, world.networkId, testSmtpCustomDomain)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_domain SET acme_token = $3 WHERE network_id = $1 AND domain = $2`,
				world.networkId, testSmtpCustomDomain, strings.Repeat("b", 26),
			))
		})
		testSmtpCustomDomainTier(t, NetworkTierTeam)
		resolver := newTestDomainResolver()
		SetNetworkDomainResolver(resolver)
		t.Cleanup(func() { SetNetworkDomainResolver(nil) })
		signer := newTestSmtpCustomDomainSigner(t, testSmtpCustomDomain)
		if _, err := testSmtpPublishSigner(t, ctx, world.caller, signer); err != nil {
			t.Fatal(err)
		}
		resolver.set(signer.selector+".ur._domainkey."+testSmtpCustomDomain, smtpDkimRecordValue(signer.publicKey(t)))
		for _, adjust := range []func(settings *DnsRecordsSettings){
			func(settings *DnsRecordsSettings) { settings.DkimCnameLookupMaxCount = 0 },
			func(settings *DnsRecordsSettings) { settings.DkimCnameLookupTimeout = 0 },
		} {
			settings := DefaultDnsRecordsSettings()
			adjust(settings)
			restore := Testing_SetDnsRecordsSettings(settings)
			if cnames := testNetworkDnsDkimCnames(t, ctx, world.root, world.networkId, testSmtpCustomDomain); len(cnames) != 1 {
				t.Errorf("%+v: %+v", settings, cnames)
			}
			restore()
		}
		if resolver.lookupCount() != 0 {
			t.Errorf("%d lookups past the bound", resolver.lookupCount())
		}
		if cnames := testNetworkDnsDkimCnames(t, ctx, world.root, world.networkId, testSmtpCustomDomain); len(cnames) != 0 {
			t.Errorf("answered, yet owed %+v", cnames)
		}
	})
}
