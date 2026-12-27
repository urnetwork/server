//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HELP-1 (INTEGRATION.md) for a Team's CI runner, which has no person of its own: whose conversation its message is
// in, and who reads it.

package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// HELP-1, a Team's CI runner. A tagged runner has no person, so it writes to support once an Owner accepted the notice
// for the network. Its message is in its sponsor Ada's conversation under its agent's name, and a person answers it
// there. The runner reads its own item and none of Ada's, and Ben, another member, reads neither.
//
// The runner's agent stands on a Harness made here: the runner's own opens no run, since the claim a run takes first is
// a file in its member's vault and a tagged sidecar has neither (user_bot_context_writer_test.go).
func TestE2eUserHelp1Runner(t *testing.T) {
	const (
		agentName  = "ci-review"
		runnerText = "The nightly build of the panel failed at its last step."
	)
	run := newSafeQualification(t, "HELP-1", "default", 1)
	t.Cleanup(func() { run.report(t) })
	closing := newSafeClose(t, "HELP-1", safeCloseWatched, "nobody buys anything: the runner's model is scripted")
	requireUserSdkFixture(t)
	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		privacy := watchSafePrivacy(t, world.World, runnerText, userHelpPersonText, userHelpReply)
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{
			Models: []*sidecar.InferManifestModel{computetest.ScriptedManifestModel(computetest.ScriptedModelDefault)},
		})
		if err != nil {
			t.Fatal(err)
		}
		manifest := model.Manifest()
		manifest.Support = true
		sidecar.UseInferReleaseManifestForTest(t, manifest)
		support := openWorldSupport(ctx, t, world.World, help1RunnerHost)
		sidecar.UseSupportServiceClientForTest(t, support.HttpClient())

		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "help-runner", 1, []string{"ci"}
		settings.OwnerDeviceSettings = world.configureDirectDevice
		// a Team's statements of a week, made in seconds
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		ada := team.Owner.Devices()[0]
		vault, err := createWorldMemberVault(ctx, team.WorldNetwork)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, team.WorldNetwork, vault)
		person, err := world.NewPerson(ctx, "help-ben")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, ada, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		member, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, ada, member); err != nil {
			t.Fatal(err)
		}
		bens, err := team.AddMemberDevices(ctx, member, invite, 1)
		if err != nil {
			t.Fatal(err)
		}
		tagged, err := team.AddTagged(ctx, ada, "ci", 1)
		if err != nil {
			t.Fatal(err)
		}
		laptop, ben, runner := ada.Sidecar(), bens[0].Sidecar(), tagged[0].Sidecar()
		support.wakeSidecar(ada.MemberId, laptop.Identity().SidecarId)
		release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "help-runner", Clock: sidecar.RealClock{}})
		if err != nil {
			t.Fatal(err)
		}
		policy := release.NewPolicy(1)
		help1Policy(t, policy, help1RunnerHost, 1, help1Provider)
		signed, err := release.Sign(policy, computetest.FakePolicySignerPolicy)
		if err != nil {
			t.Fatal(err)
		}
		clients := map[*sidecar.Sidecar]*sidecar.SupportClient{}
		for _, core := range []*sidecar.Sidecar{laptop, ben, runner} {
			device, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed})
			if err != nil {
				t.Fatal(err)
			}
			if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
				t.Fatal(err)
			}
			if clients[core], err = core.Support(); err != nil {
				t.Fatal(err)
			}
		}
		if err := userBot4Record(t, runner).BindMemberReplica(tagged[0].Follower().Client(), runner.EvsClient()); err != nil {
			t.Fatal(err)
		}
		agent := help1Agent(ctx, t, runner, model, nil, &sidecar.HarnessAgentSpec{
			Name: agentName, Model: computetest.ScriptedModelDefaultName, Profile: sidecar.HarnessProfileLocal,
			Tools: []string{sidecar.AgentToolWorkPlan, sidecar.HarnessToolSupportSend, sidecar.HarnessToolSupportList, sidecar.HarnessToolSupportRead},
		})
		report := map[string]any{"text": runnerText, "kind": "bug"}

		// nobody accepted the notice for the network: Ada's own acceptance is hers alone
		app := net6SdkApp(t, ctx, laptop, slices.Concat(sidecar.DaemonComputeDisclosureMethods(nil), sidecar.DaemonSupportConversationMethods()))
		app.SetDisclosureLocale("en")
		if view := safetyRouteView(t, app, sidecar.SupportDisclosureId); !strings.Contains(strings.Join(view.Exposed, "\n"), help1Provider) {
			t.Fatalf("Ada's app shows support's notice as %+v", view)
		}
		if err := app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
			t.Fatalf("accept support's notice for Ada: %v", err)
		}
		help1Work(ctx, t, model, agent, "Tell support that the nightly build failed.",
			safeUserTurn("the nightly build failed", "n-early", "support_send", report), safeDeskSay("n-early", "An Owner has to accept support's notice."))
		if refused := help1ToolText(t, model, "n-early"); !strings.Contains(refused, string(sidecar.SupportRefusalDisclosureRequired)) || len(support.Messages()) != 0 {
			t.Fatalf("before the network's acceptance the runner's report came to %q", refused)
		}
		if err := app.AckNetworkDisclosure(sidecar.SupportDisclosureId); err != nil {
			t.Fatalf("accept support's notice for the network: %v", err)
		}
		config := ada.Follower().Client()
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		awaitUserModelRunnerPolicy(t, ctx, runner, config.Pin().GetVersion())
		run.pass(t, world.World, 0)

		adaRef := help1Queued(t, help1Send(t, app, map[string]any{"text": userHelpPersonText}))
		help1Work(ctx, t, model, agent, "Now report the nightly build to support.",
			safeUserTurn("report the nightly build", "n-report", "support_send", report), safeDeskSay("n-report", "Support has it."))
		runnerRef := help1SentOf(t, help1ToolText(t, model, "n-report")).queued(t)
		help1Await(ctx, t, "the workspace to hold Ada's message and the runner's", func() (bool, error) {
			return support.Message(adaRef) != nil && support.Message(runnerRef) != nil, nil
		})
		hers, its := support.Message(adaRef), support.Message(runnerRef)
		if its.Tier != sidecar.SupportTierAgent || its.Approved != sidecar.SupportApprovedNone || its.Body.Text != runnerText ||
			its.Body.Sender.Agent != agentName || its.Body.Sender.Where != "a tagged sidecar" || its.Body.Sender.Person || its.Body.Disclosure != 1 ||
			its.SidecarId != runner.Identity().SidecarId || its.MemberId == nil || *its.MemberId != ada.MemberId || its.Entry == hers.Entry {
			t.Fatalf("the workspace holds the runner's report as %+v from %+v", its, its.Body.Sender)
		}

		// a person answers both; the runner is woken for its own alone and Ada's laptop for each
		human := support.Desk(help1Author)
		for _, entry := range []string{hers.Entry, its.Entry} {
			answer, err := human.Reply(ctx, entry, userHelpReply+" #"+entry)
			if err != nil {
				t.Fatalf("answer #%s: %v", entry, err)
			}
			help1Hinted(ctx, t, world.World, laptop.Identity().ClientId, entry, uint32(answer.Seq))
			if entry == its.Entry {
				help1Hinted(ctx, t, world.World, runner.Identity().ClientId, entry, uint32(answer.Seq))
			}
		}
		for _, hint := range worldSupportHints(ctx, t, world.World, runner.Identity().ClientId) {
			if strings.Contains(string(hint.Hint), hers.Entry) {
				t.Fatal("the runner was woken for Ada's item")
			}
		}
		help1Await(ctx, t, "the answer on the runner", func() (bool, error) {
			items, err := clients[runner].List(&sidecar.SupportListArgs{AgentName: agentName})
			return len(items) == 1 && 0 < items[0].Replies, err
		})
		if held, err := clients[runner].List(nil); err != nil || len(held) != 1 || held[0].Entry != its.Entry {
			t.Fatalf("the runner holds %d items of support's: %v", len(held), err)
		}
		help1Work(ctx, t, model, agent, "See whether support answered.",
			safeUserTurn("whether support answered", "n-list", "support_list", map[string]any{}),
			safeNextTurn("n-list", "n-other", "support_read", map[string]any{"entry": hers.Entry}),
			safeNextTurn("n-other", "n-read", "support_read", map[string]any{"entry": its.Entry}),
			safeDeskSay("n-read", "It is repaired."))
		if stubs := help1ToolText(t, model, "n-list"); !strings.Contains(stubs, its.Entry) || strings.Contains(stubs, hers.Entry) || strings.Contains(stubs, userHelpReply) {
			t.Fatalf("the runner lists %q", stubs)
		}
		if refused := help1ToolText(t, model, "n-other"); !strings.Contains(refused, string(sidecar.SupportRefusalNotFound)) || strings.Contains(refused, userHelpReply) {
			t.Fatalf("the runner opens Ada's item: %q", refused)
		}
		if read := help1ToolText(t, model, "n-read"); !strings.Contains(read, userHelpReply+" #"+its.Entry) || !agent.Run().Tainted() {
			t.Fatalf("the runner read %q with its run tainted %t", read, agent.Run().Tainted())
		}

		// Ada sees both in her one conversation; Ben sees neither
		items := []*help1Item{}
		help1Await(ctx, t, "both answers in Ada's conversation", func() (bool, error) {
			items, _ = help1Conversation(t, app)
			return len(items) == 2 && len(items[0].lines()) == 2 && len(items[1].lines()) == 2, nil
		})
		want := map[string][]string{
			hers.Entry: {"you: " + userHelpPersonText, "reply of support: " + userHelpReply + " #" + hers.Entry},
			its.Entry:  {agentName + ": " + runnerText, "reply of support: " + userHelpReply + " #" + its.Entry},
		}
		for _, item := range items {
			if !slices.Equal(item.lines(), want[item.Stub.Entry]) {
				t.Fatalf("Ada's app shows #%s as %q", item.Stub.Entry, item.lines())
			}
		}
		help1Await(ctx, t, "Ben's laptop to read his own conversation", func() (bool, error) { return clients[ben].Wake(ctx) == nil, nil })
		if seen, err := clients[ben].List(nil); err != nil || len(seen) != 0 {
			held, _ := json.Marshal(seen)
			t.Fatalf("Ben's conversation holds %s: %v", held, err)
		}
		for _, entry := range []string{hers.Entry, its.Entry} {
			if _, err := clients[ben].Read(ctx, &sidecar.SupportReadArgs{Entry: entry}); sidecar.SupportRefusalOf(err) != sidecar.SupportRefusalNotFound {
				t.Fatalf("Ben opens #%s: %v", entry, err)
			}
		}
		if _, errs := support.wakes(); len(errs) != 0 {
			t.Fatalf("the push refused %v", errs)
		}
		if err := support.Party().Check(); err != nil {
			t.Fatal(err)
		}
		privacy.check(t)
		closing.finish(ctx, t)
	})
}
