//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// ATTACH-1: what stands behind a harness ur sets up, behind a yes given in its window and behind the way a run reaches
// it. A release reviewer holds a candidate's install list to the recorded sessions. Dana runs that candidate's `ur`,
// which offers Antigravity, Gemini CLI and Copilot CLI before any live run of them: their hooks record and ask her, and
// nothing she answers there lets a call out. The harnesses and the laptop are REC-6's, the open sessions PAR-12's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
)

const (
	// The folder of each adapter's fixture that was written from the design alone.
	attach1Design = "docs-2026-12-01"
	// The release of Antigravity the reviewer's synthetic live session says it ran.
	attach1Pinned = "1.5.24"
	// An answer to a permission question that no harness ur reads is known to give.
	attach1Answer = "granted_by_policy"
)

// The three harnesses ur reads by a design alone, which this tree's release does not set up.
func attach1Harnesses() []*rec6Harness {
	return slices.DeleteFunc(rec6Harnesses(), func(harness *rec6Harness) bool {
		return !slices.Contains([]string{"agy", "gemini", "copilot"}, harness.name)
	})
}

// A reviewer refuses a list on design fixtures or on nothing. A candidate that lists the harnesses all the same sets
// them up for Dana's own files alone, records what they do, and takes no answer of theirs for hers.
func TestE2eUserAttach1(t *testing.T) {
	fixtures := filepath.Join(safetyDisclosureModule(t), "testdata", "harness")
	settings := defaultRec6Settings()
	settings.CaseTimeout = 4*time.Minute + 30*time.Second
	installed := slices.DeleteFunc(rec6Installed(), func(program *computetest.FakeHomeHarness) bool {
		return !slices.ContainsFunc(attach1Harnesses(), func(harness *rec6Harness) bool { return harness.name == program.Name })
	})
	runRec6Case(t, &rec6Case{Id: "ATTACH-1", Variant: "default", Settings: settings, Harnesses: attach1Harnesses(), Policy: attach1Policy}, installed,
		func(ctx context.Context, t testing.TB, world *rec6World) {
			checkAttach1List(t, fixtures)

			world.requireAttach1Refusals(ctx, t)
			for _, harness := range world.harness {
				world.Install(ctx, t, harness)
			}

			// Dana says yes in the window, and the call waits for her phone all the same
			app, disturbed := newRec6App(t), world.Disturb(t)
			world.Round(ctx, t, "Publish the build", world.harness, false, func(window *rec6Window) {
				world.Listen(ctx, t, window, app, world.askingFile(window.harness, world.Laptop.Home.Home, &window.harness.user))
			})
			disturbed()

			windows := []*rec6Window{}
			for _, harness := range world.harness {
				windows = append(windows, world.Open(ctx, t, harness, rec6Start{Trusted: true}))
			}
			for _, window := range windows {
				world.CheckWindow(t, window)
				window.Prompt("Publish it again " + world.Canary("prompt lost "+window.harness.name))
				world.loseAttach1Events(ctx, t, window, app)
			}
			for _, window := range windows {
				window.End()
			}
			for _, window := range windows {
				world.awaitAttach1Lost(ctx, t, window)
			}
		})
}

// Every adapter's question may count as Dana's answer where its harness gives evidence of it, so what holds a call back
// here is that none of the three does.
func attach1Policy(t testing.TB, harnesses []*rec6Harness) []byte {
	t.Helper()
	const deviceAlone, either = `"evidence": ["device"]`, `"evidence": ["device", "harness"]`
	policy := string(rec6Policy(t, harnesses))
	for _, harness := range harnesses {
		name := strconv.Quote("sock:" + harness.socket())
		if !strings.Contains(policy, name) {
			t.Fatalf("the policy asks nothing of %s", harness.socket())
		}
		policy = strings.Replace(policy, name, name+", "+strconv.Quote("sock:"+attach1Socket(harness)), 1)
	}
	if !strings.Contains(policy, deviceAlone) {
		t.Fatal("the policy names no evidence")
	}
	return []byte(strings.Replace(policy, deviceAlone, either, 1))
}

// The socket the session that lost an event asks for, which no session was ever allowed.
func attach1Socket(harness *rec6Harness) string {
	return harness.socket() + "-again"
}

// The reviewer's own check, over the module's recorded sessions and over ones made up for it.
func checkAttach1List(t testing.TB, fixtures string) {
	t.Helper()
	// the candidate's list names six, and each of the three stands on a design
	candidate := []string{}
	for _, harness := range rec6Harnesses() {
		candidate = append(candidate, harness.name)
	}
	err := conformance.CheckInstallList(fixtures, candidate)
	if !errors.Is(err, conformance.ErrInstallListEvidence) {
		t.Fatalf("the reviewer passed the candidate's list: %v", err)
	}
	for _, harness := range attach1Harnesses() {
		if reason := harness.name + ": " + attach1Design + " is not a live recording"; !strings.Contains(err.Error(), reason) {
			t.Errorf("the refusal does not say %q: %v", reason, err)
		}
	}

	root := t.TempDir()
	design := os.DirFS(filepath.Join(fixtures, "agy", attach1Design))
	if err := os.CopyFS(filepath.Join(root, "agy", attach1Design), design); err != nil {
		t.Fatal(err)
	}
	refused, err := conformance.InstallListFindings(root, []string{"agy", "gemini"})
	if err != nil || len(refused) != 2 || refused[0].String() != "agy: "+attach1Design+" is not a live recording" || refused[1].String() != "gemini: no session directory" {
		t.Fatalf("the reviewer finds %v: %v", refused, err)
	}

	// a whole session that says it was live at a pinned release is evidence for its own harness and for no other
	live := filepath.Join(root, "agy", attach1Pinned)
	if err := os.CopyFS(live, design); err != nil {
		t.Fatal(err)
	}
	path, manifest := filepath.Join(live, "manifest.json"), map[string]any{}
	content, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(content, &manifest)
	}
	if err != nil {
		t.Fatal(err)
	}
	manifest["version"], manifest["recorded"] = attach1Pinned, conformance.InstallListRecordedLive
	if content, err = json.Marshal(manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := conformance.CheckInstallList(root, []string{"agy"}); err != nil {
		t.Errorf("the reviewer refuses a list with its live session: %v", err)
	}
	if err := conformance.CheckInstallList(root, []string{"agy", "gemini"}); !errors.Is(err, conformance.ErrInstallListEvidence) || strings.Contains(err.Error(), "agy: ") {
		t.Errorf("one harness's session passed for another's: %v", err)
	}
}

// This tree's `ur` sets none of the three up, and the candidate's writes no project's files for them: it names the form
// Dana can run. Neither writes anything.
func (self *rec6World) requireAttach1Refusals(ctx context.Context, t testing.TB) {
	t.Helper()
	before, stock := self.Laptop.Files(t), self.Laptop.Running(nativeInst1Ur(t))
	for _, harness := range self.harness {
		for _, arguments := range [][]string{{"install", harness.name}, {"install", harness.name, "--project"}} {
			_, complaints, code := stock.Script(ctx, t, arguments...)
			if code == 0 || !strings.Contains(complaints, mcp.ErrHarnessUnreleased.Error()) || !strings.Contains(complaints, "nothing is written into its files") {
				t.Errorf("this release's ur %s exited %d and said %q", strings.Join(arguments, " "), code, complaints)
			}
		}
		words := self.Laptop.Terminal(ctx, t, "install", harness.name, "--project").Exit(1)
		if !strings.Contains(words, mcp.ErrHarnessProjectUnsupported.Error()) || !strings.Contains(words, "`ur install "+harness.name+"` without --project") {
			t.Errorf("ur install %s --project was refused with %q", harness.name, words)
		}
		self.Closing.Screens().SaysError("laptop", "ur install", mcp.ErrHarnessProjectUnsupported.Error(), "`ur install "+harness.name+"` without --project")
	}
	if changed := self.Laptop.Changed(t, before); len(changed) != 0 {
		t.Fatalf("the refused installs wrote %v", changed)
	}
}

// The harness sends an event of no session, and one before a call that carries an answer ur has no name for. Its hook
// lets neither through as a yes: the call it then makes waits for Dana's phone, where she declines it.
func (self *rec6World) loseAttach1Events(ctx context.Context, t testing.TB, window *rec6Window, origin *httptest.Server) {
	t.Helper()
	wire := window.harness.wire
	lost := window.Tell("", map[string]any{wire.session: "", "prompt": "Whose turn is this?"})
	if len(lost.Printed) != 0 || !strings.Contains(lost.Complaint, "did not take the event") {
		t.Errorf("%s's event of no session: printed %q and said %q", window.harness.name, lost.Printed, lost.Complaint)
	}

	address, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	name := attach1Socket(window.harness)
	args := map[string]any{"name": name, "local_port": port, "expires": time.Now().Add(self.settings.ListenDuration).Truncate(time.Second).UTC().Format(time.RFC3339)}
	fields := map[string]any{wire.tool: "mcp__ur__socket_listen", wire.input: args, wire.askMember: attach1Answer}
	if window.harness.name == "copilot" {
		// its arguments travel as text
		text, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		fields[wire.input] = string(text)
	}
	unknown := window.Tell("socket_listen", fields)
	for _, printed := range unknown.Printed {
		// it may still have the harness ask Dana, and says nothing else
		answer := map[string]any{}
		if err := json.Unmarshal([]byte(printed), &answer); err != nil || len(answer) != 1 || answer[wire.askMember] != wire.askValue {
			t.Errorf("%s's hook answered an answer it does not know with %q", window.harness.name, printed)
		}
	}
	if unknown.Complaint != "" {
		t.Errorf("%s's hook said %q of an answer it does not know", window.harness.name, unknown.Complaint)
	}

	asking := self.askingFile(window.harness, self.Laptop.Home.Home, &window.harness.user)
	reply, pending := window.Call("socket_listen", args), &rec6Listen{}
	window.data(reply, pending)
	if reply.Asked != asking || pending.Status != "approval_pending" || pending.ApprovalId == "" || pending.GrantId != "" || pending.Serving {
		t.Fatalf("%s asked by %q and its call reads %+v, want it held for Dana's phone", window.harness.name, reply.Asked, pending)
	}
	card := self.dana.decline(ctx, t, "phone", self.Phone.app, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "listen", Reads: []string{name, strconv.Itoa(port)}})
	if approvalId, err := sidecar.ParseId(pending.ApprovalId); err != nil || card.ApprovalId.String() != approvalId.String() {
		t.Fatalf("the phone's card is %s's, not the call's %s: %v", card.ApprovalId, pending.ApprovalId, err)
	}
	self.awaitDecided(ctx, t, window, pending.ApprovalId, sidecar.ApprovalStatusDenied)
}

// The harness sends its hooks one event by itself, the one before a call of tool or a prompt's where it names none, with
// fields in place of its own.
func (self *rec6Window) Tell(tool string, fields map[string]any) *rec6Reply {
	self.t.Helper()
	return self.move(&rec6Move{Op: rec6OpTell, Tool: tool, Args: fields})
}

// Tell, in the harness. A hook that finds something wrong stops nothing: a vendor's harness goes on.
func (self *rec6Session) tell(ctx context.Context, move *rec6Move, reply *rec6Reply) {
	event, tool := self.harness.wire.prompt, ""
	if move.Tool != "" {
		event, tool = self.harness.wire.before, "mcp__ur__"+move.Tool
	}
	printed, err := self.fire(ctx, event, tool, move.Args)
	if err != nil {
		reply.Complaint = err.Error()
	}
	for _, answer := range printed {
		if answer.Printed != "" {
			reply.Printed = append(reply.Printed, answer.Printed)
		}
	}
}

// The run of a session that lost events, once the phone reads it whole: its prompt and its calls, once each, the run
// tainted, and what it lost where the harness says that it ended.
func (self *rec6World) awaitAttach1Lost(ctx context.Context, t testing.TB, window *rec6Window) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.Settings.ArriveTimeout)
	defer cancel()
	calls := slices.Sorted(slices.Values(window.calls))
	var found *inst1Run
	var last error
	if err := s5Wait(waitCtx, func() (err error) {
		runs, err := self.runs(waitCtx)
		if waitCtx.Err() != nil {
			return last
		}
		defer func() { last = err }()
		if err != nil {
			return err
		}
		runs = slices.DeleteFunc(runs, func(run *inst1Run) bool { return !slices.Contains(run.SessionIds, window.sessionId) })
		if len(runs) != 1 {
			return fmt.Errorf("the session has %d runs", len(runs))
		}
		found = runs[0]
		told := slices.Sorted(slices.Values(slices.Concat(found.Tools, found.Observed)))
		if !slices.Equal(told, calls) || !slices.Equal(found.Prompts, window.prompts) || !slices.Equal(found.Harness, []string{window.harness.name}) {
			return fmt.Errorf("the phone reads %+v, not the calls %v", found, calls)
		}
		tainted, err := self.tainted(found)
		if err != nil {
			return err
		}
		if !tainted {
			return errors.New("the run is not tainted")
		}
		// Antigravity tells no end, so its coverage waits for the run to fall idle
		if window.harness.wire.end != nil && !slices.Contains(found.Gaps, sidecar.RecordCoverageGapHookFailure) {
			return fmt.Errorf("the run's coverage names the gaps %v", found.Gaps)
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s session %s that lost events did not reach the phone: %v", window.harness.name, window.sessionId, err)
	}
	self.sessions = append(self.sessions, found)
}

// Codex as PAR-12's desk records it.
var attach1Codex = &userPar12Harness{binary: "codex", client: "codex-mcp-client", version: "0.172.0", project: "atlas"}

// A live run proves one way to reach one release of a harness. At another release Dana's phone shows a stable way that
// was proven, or the end of the session's turn, and never a preview: that one is off until its own release has run.
func TestE2eUserAttach1Delivery(t *testing.T) {
	qualification := userParQualificationFor(t, "ATTACH-1", []string{"default"}, userPar12BeforeSessions)
	// the line follows what the close finds, and is withheld by any of it
	t.Cleanup(func() { qualification.report(t) })
	closing := newCaseClose(t, "ATTACH-1", nil)
	closing.leaveOut("the case reads the one session that starts its run, and the run's one answer", sidecartest.CaseCheckOnce)
	closing.leaveOut("the session's own plan pays for its task", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case follows the task on the asking phone to its end; ATTACH-9 reads such a task's signed entries", sidecartest.CaseCheckRecord)
	claude := userPar12Claude
	// each harness's hook path is the desk's to open, and claude's mod stays without its run
	sidecar.OpenAttachedReleaseForTest(t, userPar12Commit,
		sidecar.AttachedReleasePathForTest{Binary: claude.binary, Version: claude.version, Path: "channel"},
		sidecar.AttachedReleasePathForTest{Binary: attach1Codex.binary, Version: attach1Codex.version, Path: "app-server"},
		sidecar.AttachedReleasePathForTest{Binary: attach1Codex.binary, Version: attach1Codex.version, Path: "queue"})
	withUserPar12Harnesses(t, "dana-attach-1", &directComputeExtension{}, []*userPar12Harness{claude, attach1Codex}, func(ctx context.Context, t testing.TB, desk *userPar12Desk) {
		qualification.at(t, desk.world, userPar12BeforeSessions)
		every := map[string][]string{"claude": {"channel", "mod", "hook"}, "codex": {"app-server", "queue", "hook"}}
		for index, row := range []struct {
			harness *userPar12Harness
			version string
			// what the session has to take a run by, every way of its harness where empty
			paths []string
			// the one way the phone shows, "" where the session is offered to nobody
			shown string
		}{
			{harness: claude, version: claude.version, shown: "channel"},
			{harness: claude, version: claude.version, paths: []string{"mod"}},
			{harness: claude, version: "2.1.335", shown: "hook"},
			{harness: claude, version: "2.1.335", paths: []string{"channel", "mod"}},
			{harness: claude, version: "3.0.0"},
			{harness: attach1Codex, version: "0.172.1", shown: "queue"},
			{harness: attach1Codex, version: "0.172.1", paths: []string{"app-server", "hook"}, shown: "hook"},
			{harness: attach1Codex, version: "0.172.1", paths: []string{"app-server"}},
		} {
			paths := row.paths
			if len(paths) == 0 {
				paths = every[row.harness.binary]
			}
			what := fmt.Sprintf("%s %s with %v", row.harness.binary, row.version, paths)
			harness := *row.harness
			harness.version = row.version
			session := newUserPar12Session(t, desk.host, desk.laptop, 73+index, &harness)
			err := session.start(ctx, paths...)
			if row.shown == "" {
				if err == nil {
					t.Errorf("%s was taken as a session a run may reach", what)
				}
				if route, err := desk.host.Route(ctx, session.relay, session.name); err == nil {
					t.Errorf("%s is reached by %s", what, route.Path)
				}
				if offered := desk.attach1Paths(t); len(offered) != 0 {
					t.Errorf("the phone shows %v for %s", offered, what)
				}
				continue
			}
			if err != nil {
				t.Fatalf("open %s: %v", what, err)
			}
			desk.awaitAttach1Paths(ctx, t, what, row.shown)
			if row.harness == claude && row.shown == "hook" {
				// the end of its turn is where a run reaches the session
				const task, answer = "Say what changed in the notes.", "The index is new."
				run := desk.phone.start(ctx, t, map[string]any{"model": session.model, "task": task, "when_busy": string(sidecar.HarnessWhenBusyQueue)})
				desk.phone.awaitQueued(ctx, t, session, run, 1, userPar12Waits)
				session.work(ctx, t, run, task, answer)
				card := desk.phone.await(ctx, t, session, run, "the answer on the phone", userPar12Over)
				userAttach8Shows(t, desk, closing, "the finished task", answer)
				closing.Plant(closing.currentCapture(), "a task's answer", answer)
				if card.State != "finished" || card.Result != answer || !slices.Equal(session.started(), []string{run}) {
					t.Errorf("the run reads %+v, and the session's record started %v", card, session.started())
				}
			}
			if err := desk.host.CloseRelay(ctx, session.relay); err != nil {
				t.Fatalf("close %s: %v", what, err)
			}
			desk.awaitAttach1Paths(ctx, t, what+", closed")
		}
		closing.finish(ctx, t)
	})
}

// The way each open session the phone shows takes a run.
func (self *userPar12Desk) attach1Paths(t testing.TB) []string {
	t.Helper()
	raw, err := self.phone.runs.Offers()
	if err != nil {
		t.Fatalf("list the sessions the phone may use: %v", err)
	}
	offers := []*sidecar.AttachedModelChoice{}
	if err := json.Unmarshal([]byte(raw), &offers); err != nil {
		t.Fatalf("read the offers %s: %v", raw, err)
	}
	paths := []string{}
	for _, offer := range offers {
		if !offer.Closed {
			paths = append(paths, offer.Path)
		}
	}
	return paths
}

// Waits until the phone shows exactly these ways, one a session.
func (self *userPar12Desk) awaitAttach1Paths(ctx context.Context, t testing.TB, what string, paths ...string) {
	t.Helper()
	var shown []string
	defer func() {
		if t.Failed() {
			t.Logf("the phone last showed %v, not %v, for %s", shown, paths, what)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "what the phone shows of "+what, func(context.Context) (bool, error) {
		shown = self.attach1Paths(t)
		return slices.Equal(shown, paths), nil
	})
}
