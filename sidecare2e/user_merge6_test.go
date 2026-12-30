//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-6 (QD-1621): two Teams each serve a site on their own domain, with an account at the certificate authority and
// every compute row a network can have. The Owner of one deletes it while a preservation order covers one of its repos.
// What the deletion removes is in the hold first, the custom-host map moves on without the Team's site, and the closed
// compute account waits for the ledger's own prune. A deletion that fails at its commit leaves none of that behind.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The rows a Team's deletion takes with it, which a hold copies first.
var merge6GoneTables = []string{
	"network_dns_custom_host", "network_tls_account",
	"compute_terms", "compute_auto_renew", "compute_abuse_hold", "compute_direct_mismatch",
}

// What a visitor sends a site, which the edge carries sealed, and what Ana keeps in the repo the order covers, whose
// hold keeps its sealed bytes. Neither is any service's to read.
const (
	merge6VisitorWords = "a visitor's order of two synthetic brass lamps"
	merge6NotePath     = "suppliers/ana-lamp-makers.md"
	merge6Note         = "Ana's lamp makers and what each one charges her Team."
)

// The rows of the closed account, which wait for the ledger's prune.
var merge6KeptTables = []string{"compute_account", "compute_charge_total", "compute_charge_pruned"}

// Each Team's own registrar. A Team's challenge is asked at its own domain alone.
type merge6Registrars map[string]*userTeamDomainProof

// See model.NetworkDomainResolver.
func (self merge6Registrars) LookupTxt(ctx context.Context, name string) ([]string, error) {
	registrar := self[dns.CanonicalName(name)]
	if registrar == nil {
		return nil, fmt.Errorf("no Team of this case asks for %s", name)
	}
	return registrar.LookupTxt(ctx, name)
}

// A Team with its site.
type merge6Team struct {
	*WorldTeam
	domain string
	host   string
	site   *userTeamDomainSite
}

// Two Teams on one compute ledger and one certificate world.
type merge6World struct {
	*computeLedgerWorld
	closing    *caseClose
	stack      *dnsCertsStack
	registrars merge6Registrars
	// the store of the holds' own objects, on the first cluster
	holds *model.AbuseHoldStore
	ana   *merge6Team
	bea   *merge6Team
}

// Runs body once both Teams stand.
func runMerge6(t *testing.T, name string, checkpointCount int, body func(ctx context.Context, t testing.TB, world *merge6World, qualification *userReviewQualification)) {
	runMerge6For(t, qualifyUserReview(t, name, checkpointCount), body)
}

// The same world for the case qualification names, which its close is then for.
func runMerge6For(t *testing.T, qualification *userReviewQualification, body func(ctx context.Context, t testing.TB, world *merge6World, qualification *userReviewQualification)) {
	caseName, _, _ := strings.Cut(qualification.name, " ")
	closing := newCaseClose(t, caseName, defaultPebbleCaseCloseSettings(caseName))
	closing.leaveOut("the case counts each copied, removed and kept row by its table", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case moves the ledger's clock and reads the closed account's own totals", sidecartest.CaseCheckMoney)
	closing.leaveOut("a deleted Team's signed log goes with it", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case reads each site as a visitor in the step that changes it", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultDnsCertsSettings()
		settings.NetworkCount = 2
		settings.PebbleNonceRejectPercent = 0
		settings.TlsRequest = merge6VisitorWords
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge}
		closing.join(worldSettings)
		configureComputeLedgerWorld(worldSettings, "")
		stack := newDnsCertsStackForWorld(t, settings, worldSettings)
		// the dns API checks the keys of the edge, of the certs worker and of the monitor, each in a request's head
		if err := stack.World.T3().Net().Capture().ExpectCredential("dns_internal_credential", sidecartest.PrivacyClassHandler, WorldBlockDns+" request head"); err != nil {
			t.Fatal(err)
		}
		world := &merge6World{
			computeLedgerWorld: attachComputeLedgerWorld(t, stack.World), closing: closing, stack: stack, registrars: merge6Registrars{},
		}
		defer world.Close()
		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := world.StepContext(t.Context(), settings.PhaseTimeout)
		defer cancel()

		model.SetNetworkDomainResolver(world.registrars)
		defer model.SetNetworkDomainResolver(nil)
		defer handler.InstallComputeTermsPublicationForTest(world.settings, computemodel.ComputeTermsClauseText{
			Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1, Text: "Synthetic web search clause.",
		})()
		cluster, err := world.T3().Host().Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		world.holds = model.NewAbuseHoldStore(cluster)
		defer model.InstallAbuseHoldStore(world.holds)()
		model.SetAbuseHoldSoftStateSource(model.NewAbuseHoldSoftStateSource(world.T3().Host(), nil))
		defer model.SetAbuseHoldSoftStateSource(nil)
		defer server.Testing_PushAbuseConfig("holds_enabled: true\n")()

		world.ana = world.addTeam(ctx, t, "ana")
		defer world.ana.site.close()
		world.bea = world.addTeam(ctx, t, "bea")
		defer world.bea.site.close()
		world.fillLedger(ctx, t)
		closing.Plant(closing.currentCapture(), "visitor's words", merge6VisitorWords)
		for _, team := range []*merge6Team{world.ana, world.bea} {
			team.site.visit(t, ctx, stack)
			// the visitor was answered with her own words, so the publishing device read them
			closing.Screens().Showed(team.site.publisher.Device.Name, "a visitor's request", merge6VisitorWords)
		}

		body(ctx, t, world, qualification)
		qualification.finish(t)
		closing.finish(ctx, t)
	})
}

// A Team whose Owner proves a domain, maps a host of it to her device and has the certificate for it.
func (self *merge6World) addTeam(ctx context.Context, t testing.TB, name string) *merge6Team {
	t.Helper()
	settings := self.stack.settings
	team := &merge6Team{
		WorldTeam: userTeamDomainTeam(t, ctx, self.World, name, []string{settings.DnsAclGrant, settings.TlsAclGrant(time.Now().Add(settings.TlsGrantLife))}),
		domain:    name + ".merge6.example",
	}
	team.host = "www." + team.domain
	challengeName := model.NetworkDomainChallengeName(team.domain)
	registrar := startUserTeamDomainProof(t, challengeName)
	self.registrars[dns.CanonicalName(challengeName)] = registrar
	args := &model.NetworkDomainArgs{Domain: team.domain}
	added := userTeamDomainCall[model.NetworkDomainResult](t, ctx, self.World, http.MethodPost, "/network/domain-add", team.Owner.Root, args)
	if added.Error != nil || added.Domain == nil || added.Domain.TxtValue == "" {
		t.Fatalf("%s got no ownership challenge for %s", name, team.domain)
	}
	registrar.publish(added.Domain.TxtValue)
	verified := userTeamDomainCall[model.NetworkDomainResult](t, ctx, self.World, http.MethodPost, "/network/domain-verify", team.Owner.Root, args)
	if verified.Error != nil || verified.Domain == nil || !verified.Domain.Verified {
		t.Fatalf("%s's proof of %s was not accepted", name, team.domain)
	}
	team.site = publishUserTeamDomainHost(t, ctx, self.stack, team.WorldTeam, team.domain, team.host, name+"-host")
	return team
}

// Gives both Teams a row in each compute table: credit and a booked charge, whose day the ledger then prunes, the search
// clause accepted on the Owner's device, a top-up rule, a direct call another model answered and staff's suspension.
func (self *merge6World) fillLedger(ctx context.Context, t testing.TB) {
	t.Helper()
	teams := []*merge6Team{self.ana, self.bea}
	networkIds := []sidecar.Id{}
	for _, team := range teams {
		networkId := sidecar.Id(team.NetworkId)
		networkIds = append(networkIds, networkId)
		device := team.Owner.Devices()[0]
		self.awaitApiProjection(ctx, device)
		self.paidLot(ctx, networkId, 10*computeLedgerCredit)
		self.settleInference(ctx, device, computeLedgerCredit)
	}
	if booked := self.bookNetworks(ctx, networkIds...); booked != len(teams) {
		t.Fatalf("the ledger booked %d charges, want one for each Team", booked)
	}

	// a day kept for a day in place of 400, so the prune of the charge's day is two days off
	settings := *self.settings
	settings.DayRowRetention = 24 * time.Hour
	self.clock.Advance(49 * time.Hour)
	pruned, err := computeledger.ComputeRollupDay(self.env, ctx, &settings, nil)
	if err != nil || pruned.PrunedRowCount != int64(len(teams)) || len(pruned.Mismatches) != 0 {
		t.Fatalf("the prune of the charges' day: %+v, %v", pruned, err)
	}

	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	for i, team := range teams {
		device := team.Owner.Devices()[0]
		terms, err := self.client(device).AcceptTerms(ctx, 1)
		if err != nil || !terms.SearchAccepted {
			t.Fatalf("%s's Owner could not accept the search clause: %+v, %v", team.Name, terms, err)
		}
		below, packCredits, monthLimit := int64(computeLedgerCredit), int64(5), int64(50*computeLedgerCredit)
		if err := db.Tx(ctx, func(tx operator.DbTx) error {
			return computemodel.ComputeAutoRenewPutInTx(self.env, ctx, tx, &computemodel.ComputeAutoRenew{
				NetworkId: networkIds[i], Mode: computemodel.ComputeAutoRenewModeThreshold, Enabled: true, Market: computemodel.ComputeMarketStripe,
				BelowNanoUsd: &below, PackCredits: &packCredits, MonthLimitNanoUsd: &monthLimit,
			}, self.clock.Now())
		}, operator.DbIsolationReadCommitted); err != nil {
			t.Fatalf("%s's top-up rule: %v", team.Name, err)
		}
		mismatch, err := computeledger.ComputeDirectMismatch(self.env, ctx, self.settings, &computeledger.ComputeDirectMismatchReport{
			NetworkId: networkIds[i], OpKey: sidecar.NewId(), Provider: 2, CatalogId: "synthetic-declared", ServedModelId: "synthetic-served", Time: self.clock.Now(),
		})
		if err != nil || !mismatch.Recorded {
			t.Fatalf("%s's mismatched call: %+v, %v", team.Name, mismatch, err)
		}
		held, err := computeledger.ComputeAbuseHoldSuspend(self.env, ctx, computemodel.DefaultComputeAbuseHoldSettings(), &computeledger.ComputeAbuseHoldRequest{
			NetworkId: networkIds[i], Reason: computemodel.ComputeAbuseHoldReasonMining, StaffId: sidecar.NewId(),
		})
		if err != nil || !held.Changed || !held.Projected {
			t.Fatalf("staff's suspension of %s's compute: %+v, %v", team.Name, held, err)
		}
		for table, rows := range merge6Rows(ctx, networkIds[i]) {
			if len(rows) != 1 {
				t.Fatalf("%s has %d %s rows, want one", team.Name, len(rows), table)
			}
		}
	}
}

// Files a preservation order for one repo of team, which its Owner keeps a note in, as staff do for a §2703(f) request
// that names one.
func (self *merge6World) holdOneRepo(ctx context.Context, t testing.TB, team *merge6Team) server.Id {
	t.Helper()
	repoId, err := team.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	device := team.Owner.Devices()[0]
	capture := self.closing.currentCapture()
	self.closing.Plant(capture, "held note", merge6Note)
	self.closing.Plant(capture, "held note's path", merge6NotePath)
	if err := worldKeysWrite(ctx, device, repoId, merge6NotePath, []byte(merge6Note)); err != nil {
		t.Fatalf("%s's note in the repo: %v", team.Name, err)
	}
	if err := worldKeysRead(ctx, device, repoId, merge6NotePath, []byte(merge6Note)); err != nil {
		t.Fatal(err)
	}
	self.closing.Screens().Showed(device.Name, "held note", merge6NotePath+": "+merge6Note)
	var caseId server.Id
	server.Tx(ctx, func(tx server.PgTx) {
		var err error
		caseId, _, err = model.OpenAbuseCaseInTx(ctx, tx, &model.AbuseCaseArgs{
			NetworkId:     &team.NetworkId,
			Category:      model.AbuseCategoryOther,
			Target:        model.AbuseTarget{Kind: model.AbuseTargetKindNetwork, Name: team.NetworkId.String()},
			ReporterClass: model.AbuseReporterClassLawEnforcement,
			JoinKind:      model.AbuseJoinKindNetwork,
			JoinKey:       team.NetworkId.String(),
		}, server.NowUtc(), model.DefaultAbuseSettings())
		server.Raise(err)
	})
	placed, err := controller.PlaceLegalHold(ctx, &model.LegalHoldArgs{
		NetworkId: team.NetworkId, CaseId: caseId, Kind: sidecar.HoldKindPreserve2703f, Scope: sidecar.HoldScopeRepos(repoId),
	})
	if err != nil || !placed.Inserted {
		t.Fatalf("place the hold: %+v, %v", placed, err)
	}
	hold := model.GetLegalHold(ctx, team.NetworkId, caseId)
	if hold == nil || hold.Scope.Network() || !slices.Equal(hold.Scope.RepoIds, []sidecar.Id{repoId}) {
		t.Fatalf("the hold does not cover the one repo: %+v", hold)
	}
	return caseId
}

// One request for the Owner's confirmed deletion of her Team, as her app sends it. The app sends it again by itself
// while its outcome is unknown.
func (self *merge6World) deleteTeam(ctx context.Context, t testing.TB, team *merge6Team) (int, *controller.NetworkRemoveResult) {
	t.Helper()
	return self.deleteTeamBy(ctx, t, team, team.Owner, team.networkName)
}

// Sends member's confirmed deletion of team to api.
func (self *merge6World) askDeletion(ctx context.Context, t testing.TB, team *merge6Team, member *WorldTeamMember, confirmedName string) (int, []byte, error) {
	t.Helper()
	defer self.answerNoSubscription(t, team)()
	return self.T3().Api().Call(ctx, http.MethodPost, "/network/team-delete", member.Root, &model.DeleteNetworkTeamArgs{
		NetworkId: team.NetworkId, NetworkName: confirmedName, MemberId: server.Id(member.MemberId),
	})
}

// The Owner deletes her Team in her app, which shows her no refusal. This is the next point of the case: where a chaos
// run loses api's answer the app says that it got none. She asks again, and is told that she has no such Team to delete:
// the first deletion stands, and the second moves nothing.
func (self *merge6World) deleteTeamInApp(ctx context.Context, t testing.TB, qualification *userReviewQualification, team *merge6Team) {
	t.Helper()
	apiOrigin, err := url.Parse(self.T3().Api().Settings().ApiOrigin)
	if err != nil {
		t.Fatal(err)
	}
	space := home2PairNetworkSpace(t, self.World, apiOrigin)
	defer space.Close()
	defer self.answerNoSubscription(t, team)()
	if qualification.falls() {
		over := qualification.put(t, self.World, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/team-delete", Count: 1})
		if result, err := tryDeleteUserTeam9(ctx, space, team.WorldTeam, team.Owner); err == nil {
			t.Fatalf("%s's app shows the answer that was lost: %+v", team.Name, result)
		}
		over()
		self.requireDeletedOnce(ctx, t, team, func() {
			if result, err := tryDeleteUserTeam9(ctx, space, team.WorldTeam, team.Owner); err == nil && (result == nil || result.Error == nil) {
				t.Fatalf("%s's app deleted her Team twice: %+v", team.Name, result)
			}
		})
		return
	}
	if result := deleteUserTeam9(ctx, t, space, team.WorldTeam, team.Owner); result.Error != nil {
		t.Fatalf("%s's app says of the deletion: %s", team.Name, result.Error.Message)
	}
}

// The next point of the case, member's deletion of team, which api makes. Where a chaos run loses the answer to it the
// member asks again, and is refused as one who has no such Team.
func (self *merge6World) deleteTeamOnce(ctx context.Context, t testing.TB, qualification *userReviewQualification, team *merge6Team, member *WorldTeamMember) {
	t.Helper()
	if !qualification.falls() {
		if status, result := self.deleteTeamBy(ctx, t, team, member, team.networkName); status != http.StatusOK || result.Error != nil || !model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Fatalf("%s could not delete the Team: %d %+v", member.Name, status, result)
		}
		return
	}
	over := qualification.put(t, self.World, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/team-delete", Count: 1})
	if status, _, err := self.askDeletion(ctx, t, team, member, team.networkName); err == nil {
		t.Fatalf("the lost answer to %s's deletion arrived: %d", member.Name, status)
	}
	over()
	self.requireDeletedOnce(ctx, t, team, func() {
		if status, result := self.deleteTeamBy(ctx, t, team, member, team.networkName); status == http.StatusOK {
			t.Fatalf("%s deleted the Team twice: %+v", member.Name, result)
		}
	})
}

// Requires that team is deleted, and that again, which asks for its deletion once more, moves neither the custom-host map
// nor what is left of the Team.
func (self *merge6World) requireDeletedOnce(ctx context.Context, t testing.TB, team *merge6Team, again func()) {
	t.Helper()
	if !model.IsNetworkDeleted(ctx, team.NetworkId) {
		t.Fatalf("the deletion of %s's Team, whose answer was lost, was not made", team.Name)
	}
	rowsBefore := merge6Rows(ctx, sidecar.Id(team.NetworkId))
	versionBefore, _ := self.hostMap(ctx, t)
	again()
	if version, hosts := self.hostMap(ctx, t); version != versionBefore {
		t.Errorf("the deletion asked for again moved the custom-host map from version %d to %d with %v", versionBefore, version, hosts)
	}
	if rows := merge6Rows(ctx, sidecar.Id(team.NetworkId)); !maps.EqualFunc(rows, rowsBefore, slices.Equal[[]string]) {
		t.Errorf("the deletion asked for again changed %s's rows from %v to %v", team.Name, rowsBefore, rows)
	}
}

// Has Stripe answer that team has no subscription, as no Team of these cases ever had, until the answered function runs.
func (self *merge6World) answerNoSubscription(t testing.TB, team *merge6Team) (restore func()) {
	t.Helper()
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/v1/subscriptions/search" ||
			request.URL.Query().Get("query") != fmt.Sprintf("metadata['network_id']:'%s'", team.NetworkId) {
			t.Errorf("the deletion asked Stripe for %s %s", request.Method, request.URL.Path)
			http.Error(w, "unexpected private Stripe request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"search_result","data":[],"has_more":false}`)
	}))
	popVault := server.Vault.PushSimpleResource("stripe.yml", []byte("api:\n  token: sk_test_merge6_no_subscription\n"))
	restoreOrigin, err := controller.Testing_UseLoopbackStripeOrigin(stripe.URL)
	if err != nil {
		popVault()
		stripe.Close()
		t.Fatal(err)
	}
	return func() {
		restoreOrigin()
		popVault()
		stripe.Close()
	}
}

// The deletion of team as member confirms it, by the name member confirms.
func (self *merge6World) deleteTeamBy(ctx context.Context, t testing.TB, team *merge6Team, member *WorldTeamMember, confirmedName string) (int, *controller.NetworkRemoveResult) {
	t.Helper()
	status, body, err := self.askDeletion(ctx, t, team, member, confirmedName)
	if err != nil {
		t.Fatalf("the Owner's deletion did not answer: %v", err)
	}
	if status != http.StatusOK {
		return status, nil
	}
	result := &controller.NetworkRemoveResult{}
	if err := json.Unmarshal(body, result); err != nil {
		t.Fatalf("decode the deletion's answer: %v", err)
	}
	return status, result
}

// The custom-host map's version and hosts, as the TLS edge reads them.
func (self *merge6World) hostMap(ctx context.Context, t testing.TB) (uint64, []string) {
	t.Helper()
	hosts, err := model.GetDnsCustomHostMap(ctx, self.stack.Keys.root)
	if err != nil || hosts == nil {
		t.Fatalf("read the custom-host map: %v", err)
	}
	return hosts.Version, hosts.Hosts
}

// One rollup pass by the ledger's clock.
func (self *merge6World) rollup(ctx context.Context, t testing.TB) {
	t.Helper()
	if passed, err := computeledger.ComputeRollupDay(self.env, ctx, self.settings, nil); err != nil || passed.Cursor.Phase != computeledger.ComputeRollupPhaseDone || len(passed.Mismatches) != 0 {
		t.Fatalf("the ledger's daily pass: %+v, %v", passed, err)
	}
}

// What makes the ledger's daily pass wait with a closed account, beside a hold: the days of charges it has not pruned,
// and the operations still open or settled but not yet done with.
func merge6Unfinished(ctx context.Context, networkId sidecar.Id) (dayCount int, opCount int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM compute_charge_day WHERE network_id = $1),
				(SELECT count(*) FROM compute_op WHERE network_id = $1 AND state IN ($2, $3))
		`, server.Id(networkId), int16(computemodel.ComputeOpStateOpen), int16(computemodel.ComputeOpStateSettled)).Scan(&dayCount, &opCount))
	})
	return dayCount, opCount
}

// networkId's rows in every table of the case, as JSON. The monitor stamps a host's ready_time by itself.
func merge6Rows(ctx context.Context, networkId sidecar.Id) map[string][]string {
	tableRows := map[string][]string{}
	server.Db(ctx, func(conn server.PgConn) {
		for _, table := range slices.Concat(merge6GoneTables, merge6KeptTables, []string{"network_domain"}) {
			result, err := conn.Query(ctx, `SELECT (to_jsonb(r) - 'ready_time')::text FROM `+table+` r WHERE network_id = $1 ORDER BY 1`, server.Id(networkId))
			rows := []string{}
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row string
					server.Raise(result.Scan(&row))
					rows = append(rows, row)
				}
			})
			tableRows[table] = rows
		}
	})
	return tableRows
}

// The rows a deletion copied into a hold, each by its columns' names.
func merge6Copies(ctx context.Context, t testing.TB, networkId server.Id, caseId server.Id) map[string][]map[string]string {
	t.Helper()
	copies := map[string][]map[string]string{}
	for _, part := range userLife3HoldParts(t, ctx, networkId, caseId) {
		header, rows, err := model.ReadHoldCopyPart(part, model.DefaultAbuseHoldCopySettings())
		if err != nil {
			t.Fatalf("read the hold's copies: %v", err)
		}
		if header.Kind != model.HoldCopyPartKindDeletion {
			continue
		}
		for _, row := range rows {
			values := []*string{}
			if err := json.Unmarshal(row, &values); err != nil || len(values) != len(header.Columns) {
				t.Fatalf("a copied %s row has %d values of %d columns: %v", header.Table, len(values), len(header.Columns), err)
			}
			columnValues := map[string]string{}
			for i, value := range values {
				if value != nil {
					columnValues[header.Columns[i]] = *value
				}
			}
			copies[header.Table] = append(copies[header.Table], columnValues)
		}
	}
	return copies
}

// Checks that the hold has what the deletion took from team, and nothing the deletion keeps.
func (self *merge6World) checkCopies(ctx context.Context, t testing.TB, team *merge6Team, caseId server.Id) {
	t.Helper()
	copies := merge6Copies(ctx, t, team.NetworkId, caseId)
	wantValues := map[string]map[string]string{
		"network_dns_custom_host": {"host": team.host, "owner": team.site.ownerName},
		"network_tls_account":     {"domain": team.domain},
		"compute_terms":           {"clause": computemodel.ComputeTermsClauseWebSearch, "terms_version": "1"},
		"compute_auto_renew":      {"enabled": "false", "pack_credits": "5"},
		"compute_abuse_hold":      {"reason": fmt.Sprint(int(computemodel.ComputeAbuseHoldReasonMining))},
		"compute_direct_mismatch": {"catalog_id": "synthetic-declared", "served_model": "synthetic-served"},
	}
	for _, table := range merge6GoneTables {
		rows := copies[table]
		if len(rows) != 1 {
			t.Errorf("the hold has %d copied %s rows, want the one the deletion removed", len(rows), table)
			continue
		}
		if rows[0]["network_id"] != team.NetworkId.String() {
			t.Errorf("the copied %s row is another network's", table)
		}
		for column, want := range wantValues[table] {
			if got := rows[0][column]; strings.TrimSuffix(got, ".") != strings.TrimSuffix(want, ".") {
				t.Errorf("the copied %s row says %s is %q, want %q", table, column, got, want)
			}
		}
	}
	for _, table := range merge6KeptTables {
		if len(copies[table]) != 0 {
			t.Errorf("the hold copied %s, which the deletion keeps", table)
		}
	}
	for _, table := range slices.Sorted(maps.Keys(copies)) {
		for _, row := range copies[table] {
			if networkId, named := row["network_id"]; named && networkId != team.NetworkId.String() {
				t.Errorf("the hold copied a %s row of another network", table)
			}
		}
	}
}

// Ana's Team goes under a hold for one of its repos: the copies, the removals, the map and the visitor's refusal, with
// Bea's Team as it was. The three rows of Ana's closed account outlast the ledger's passes while the hold does.
func TestE2eUserMerge6(t *testing.T) {
	runMerge6(t, "MERGE-6", 1, func(ctx context.Context, t testing.TB, world *merge6World, qualification *userReviewQualification) {
		ana, bea := world.ana, world.bea
		anaId, beaId := sidecar.Id(ana.NetworkId), sidecar.Id(bea.NetworkId)
		caseId := world.holdOneRepo(ctx, t, ana)
		anaBefore, beaBefore := merge6Rows(ctx, anaId), merge6Rows(ctx, beaId)
		versionBefore, hostsBefore := world.hostMap(ctx, t)
		if !slices.Contains(hostsBefore, ana.host) || !slices.Contains(hostsBefore, bea.host) {
			t.Fatalf("the custom-host map before the deletion holds %v", hostsBefore)
		}

		world.deleteTeamInApp(ctx, t, qualification, ana)
		if !model.IsNetworkDeleted(ctx, ana.NetworkId) {
			t.Fatal("Ana's app says her Team is deleted, and it is not")
		}

		world.checkCopies(ctx, t, ana, caseId)
		anaAfter := merge6Rows(ctx, anaId)
		for _, table := range append(slices.Clone(merge6GoneTables), "network_domain") {
			if len(anaAfter[table]) != 0 {
				t.Errorf("%d %s rows outlive Ana's Team", len(anaAfter[table]), table)
			}
		}
		for _, table := range merge6KeptTables {
			if len(anaAfter[table]) != 1 {
				t.Errorf("Ana's closed account has %d %s rows, want one until the ledger's prune", len(anaAfter[table]), table)
			}
		}
		for _, table := range merge6KeptTables[1:] {
			if !slices.Equal(anaAfter[table], anaBefore[table]) {
				t.Errorf("the deletion changed Ana's %s row", table)
			}
		}
		if state := world.accountState(ctx, t, anaId); state != computemodel.ComputeAccountStateClosed {
			t.Errorf("Ana's compute account is %s, want closed", state)
		}
		versionAfter, hostsAfter := world.hostMap(ctx, t)
		if versionAfter <= versionBefore || slices.Contains(hostsAfter, ana.host) || !slices.Contains(hostsAfter, bea.host) {
			t.Errorf("the custom-host map went from version %d to %d with %v", versionBefore, versionAfter, hostsAfter)
		}
		awaitQuotaDowngradeTlsRefusal(t, ctx, world.World, ana.host, dnsCertsSpkiSha256(ana.site.leaf), []byte(world.stack.settings.TlsRequest), world.stack.settings.Tls)
		t.Log("Ana's Team is gone: the hold has the copies, her site answers no visitor and her closed account stands.")

		// the hold alone keeps her account
		if dayCount, opCount := merge6Unfinished(ctx, anaId); dayCount != 0 || opCount != 0 {
			t.Fatalf("Ana's closed account has %d days of charges and %d operations left, which would keep it by themselves", dayCount, opCount)
		}
		world.rollup(ctx, t)
		if held := merge6Rows(ctx, anaId); !slices.Equal(held["compute_account"], anaAfter["compute_account"]) ||
			!slices.Equal(held["compute_charge_total"], anaAfter["compute_charge_total"]) ||
			!slices.Equal(held["compute_charge_pruned"], anaAfter["compute_charge_pruned"]) {
			t.Error("the ledger's pass took a held Team's closed account")
		}
		if beaAfter := merge6Rows(ctx, beaId); !maps.EqualFunc(beaAfter, beaBefore, slices.Equal[[]string]) {
			t.Errorf("Ana's deletion changed Bea's rows from %v to %v", beaBefore, beaAfter)
		}
		bea.site.visit(t, ctx, world.stack)

		world.clock.AdvanceTo(model.GetLegalHold(ctx, ana.NetworkId, caseId).ExpireTime)
		world.rollup(ctx, t)
		for _, table := range merge6KeptTables {
			if rows := merge6Rows(ctx, anaId)[table]; len(rows) != 0 {
				t.Errorf("%d %s rows outlive the hold and the ledger's prune", len(rows), table)
			}
			if rows := merge6Rows(ctx, beaId)[table]; !slices.Equal(rows, beaBefore[table]) {
				t.Errorf("the ledger's prune changed Bea's %s row", table)
			}
		}
		t.Log("Bea's Team is as it was, and Ana's closed account went with the first pass after the hold's end.")
	})
}

// The deletion's transaction fails at its commit, with everything already done in it and the compute account closed
// before it. Nothing of the deletion is visible, and Ana's second try finishes it.
func TestE2eUserMerge6Interrupted(t *testing.T) {
	runMerge6(t, "MERGE-6 interrupted", 1, func(ctx context.Context, t testing.TB, world *merge6World, qualification *userReviewQualification) {
		ana, bea := world.ana, world.bea
		anaId, beaId := sidecar.Id(ana.NetworkId), sidecar.Id(bea.NetworkId)
		caseId := world.holdOneRepo(ctx, t, ana)
		anaBefore, beaBefore := merge6Rows(ctx, anaId), merge6Rows(ctx, beaId)
		versionBefore, hostsBefore := world.hostMap(ctx, t)

		// deferred to the commit, on a row the deletion takes among its last. No rollback takes back what a sequence
		// counted, so it says how many commits were refused.
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `CREATE SEQUENCE merge6_refused_commits`))
			server.RaisePgResult(tx.Exec(ctx, `
				CREATE FUNCTION merge6_refuse_commit() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					PERFORM nextval('merge6_refused_commits');
					RAISE EXCEPTION 'the case refuses this commit' USING ERRCODE = 'P0001';
				END $$
			`))
			server.RaisePgResult(tx.Exec(ctx, `
				CREATE CONSTRAINT TRIGGER merge6_refuse_commit AFTER DELETE ON compute_direct_mismatch
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION merge6_refuse_commit()
			`))
		})
		// the one end that this deletion made: no Stripe or Google Play plan renews for her Team. Her second try closes
		// nothing again and finishes, so it adds no such line, nor does Bea's Team
		if err := world.closing.Surprises().Expect("Ana's first deletion had closed her compute balance as its commit failed, which api logs for support", sidecartest.CaseSurpriseError,
			`\[network\]remove `+ana.NetworkId.String()+`: account deletion stopped after ending a renewal \(1 ended\)$`, 1, 1); err != nil {
			t.Fatal(err)
		}
		if status, result := world.deleteTeam(ctx, t, ana); status == http.StatusOK || model.IsNetworkDeleted(ctx, ana.NetworkId) {
			t.Fatalf("a deletion whose commit failed answered %d %+v", status, result)
		}
		refusedCount := int64(0)
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM merge6_refused_commits`).Scan(&refusedCount))
		})
		if refusedCount != 1 {
			t.Fatalf("the case refused %d commits of the deletion, want one", refusedCount)
		}
		if state := world.accountState(ctx, t, anaId); state != computemodel.ComputeAccountStateClosed {
			t.Fatalf("the compute account was %s when the commit failed, want closed", state)
		}
		if copies := merge6Copies(ctx, t, ana.NetworkId, caseId); len(copies) != 0 {
			t.Errorf("the hold kept copies of a deletion that did not happen: %v", slices.Sorted(maps.Keys(copies)))
		}
		anaAfter := merge6Rows(ctx, anaId)
		for _, table := range slices.Sorted(maps.Keys(anaBefore)) {
			switch table {
			case "compute_account", "compute_auto_renew":
				// the closure, which committed first, closed the one and turned the other off
				if len(anaAfter[table]) != len(anaBefore[table]) {
					t.Errorf("Ana has %d %s rows after the failed commit, want %d", len(anaAfter[table]), table, len(anaBefore[table]))
				}
			default:
				if !slices.Equal(anaAfter[table], anaBefore[table]) {
					t.Errorf("the failed commit changed Ana's %s rows from %v to %v", table, anaBefore[table], anaAfter[table])
				}
			}
		}
		if version, hosts := world.hostMap(ctx, t); version != versionBefore || !slices.Equal(hosts, hostsBefore) {
			t.Errorf("the custom-host map moved from version %d %v to %d %v", versionBefore, hostsBefore, version, hosts)
		}
		ana.site.visit(t, ctx, world.stack)
		t.Log("The deletion failed at its commit: Ana's Team, rows, map and site are as they were.")

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DROP TRIGGER merge6_refuse_commit ON compute_direct_mismatch`))
			server.RaisePgResult(tx.Exec(ctx, `DROP FUNCTION merge6_refuse_commit()`))
			server.RaisePgResult(tx.Exec(ctx, `DROP SEQUENCE merge6_refused_commits`))
		})
		world.deleteTeamOnce(ctx, t, qualification, ana, ana.Owner)
		world.checkCopies(ctx, t, ana, caseId)
		if beaAfter := merge6Rows(ctx, beaId); !maps.EqualFunc(beaAfter, beaBefore, slices.Equal[[]string]) {
			t.Errorf("Ana's deletions changed Bea's rows from %v to %v", beaBefore, beaAfter)
		}
		bea.site.visit(t, ctx, world.stack)
	})
}

// networkId's account state in the ledger.
func (self *merge6World) accountState(ctx context.Context, t testing.TB, networkId sidecar.Id) computemodel.ComputeAccountState {
	t.Helper()
	account, err := computemodel.ComputeAccountGet(self.env, ctx, networkId)
	if err != nil || account == nil {
		t.Fatalf("read the compute account: %+v, %v", account, err)
	}
	return account.State
}
