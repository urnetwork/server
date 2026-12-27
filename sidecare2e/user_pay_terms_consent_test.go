//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// TestE2eUserPay2TermsConsent exercises a team's compute terms through the
// mounted API with enrolled devices and a private synthetic publication.
func TestE2eUserPay2TermsConsent(t *testing.T) {
	run := readUserPayRun(t, "PAY-2", 1)
	closing := newCaseClose(t, "PAY-2", nil)
	requireLoopbackOnly(t, "the PAY-2 consent fixture")
	e2eTestEnv().Run(t, func(t testing.TB) {
		first := computemodel.ComputeTermsClauseText{
			Clause:  computemodel.ComputeTermsClauseWebSearch,
			Version: 1,
			Text:    "Synthetic clause for the private team consent fixture.",
		}
		t.Cleanup(handler.InstallComputeTermsPublicationForTest(nil, first))

		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		closing.join(settings)
		configureComputeLedgerWorld(settings, "")
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "dana-pay-terms"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatalf("enroll Dana's team: %v", err)
		}
		note := closing.tierNote(ctx, t, team.WorldNetwork)
		dana := team.Owner.Devices()[0]
		cleo := addUserPay6Member(ctx, t, team, "cleo-pay-terms", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		ben := addUserPay6Member(ctx, t, team, "ben-pay-terms", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		if _, err := team.SetAdmins(ctx, dana, []*WorldTeamMember{ben}); err != nil {
			t.Fatalf("sign Ben's team admin role: %v", err)
		}
		runners, err := team.AddTagged(ctx, dana, "ci", 1)
		if err != nil {
			t.Fatalf("enroll the team's tagged runner: %v", err)
		}
		world.awaitApiProjection(ctx, runners[0])

		owner := world.client(dana)
		member := world.client(cleo.Devices()[0])
		admin := world.client(ben.Devices()[0])
		runner := world.client(runners[0])
		read := func(label string, client *sidecar.ComputeClient, mayAccept bool, publication computemodel.ComputeTermsClauseText) *sidecar.ComputeTerms {
			t.Helper()
			view, err := client.Terms(ctx)
			if err != nil || view == nil {
				t.Fatalf("%s reads the terms: %v", label, err)
			}
			clause := view.WebSearchClause
			if view.TermsVersion != computemodel.ComputeTermsVersion || view.MayAccept != mayAccept ||
				clause == nil || clause.Version != publication.Version || clause.Text != publication.Text {
				t.Fatalf("%s's terms view: %+v, clause %+v", label, view, clause)
			}
			return view
		}
		accept := func(label string, client *sidecar.ComputeClient, memberId sidecar.Id, version int64) *sidecar.ComputeTermsAcceptance {
			t.Helper()
			want := &sidecar.ComputeTermsAcceptance{
				Clause: sidecar.ComputeTermsClauseWebSearch, Version: version,
				MemberId: memberId, AcceptTime: world.clock.Now(),
			}
			view, err := client.AcceptTerms(ctx, version)
			if err != nil || view == nil {
				t.Fatalf("%s accepts the published version %d: %v", label, version, err)
			}
			requireUserPay2TermsAcceptance(t, label, view, want, true)
			return want
		}

		ownerView := read("Dana", owner, true, first)
		requireUserPay2TermsAcceptance(t, "Dana", ownerView, nil, false)
		memberView := read("Cleo", member, false, first)
		requireUserPay2TermsAcceptance(t, "Cleo", memberView, nil, false)
		_, err = member.AcceptTerms(ctx, memberView.WebSearchClause.Version)
		requireComputeRefusal(t, err, http.StatusForbidden, sidecar.ComputeRefusalRoleRequired)
		_, err = runner.Terms(ctx)
		requireComputeRefusal(t, err, http.StatusForbidden, handler.ComputeApiRefusalCredentialRefused)
		_, err = runner.AcceptTerms(ctx, ownerView.WebSearchClause.Version)
		requireComputeRefusal(t, err, http.StatusForbidden, sidecar.ComputeRefusalRoleRequired)
		requireUserPay2TermsAcceptance(t, "Dana after the refused requests", read("Dana", owner, true, first), nil, false)

		ownerReceipt := accept("Dana", owner, team.Owner.MemberId, ownerView.WebSearchClause.Version)
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		requireUserPay2TermsAcceptance(t, "Cleo", read("Cleo", member, false, first), ownerReceipt, true)

		revised := first
		revised.Version++
		revised.Text = "Revised synthetic clause for the private team consent fixture."
		t.Cleanup(handler.InstallComputeTermsPublicationForTest(nil, revised))
		adminView := read("Ben", admin, true, revised)
		requireUserPay2TermsAcceptance(t, "Ben", adminView, ownerReceipt, false)

		world.clock.AdvanceTo(ownerReceipt.AcceptTime.Add(time.Second))
		adminReceipt := accept("Ben", admin, ben.MemberId, adminView.WebSearchClause.Version)
		requireUserPay2TermsAcceptance(t, "Dana", read("Dana", owner, true, revised), adminReceipt, true)
		requireUserPay2TermsAcceptance(t, "Cleo", read("Cleo", member, false, revised), adminReceipt, true)
		t.Log("PAY-2 records Owner and Admin acceptance with version, member and time and refuses the member and tagged runner")
		// accepting a clause buys nothing and signs nothing in the log
		closing.expectWallets(ctx, t, &payWallet{
			network: team.WorldNetwork, files: []*caseRepoFile{note},
			statements: []string{
				"repo_create(directory)", "repo_create", "repo_grant", "member_admit", "sidecar_admit", "member_admit", "sidecar_admit",
				"admin_set", "sidecar_admit",
			},
		})
		closing.finish(ctx, t)
	})
	run.qualify(t, nil, false)
}

func requireUserPay2TermsAcceptance(t testing.TB, label string, view *sidecar.ComputeTerms, want *sidecar.ComputeTermsAcceptance, current bool) {
	t.Helper()
	got := view.AcceptedClause(sidecar.ComputeTermsClauseWebSearch)
	if view.SearchAccepted != (want != nil) || view.SearchCurrent != current {
		t.Fatalf("%s's acceptance flags: accepted %t, current %t", label, view.SearchAccepted, view.SearchCurrent)
	}
	if want == nil {
		if got != nil {
			t.Fatalf("%s expected no consent record, read %+v", label, got)
		}
		return
	}
	if got == nil || got.Version != want.Version || got.MemberId != want.MemberId || !got.AcceptTime.Equal(want.AcceptTime) {
		t.Fatalf("%s's consent record: got %+v, want %+v", label, got, want)
	}
}
