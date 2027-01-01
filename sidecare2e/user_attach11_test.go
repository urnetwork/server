//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-11: Dana approved a program's schedule and edits the program. Only an
// edit of what it does waits for a new approval (QD-1514). A share's id is
// drawn apart from the program. TMPL-18's world holds her two desktops and her
// phone.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What Dana's laptop shows at the close.
const (
	userAttach11Laptop = "Dana's laptop"
	userAttach11Sheet  = "the schedule sheet"
)

// A share id: 16 random bytes in lowercase base32 with no padding.
var userAttach11ShareId = regexp.MustCompile(`^[a-z2-7]{25}[aeimquy4]$`)

func TestE2eUserAttach11(t *testing.T) {
	qualification := qualifyUserReview(t, "ATTACH-11", 3)
	requireUserSdkFixture(t)
	if !inComputeTlsChild(t) {
		if !t.Failed() {
			qualification.ranInChild()
		}
		return
	}
	closing := closeTmpl(t, "ATTACH-11", defaultPebbleCaseCloseSettings("ATTACH-11"))
	closing.leaveOut("the case sends nothing out, and each approval is used once, as the vault's record reads", sidecartest.CaseCheckOnce)
	var engine *computetest.ScriptedModel
	withProgramShareWorldOn(t, func(t testing.TB) { engine = tmplModels(t, "") }, func(t testing.TB, ctx context.Context, world *World, shares *programShareWorld) {
		// the edge and the certs worker each carry their own key at the dns API
		if err := closing.currentCapture().ExpectCredential("dns_internal_credential", sidecartest.PrivacyClassHandler, WorldBlockDns+" request head"); err != nil {
			t.Fatal(err)
		}
		core := shares.desktops[0].device.Sidecar()
		userProgramHarness(t, core, engine)
		laptop := newUserReviewTerminal(t, ctx, userReviewRuntimeDirectory(t), "laptop", core)
		laptop.serve(t, sidecar.ProgramShareDaemonMethods(laptop.daemon))
		dana := &userAttach11{t: t, closing: closing, shares: shares, laptop: laptop, programId: sidecar.NewId()}

		reviewed := dana.program()
		dana.save(ctx, reviewed)
		base := userAttach11Sha256(t, reviewed)
		dana.schedule(ctx, base)
		dana.requireSchedule(ctx, "the reviewed program", false)

		// Dana turns the graph around, renames the program and rewrites what the
		// page says of it, then stars it in the app
		shown := dana.program()
		slices.Reverse(shown.Agents)
		slices.Reverse(shown.Edges)
		shown.Name, shown.Description = "Evening shelf count", "Counts the shelf after closing."
		// the answer to the push of her edit is lost, and the program has one version of it
		saved := qualification.disturb(t, world, userLostPush(1, shares.desk.vault))
		dana.save(ctx, shown)
		saved()
		if err := laptop.app.Programs().Favorite(dana.programId.String(), true); err != nil {
			t.Fatalf("star the program in the app: %v", err)
		}
		dana.push(ctx)
		kept := dana.review(ctx)
		if digest := kept.Approval.Schedule.ManifestSha256.String(); digest != base || len(kept.Approval.Widens) != 0 {
			t.Errorf("a changed name, order and star read as manifest %s widening %q, want %s and nothing", digest, kept.Approval.Widens, base)
		}
		if kept.Approval.Schedule.Name != shown.Name {
			t.Errorf("the schedule sheet names the program %q, want %q", kept.Approval.Schedule.Name, shown.Name)
		}
		dana.requireStored(ctx, "the renamed program", base, func(version *sidecar.ProgramVersion) bool {
			return version.Program.Name == shown.Name && version.Program.Favorite
		})
		dana.requireSchedule(ctx, "the renamed program", false)

		// Each edit starts from the reviewed program under an approval that
		// stands. What an edit ended stays ended when Dana takes the edit back
		// (section 29.4), so she approves the reviewed program again.
		seen, last := map[string]string{base: "the reviewed program"}, ""
		for index, edit := range []struct {
			name string
			make func(program *sidecar.Program)
		}{
			{name: "an input", make: func(program *sidecar.Program) { program.Inputs[0].Prompt = "Which shelf, and which side?" }},
			{name: "a role", make: func(program *sidecar.Program) { program.Agents[1].Role = "Second counter" }},
			{name: "an instruction", make: func(program *sidecar.Program) {
				program.Agents[0].Spec.Instructions += " Count twice."
			}},
			{name: "a model", make: func(program *sidecar.Program) { program.Agents[1].Spec.Model = "local-grok-off" }},
			{name: "a budget", make: func(program *sidecar.Program) { program.Agents[0].Spec.Budget.RunNanoUsd += 1 }},
			{name: "a tool", make: func(program *sidecar.Program) {
				program.Agents[1].Spec.Tools = append(program.Agents[1].Spec.Tools, "ls")
			}},
			{name: "an edge", make: func(program *sidecar.Program) { program.Edges[1].Kind = sidecar.ProgramEdgeLaunches }},
		} {
			if last != "" {
				dana.save(ctx, dana.program())
				dana.requireSchedule(ctx, last+" put back", true)
				approved := func() {}
				if index == 1 {
					// one yes on her phone, whose answer is lost, approves the program once
					approved = qualification.disturb(t, world, userLostPushBy(shares.desk.app.Core().Identity().ClientId, shares.desk.vault))
				}
				dana.schedule(ctx, base)
				approved()
				dana.requireSchedule(ctx, last+" put back and approved again", false)
			}
			last = edit.name
			changed := dana.program()
			edit.make(changed)
			ended := func() {}
			if index == 0 {
				// the edit ends the approval, though the answer to the push of it is lost
				ended = qualification.disturb(t, world, userLostPush(1, shares.desk.vault))
			}
			dana.save(ctx, changed)
			ended()
			want := userAttach11Sha256(t, changed)
			if other, repeated := seen[want]; repeated {
				t.Fatalf("%s hashes as %s does", edit.name, other)
			}
			seen[want] = edit.name
			review := dana.review(ctx)
			widens := fmt.Sprintf("the program's manifest SHA-256 %s, from %s", want, base)
			if digest := review.Approval.Schedule.ManifestSha256.String(); digest != want || !slices.Contains(review.Approval.Widens, widens) {
				t.Errorf("%s changed reads as manifest %s widening %q, want %s", edit.name, digest, review.Approval.Widens, want)
			}
			dana.requireStored(ctx, edit.name+" changed", want, func(version *sidecar.ProgramVersion) bool {
				digest, err := sidecar.ProgramManifestSha256(version.Program)
				return err == nil && hex.EncodeToString(digest[:]) == want
			})
			dana.requireSchedule(ctx, edit.name+" changed", true)
		}

		// Two shares of one program take ids of their own, which say nothing of it.
		ids := []string{}
		for range 2 {
			raw, err := laptop.app.Programs().ReviewShare(dana.programId.String(), "{}")
			review := userReviewJson[sidecar.ProgramShareReview](t, raw, err)
			if !userAttach11ShareId.MatchString(review.ShareId) || !strings.HasSuffix(review.Link, "/"+review.ShareId) || slices.Contains(ids, review.ShareId) {
				t.Errorf("a share's link is %s, want a new id of 26 characters, a to z and 2 to 7", review.Link)
			}
			for digest := range seen {
				if strings.Contains(digest, review.ShareId) {
					t.Errorf("the share's id %s is a piece of a manifest's hash", review.ShareId)
				}
			}
			ids = append(ids, review.ShareId)
		}
		if page := dana.page(); len(page.Shares) != 0 {
			t.Errorf("two sheets nobody confirmed left %d shares", len(page.Shares))
		}

		// she approved the reviewed program, and once more after each edit but the last
		approvals := slices.Repeat(tmplApproved, len(seen)-1)
		names := map[sidecar.Id]string{core.Identity().SidecarId: tmplLaptop, shares.desk.app.Core().Identity().SidecarId: tmplPhone}
		tmplRecord(closing, "Dana's vault", shares.desk.vault, names, approvals, shares.desk.writer, shares.desk.answers)
		const instructions = "the program's instructions"
		closing.settings.Privacy.UnshownKindReasons[instructions] = "she edits them in the store that the app's calls end in, and opens no page of an agent"
		closing.Plant(closing.currentCapture(), instructions, "Count the synthetic shelf and hand the count over.")
		closing.Plant(closing.currentCapture(), "the program's new name", "Evening shelf count")
		closing.Screens().Says(userAttach11Laptop, userAttach11Sheet, "Evening shelf count")
		closing.finish(ctx, t)
		qualification.finish(t)
	}, closing.join)
}

// Dana at her laptop, whose program her other desktop reads and her phone
// approves.
type userAttach11 struct {
	t         testing.TB
	closing   *caseClose
	shares    *programShareWorld
	laptop    *userReviewTerminal
	programId sidecar.Id
	// The approved schedule, zero before one.
	scheduleId sidecar.Id
}

// The program as Dana reviewed it, a fresh value each call.
func (self *userAttach11) program() *sidecar.Program {
	agent := func(name string, role string, instructions string) sidecar.ProgramAgent {
		return sidecar.ProgramAgent{Role: role, Spec: sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileLocal, Model: "local-qwen-off",
			Instructions: instructions, Tools: []string{"read"}, Budget: &sidecar.HarnessBudget{RunNanoUsd: 40_000_000, DayNanoUsd: 200_000_000, MonthNanoUsd: 900_000_000}}}
	}
	return &sidecar.Program{
		Id: self.programId, Kind: sidecar.ProgramKindPrompt, Name: "Shelf count", Description: "Counts the shelf every morning.", Entry: "counter", Trusted: true,
		Agents: []sidecar.ProgramAgent{
			agent("counter", "Shelf counter", "Count the synthetic shelf and hand the count over."),
			agent("checker", "Count checker", "Check the count that arrives."),
		},
		Edges: []sidecar.ProgramEdge{
			{From: "counter", To: "checker", Kind: sidecar.ProgramEdgeLaunches}, {From: "checker", To: "counter", Kind: sidecar.ProgramEdgeMessages},
		},
		Inputs: []sidecar.ProgramInput{{Name: "shelf", Kind: sidecar.ProgramInputText, Prompt: "Which shelf?"}},
	}
}

// Saves program over the version that stands, as Dana's own edit. The app edits
// a program's attempts and models alone, so the edit goes through the store the
// app's calls end in.
func (self *userAttach11) save(ctx context.Context, program *sidecar.Program) {
	self.t.Helper()
	store, err := self.laptop.core.ProgramStore()
	if err != nil {
		self.t.Fatal(err)
	}
	args := &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}
	if self.scheduleId != (sidecar.Id{}) {
		standing, err := store.Get(ctx, self.programId)
		if err != nil {
			self.t.Fatal(err)
		}
		args.Replaces = &standing.EntryId
	}
	if _, err := store.Put(ctx, args); err != nil {
		self.t.Fatalf("save the program: %v", err)
	}
	self.push(ctx)
}

func (self *userAttach11) push(ctx context.Context) {
	self.t.Helper()
	if err := flushCaseRecord(ctx, self.shares.desk.writer); err != nil {
		self.t.Fatalf("push the saved program: %v", err)
	}
}

func (self *userAttach11) page() *sidecar.ProgramPage {
	self.t.Helper()
	raw, err := self.laptop.app.Programs().Show(self.programId.String())
	return userReviewJson[sidecar.ProgramPage](self.t, raw, err)
}

// The app's schedule sheet over the program as it stands, on the terms Dana
// approved or will.
func (self *userAttach11) review(ctx context.Context) *sidecar.ProgramPageScheduleReview {
	self.t.Helper()
	request := &sidecar.ProgramPageScheduleRequest{
		Trigger: "daily 06:30", Zone: "UTC", Runner: self.laptop.core.Identity().SidecarId.String(), RunnerName: "Dana's laptop", Tools: []string{"read"},
		RunBudgetNanoUsd: 100_000_000, MonthBudgetNanoUsd: 1_000_000_000,
	}
	if self.scheduleId != (sidecar.Id{}) {
		request.ScheduleId = self.scheduleId.String()
	}
	draft, err := json.Marshal(request)
	if err != nil {
		self.t.Fatal(err)
	}
	raw, err := self.laptop.app.Programs().ReviewSchedule(self.programId.String(), string(draft))
	self.closing.Screens().Showed(userAttach11Laptop, userAttach11Sheet, raw)
	return userReviewJson[sidecar.ProgramPageScheduleReview](self.t, raw, err)
}

// Dana schedules the program in the app and approves it on her phone, whose
// card names the manifest.
func (self *userAttach11) schedule(ctx context.Context, manifest string) {
	self.t.Helper()
	review := self.review(ctx)
	if digest := review.Approval.Schedule.ManifestSha256.String(); digest != manifest {
		self.t.Fatalf("the schedule sheet binds manifest %s, want %s", digest, manifest)
	}
	file := func(state string) *sidecar.ProgramPageScheduleFiled {
		self.t.Helper()
		raw, err := self.laptop.app.Programs().Schedule(review.ReviewId)
		filed := userReviewJson[sidecar.ProgramPageScheduleFiled](self.t, raw, err)
		if filed.State != state {
			self.t.Fatalf("the schedule is %s, want %s", filed.State, state)
		}
		return filed
	}
	pending := file(sidecar.ProgramPageStatePending)
	if pending.ApprovalId == nil {
		self.t.Fatal("the schedule waits on no approval")
	}
	card := self.shares.desk.decide(ctx, self.t, *pending.ApprovalId, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove)
	if !strings.Contains(card.Text, manifest) {
		self.t.Errorf("the phone's card names no manifest %s:\n%s", manifest, card.Text)
	}
	self.closing.Screens().Showed("Dana's phone", "the schedule's card", card.Text)
	self.closing.Screens().Says("Dana's phone", "the schedule's card", manifest)
	self.scheduleId = *file(sidecar.ProgramPageStateFiled).ScheduleId
	self.push(ctx)
}

// Fails unless the program's page says its schedule stands, or that it waits
// for a new approval.
func (self *userAttach11) requireSchedule(ctx context.Context, what string, waits bool) {
	self.t.Helper()
	schedule, want, waitsOn := self.page().Schedule, "active", ""
	if waits {
		want, waitsOn = "paused", "approval"
	}
	if schedule == nil || schedule.ScheduleId == nil || *schedule.ScheduleId != self.scheduleId || schedule.State != want || schedule.Paused != waits || schedule.WaitsOn != waitsOn {
		self.t.Errorf("with %s the page shows the schedule %+v, want it %s", what, schedule, want)
	}
}

// Fails unless Dana's other desktop reads, from the signed vault, the version
// ready takes, with manifest as its hash.
func (self *userAttach11) requireStored(ctx context.Context, what string, manifest string, ready func(version *sidecar.ProgramVersion) bool) {
	self.t.Helper()
	store, err := self.shares.desktops[1].device.Sidecar().ProgramStore()
	if err != nil {
		self.t.Fatal(err)
	}
	awaitPassiveVaultT3(self.t, ctx, what+" on Dana's other desktop", func(step context.Context) (bool, error) {
		version, err := store.Get(step, self.programId)
		if err != nil || !ready(version) {
			return false, nil
		}
		digest, err := sidecar.ProgramManifestSha256(version.Program)
		if err == nil && hex.EncodeToString(digest[:]) != manifest {
			err = fmt.Errorf("manifest %x, want %s", digest, manifest)
		}
		return err == nil, err
	})
}

// The hash of what program does, worked out here from the format alone: RFC
// 8785's canonical JSON of the manifest of DESIGN-COMPUTE §29.10, whose agents
// stand in name order and whose edges in theirs. The fixture's text holds
// nothing JSON escapes, so sorted keys are all the canonical form asks.
func userAttach11Sha256(t testing.TB, program *sidecar.Program) string {
	t.Helper()
	agents := []map[string]any{}
	for _, agent := range program.Agents {
		spec := agent.Spec
		agents = append(agents, map[string]any{
			"name": spec.Name, "model": spec.Model, "profile": spec.Profile, "tools": spec.Tools, "instructions": spec.Instructions, "role": agent.Role,
			"budget": map[string]any{"Id": spec.Budget.Id.String(), "DayNanoUsd": spec.Budget.DayNanoUsd, "MonthNanoUsd": spec.Budget.MonthNanoUsd, "RunNanoUsd": spec.Budget.RunNanoUsd},
		})
	}
	slices.SortFunc(agents, func(a map[string]any, b map[string]any) int {
		return strings.Compare(a["name"].(string), b["name"].(string))
	})
	edges := slices.Clone(program.Edges)
	slices.SortFunc(edges, func(a sidecar.ProgramEdge, b sidecar.ProgramEdge) int {
		return strings.Compare(a.From+"\x00"+a.To+"\x00"+a.Kind, b.From+"\x00"+b.To+"\x00"+b.Kind)
	})
	links, inputs := []map[string]any{}, []map[string]any{}
	for _, edge := range edges {
		links = append(links, map[string]any{"from": edge.From, "to": edge.To, "kind": edge.Kind})
	}
	for _, input := range program.Inputs {
		inputs = append(inputs, map[string]any{"name": input.Name, "kind": input.Kind, "prompt": input.Prompt})
	}
	canonical, err := json.Marshal(map[string]any{"format": 1, "kind": program.Kind, "entry": program.Entry, "inputs": inputs, "agents": agents, "edges": links})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:])
}
