//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// REC-6: every harness on Dana's laptop set up, recorded, asked and taken down the same way. The laptop, its terminal and
// the phone's reading of a run are user_inst_laptop_test.go's; the six recorded harnesses are
// user_record_harness_session_test.go's. The laptop's `ur` is stamped as a release that offers all six, since agy, gemini
// and copilot wait for a live conformance run in this tree's (QD-1589).
//
// A skill is a plain file outside the config seal, so an edited one alone taints nothing (QD-1643); a changed entry, hook
// or ask rule does.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What bounds a case of the six harnesses, and the releases its laptop runs.
type rec6Settings struct {
	// The whole case: six harnesses, each in several sessions.
	CaseTimeout time.Duration
	// How long an approved listen lasts, and how often a session asks whether it was approved.
	ListenDuration   time.Duration
	ApprovalInterval time.Duration
	// The release the laptop's `ur` is, and the one it is updated to.
	Release string
	Update  string
}

// Long enough for all six harnesses on a loaded machine.
func defaultRec6Settings() *rec6Settings {
	return &rec6Settings{CaseTimeout: 9 * time.Minute, ListenDuration: 20 * time.Minute, ApprovalInterval: time.Second, Release: "2026.4.2-1", Update: "2026.4.3-1"}
}

// Dana's laptop and phone, and the policy a listen needs her approval under.
type rec6World struct {
	*inst1World
	settings *rec6Settings
	harness  []*rec6Harness
	// Her at the phone.
	dana *casePerson
	// The names of the skills this release sets up.
	skills []string
	// Where the laptop's configuration is once its policy is in force.
	config uint64
}

// Dana's harnesses, each installed its usual way with settings of her own.
func rec6Installed() []*computetest.FakeHomeHarness {
	return []*computetest.FakeHomeHarness{
		{Name: "claude", Form: computetest.FakeHomeNative, Version: "2.1.40", Configured: true},
		{Name: "codex", Form: computetest.FakeHomeNpm, Version: "0.150.0", Configured: true},
		{Name: "grok", Form: computetest.FakeHomeNative, Configured: true},
		{Name: "agy", Form: computetest.FakeHomeNative, Version: "1.1.16", Configured: true},
		{Name: "gemini", Form: computetest.FakeHomeNpm, Version: "0.31.0", Configured: true},
		{Name: "copilot", Form: computetest.FakeHomeNpm, Version: "1.4.2", Configured: true},
	}
}

// A case on REC-6's laptop: which it is, its times, the harnesses its sessions run and the policy they ask under.
type rec6Case struct {
	Id        string
	Variant   string
	Settings  *rec6Settings
	Harnesses []*rec6Harness
	Policy    func(t testing.TB, harnesses []*rec6Harness) []byte
}

// Runs one of REC-6's cases on a laptop where these harnesses are installed.
func runRec6(t *testing.T, installed []*computetest.FakeHomeHarness, run func(ctx context.Context, t testing.TB, world *rec6World)) {
	t.Helper()
	runRec6Case(t, &rec6Case{Id: "REC-6", Variant: "recorded", Settings: defaultRec6Settings(), Harnesses: rec6Harnesses(), Policy: rec6Policy}, installed, run)
}

// Runs a case on a laptop where these harnesses are installed, its programs in place and the case's policy in force,
// and ends it with the shared close.
func runRec6Case(t *testing.T, about *rec6Case, installed []*computetest.FakeHomeHarness, run func(ctx context.Context, t testing.TB, world *rec6World)) {
	t.Helper()
	settings := about.Settings
	binary := rec6ReleaseUr(t, settings.Release)
	qualification := newUserVariantRun(t, about.Id, about.Variant)
	closing := newCaseClose(t, about.Id, nil)
	e2eTestEnv().Run(t, func(outer testing.TB) {
		t := &inst1Scope{TB: outer}
		defer t.close()
		world := &rec6World{inst1World: newInst1World(t.Context(), t, qualification, closing, &computetest.FakeHomeArgs{Harnesses: installed}, binary, rec6Phone),
			settings: settings, harness: about.Harnesses, dana: newCasePerson(closing, "dana", nil)}
		ctx, cancel := world.World.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		release := sidecar.DefaultSidecarSettings()
		release.Support.ServiceEnabled = false
		for _, skill := range sidecar.SkillSet(release) {
			world.skills = append(world.skills, skill.Name)
		}
		slices.Sort(world.skills)
		if slices.Contains(world.skills, sidecar.SupportSkillName) || !slices.Contains(world.skills, rec6EditedSkill) {
			t.Fatalf("the release sets up the skills %v: support is off and %s is not", world.skills, rec6EditedSkill)
		}
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for _, harness := range world.harness {
			if err := os.Symlink(executable, filepath.Join(world.Laptop.programs, harness.program)); err != nil && !errors.Is(err, os.ErrExist) {
				t.Fatal(err)
			}
		}
		world.config = world.savePolicy(ctx, t, about.Policy(t, world.harness))
		world.Laptop.AwaitConfig(ctx, t, world.config)
		run(ctx, t, world)
		world.Finish(ctx, t)
	})
	qualification.Complete()
}

// Dana's phone runs sockets, as the shipped app always does: it reads a listen's name by the network's own key before it
// offers her yes.
func rec6Phone(settings *userVariantSettings) {
	settings.PhoneComponents = append(settings.PhoneComponents, sdk.SidecarComponentSockets)
}

// The `ur` of a release that offers all six harnesses and whose support switch is off, so that one skill's feature is off:
// this tree's release has them all on (owner decision 1196).
func rec6ReleaseUr(t testing.TB, version string) string {
	t.Helper()
	names := []string{}
	for _, harness := range rec6Harnesses() {
		names = append(names, harness.name)
	}
	manifest, err := sidecar.InferReleaseManifest(sidecar.DefaultInferSettings())
	if err != nil {
		t.Fatal(err)
	}
	manifest.Support = false
	models, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if read, err := sidecar.ParseInferManifest(models, sidecar.DefaultInferSettings()); err != nil || read.Support {
		t.Fatalf("a release with support off has no such manifest: %v", err)
	}
	return inst1ReleaseUr(t, "agy, gemini and copilot need the ur of a release that offers them", &computetest.FakeReleaseUrArgs{Version: version, Models: models, Harnesses: names})
}

// The skill the case edits.
const rec6EditedSkill = "sidecar-git"

// The socket a harness's session asks to listen on.
func (self *rec6Harness) socket() string {
	return "rec6/" + self.name
}

// The starting policy with no standing listen, so each listen a session asks for waits for Dana.
func rec6Policy(t testing.TB, harnesses []*rec6Harness) []byte {
	t.Helper()
	const everything, requests = `"dst": ["*"], "allow": ["*"] }`, `"requests": [`
	implicit := string(sidecar.AclImplicitPolicySource())
	if strings.Count(implicit, everything) != 1 || strings.Count(implicit, requests) != 1 {
		t.Fatal("the starting policy has another shape")
	}
	names := []string{}
	for _, harness := range harnesses {
		names = append(names, strconv.Quote("sock:"+harness.socket()))
	}
	rule := `{ "src": ["autogroup:member"], "dst": [` + strings.Join(names, ", ") + `], "allow": ["listen"], "maxExpiry": "1h", "approver": ["autogroup:self"], "evidence": ["device"] },`
	named := `"dst": ["*"], "allow": ["dial", "route", "read", "write", "admin", "deposit", "send"] }`
	return []byte(strings.Replace(strings.Replace(implicit, everything, named, 1), requests, requests+"\n    "+rule, 1))
}

// One open session of a harness, as Dana has its window before her.
type rec6Window struct {
	t         testing.TB
	harness   *rec6Harness
	sessionId string
	prompts   []string
	calls     []string
	// What it told once it was open.
	opened *rec6Reply
	// Whether its run was open before its device could know a vault, nil where the device had one before the session.
	beforeVault func(run *inst1Run) bool

	command    *exec.Cmd
	input      io.WriteCloser
	replies    *json.Decoder
	complaints *userParSyncBuffer
	ended      bool
}

// Opens a harness in Dana's project.
func (self *rec6World) Open(ctx context.Context, t testing.TB, harness *rec6Harness, start rec6Start) *rec6Window {
	t.Helper()
	start.SessionId = server.NewId().String()
	text, err := json.Marshal(&start)
	if err != nil {
		t.Fatal(err)
	}
	windowCtx, cancel := context.WithCancel(ctx)
	command := exec.CommandContext(windowCtx, filepath.Join(self.Laptop.programs, harness.program))
	command.Env, command.Dir = append(slices.Clone(self.Laptop.env), rec6SessionEnv+"="+string(text)), self.Laptop.Project
	window := &rec6Window{t: t, harness: harness, sessionId: start.SessionId, command: command, complaints: &userParSyncBuffer{}}
	command.Stderr = window.complaints
	output, err := command.StdoutPipe()
	if err == nil {
		window.input, err = command.StdinPipe()
	}
	if err == nil {
		err = command.Start()
	}
	if err != nil {
		cancel()
		t.Fatalf("open %s: %v", harness.name, err)
	}
	window.replies = json.NewDecoder(output)
	t.Cleanup(func() {
		cancel()
		if !window.ended {
			// the session was left open by a case that failed
			command.Wait()
		}
	})
	window.opened = window.reply("open")
	return window
}

// The session's next answer. It fails the case where the harness could not do what was asked.
func (self *rec6Window) reply(what string) *rec6Reply {
	self.t.Helper()
	reply := &rec6Reply{}
	if err := self.replies.Decode(reply); err != nil || reply.Error != "" {
		self.t.Fatalf("%s in %s: %v %s\n%s", what, self.harness.name, err, reply.Error, self.complaints.String())
	}
	return reply
}

// Has the session make one move, and waits for its reply.
func (self *rec6Window) move(move *rec6Move) *rec6Reply {
	self.t.Helper()
	if err := json.NewEncoder(self.input).Encode(move); err != nil {
		self.t.Fatalf("%s in %s: %v\n%s", move.Op, self.harness.name, err, self.complaints.String())
	}
	return self.reply(move.Op + " " + move.Tool)
}

// Dana types a prompt, which her record has to hold.
func (self *rec6Window) Prompt(text string) {
	self.t.Helper()
	self.move(&rec6Move{Op: rec6OpPrompt, Text: text})
	self.prompts = append(self.prompts, text)
}

// The model calls one of ur's tools, and Dana says yes where the harness asks her.
func (self *rec6Window) Call(tool string, args map[string]any) *rec6Reply {
	self.t.Helper()
	reply := self.move(&rec6Move{Op: rec6OpCall, Tool: tool, Args: args, Allow: true})
	self.calls = append(self.calls, "ur/"+tool)
	return reply
}

// Call where ur may refuse an outward tool, which the reply then says. The record holds the ask of a refused one and no
// tool_call: its harness reports only the calls that went through, and ur's daemon only those a person's yes covered.
func (self *rec6Window) Try(tool string, args map[string]any) *rec6Reply {
	self.t.Helper()
	reply := self.move(&rec6Move{Op: rec6OpCall, Tool: tool, Args: args, Allow: true, MayRefuse: true})
	if reply.Refused == "" {
		self.calls = append(self.calls, "ur/"+tool)
	}
	return reply
}

// The model runs a command in Claude Code's own shell.
func (self *rec6Window) Shell(line string) {
	self.t.Helper()
	self.move(&rec6Move{Op: rec6OpShell, Text: line})
	self.calls = append(self.calls, "Bash")
}

// The data of a tool's answer.
func (self *rec6Window) data(reply *rec6Reply, out any) {
	self.t.Helper()
	var answer struct {
		Structured struct {
			Data json.RawMessage `json:"data"`
		} `json:"structuredContent"`
	}
	err := json.Unmarshal(reply.Result, &answer)
	if err == nil {
		err = json.Unmarshal(answer.Structured.Data, out)
	}
	if err != nil {
		self.t.Fatalf("%s reads ur's answer: %v: %s", self.harness.name, err, reply.Result)
	}
}

// Dana leaves the session.
func (self *rec6Window) End() {
	self.t.Helper()
	self.move(&rec6Move{Op: rec6OpEnd})
	self.ended = true
	if err := errors.Join(self.input.Close(), self.command.Wait()); err != nil {
		self.t.Fatalf("%s did not end: %v\n%s", self.harness.name, err, self.complaints.String())
	}
}

// Dana trusts ur's hooks in Codex's /hooks. Answers what Codex added to her settings for it.
func (self *rec6World) TrustHooks(ctx context.Context, t testing.TB) string {
	t.Helper()
	before := ""
	if body, err := os.ReadFile(self.Laptop.Path(".codex/config.toml")); err == nil {
		before = string(body)
	}
	window := self.Open(ctx, t, self.named(t, "codex"), rec6Start{Trusted: true, TrustHooks: true})
	if len(window.opened.Skipped) == 0 {
		t.Fatal("codex ran ur's hooks before Dana trusted them")
	}
	window.ended = true
	if err := errors.Join(window.input.Close(), window.command.Wait()); err != nil {
		t.Fatal(err)
	}
	added, ok := strings.CutPrefix(self.Laptop.Read(t, ".codex/config.toml"), before)
	if !ok || added == "" {
		t.Fatal("codex kept no trust of the hooks")
	}
	return added
}

// The recorded harness of that name.
func (self *rec6World) named(t testing.TB, name string) *rec6Harness {
	t.Helper()
	at := slices.IndexFunc(self.harness, func(harness *rec6Harness) bool { return harness.name == name })
	if at < 0 {
		t.Fatalf("no harness %q", name)
	}
	return self.harness[at]
}

// Whether an entry of the run is marked tainted on the phone.
func (self *rec6World) tainted(run *inst1Run) (bool, error) {
	record, err := self.Phone.app.Core().Record()
	if err != nil {
		return false, err
	}
	for _, entry := range record.Reader().Entries(self.VaultId) {
		if header := entry.Header.Header; bytes.Equal(header.GetRunId(), run.RunId.Bytes()) && header.GetTainted() {
			return true, nil
		}
	}
	return false, nil
}

// Whether the session started with the folder's open threads as context, after the release's own text on ur, which every
// session of Claude Code and Codex starts with and which taints nothing (DESIGN-COMPUTE §60.7a).
func (self *rec6Window) startedWithThreads() bool {
	return slices.ContainsFunc(self.opened.Printed, func(printed string) bool {
		answer := struct {
			Output struct {
				Context string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}{}
		return json.Unmarshal([]byte(printed), &answer) == nil && strings.TrimPrefix(answer.Output.Context, sidecar.SkillStandingText()) != ""
	})
}

// The one run of an ended session once the phone reads it whole: its harness, its prompts and each call once. A session
// that found its configuration changed is tainted by it and says so. One that started with the folder's open threads as
// context is tainted by that text, with no gap (DESIGN-COMPUTE §36.14). Any other is not.
func (self *rec6World) AwaitWindow(ctx context.Context, t testing.TB, window *rec6Window, changed bool) *inst1Run {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.Settings.ArriveTimeout)
	defer cancel()
	gaps := slices.Clone(window.harness.gaps)
	if len(window.calls) == 0 {
		// a session with no call has none without an id
		gaps = slices.DeleteFunc(gaps, func(gap string) bool { return gap == sidecar.RecordCoverageGapNoToolId })
	}
	if changed {
		gaps = append(gaps, inst1GapConfigChanged)
	}
	taints := changed || window.startedWithThreads()
	slices.Sort(gaps)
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
		if told := slices.Sorted(slices.Values(slices.Concat(found.Tools, found.Observed))); !slices.Equal(told, calls) ||
			!slices.Equal(found.Harness, []string{window.harness.name}) || !slices.Equal(found.Prompts, window.prompts) {
			return fmt.Errorf("the phone reads %+v, not one run of %s with the prompts %q and the calls %v", found, window.harness.name, window.prompts, calls)
		}
		tainted, err := self.tainted(found)
		if err != nil {
			return err
		}
		if window.harness.wire.end == nil && len(found.Covered) == 0 {
			// no hook tells ur the session ended, so its coverage waits for the run to fall idle
			if tainted != taints {
				return fmt.Errorf("the run is tainted %t, not %t: %+v", tainted, taints, found)
			}
			return nil
		}
		expected := gaps
		if window.beforeVault != nil && (window.beforeVault(found) || slices.Contains(found.Gaps, sidecar.RecordCoverageGapNoVault)) {
			expected = slices.Sorted(slices.Values(append(slices.Clone(gaps), sidecar.RecordCoverageGapNoVault)))
		}
		if !slices.Equal(found.Covered, []string{window.harness.name}) || !slices.Contains(found.Sources, sidecar.RecordCoverageSourceHooks) ||
			!slices.Equal(slices.Sorted(slices.Values(found.Gaps)), expected) {
			return fmt.Errorf("the phone reads the coverage of %+v, not the gaps %v", found, expected)
		}
		if taints && !tainted || !taints && len(expected) == 0 && tainted {
			return fmt.Errorf("the run is tainted %t with the gaps %v and the context %q", tainted, expected, window.opened.Printed)
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s session %s did not reach the phone whole: %v\n%s", window.harness.name, window.sessionId, err, self.recentCalls(userVariantLaptop))
	}
	self.sessions = append(self.sessions, found)
	return found
}

// Dana has a session of each harness open at once, prompts each, has act go through it, leaves them all, and reads each
// run on her phone.
func (self *rec6World) Round(ctx context.Context, t testing.TB, what string, harnesses []*rec6Harness, changed bool, act func(window *rec6Window)) {
	t.Helper()
	windows := []*rec6Window{}
	for _, harness := range harnesses {
		windows = append(windows, self.Open(ctx, t, harness, rec6Start{Trusted: true}))
	}
	for _, window := range windows {
		self.CheckWindow(t, window)
		window.Prompt(what + " " + self.Canary("prompt "+window.harness.name))
		act(window)
	}
	for _, window := range windows {
		window.End()
	}
	for _, window := range windows {
		self.AwaitWindow(ctx, t, window, changed)
	}
}

// Fails unless the open session has ur's server with its tools, each of ur's hooks its vendor sends an event to, and the
// release's skills alone, none of a feature that is off.
func (self *rec6World) CheckWindow(t testing.TB, window *rec6Window) {
	t.Helper()
	opened := window.opened
	if opened.Server == "" || len(opened.Skipped) != 0 || len(opened.Hooked) == 0 {
		t.Fatalf("%s opened with the server of %q and the hooks %v, leaving out %v", window.harness.name, opened.Server, opened.Hooked, opened.Skipped)
	}
	for _, tool := range []string{"evs_repos", "skill_read", "socket_listen", "approval_status"} {
		if !slices.Contains(opened.Tools, tool) {
			t.Errorf("%s has no tool %s of ur's", window.harness.name, tool)
		}
	}
	for _, skill := range self.skills {
		if opened.Skills[skill] == "" {
			t.Errorf("%s offers its model no skill %s", window.harness.name, skill)
		}
	}
	for skill := range opened.Skills {
		if !slices.Contains(self.skills, skill) {
			t.Errorf("%s offers its model the skill %s, which this release leaves off", window.harness.name, skill)
		}
	}
}

// The file whose rule or hook has the harness ask before an outward tool of ur's.
func (self *rec6World) askingFile(harness *rec6Harness, root string, files *rec6Files) string {
	if harness.name == "codex" {
		return filepath.Join(root, files.Servers[0])
	}
	return filepath.Join(root, files.Hooks[0])
}

// socket_listen's answer.
type rec6Listen struct {
	Status     string `json:"status"`
	ApprovalId string `json:"approval_id"`
	GrantId    string `json:"grant_id"`
	Serving    bool   `json:"serving"`
}

// The model asks to have the app at origin reached: the harness asks Dana at the laptop, her phone shows which name and
// port, and nothing listens until she says yes there. asking is the file that has the harness ask.
func (self *rec6World) Listen(ctx context.Context, t testing.TB, window *rec6Window, origin *httptest.Server, asking string) {
	t.Helper()
	address, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	name := window.harness.socket()
	args := map[string]any{"name": name, "local_port": port, "expires": time.Now().Add(self.settings.ListenDuration).Truncate(time.Second).UTC().Format(time.RFC3339)}
	listen := func() *rec6Listen {
		reply, out := window.Call("socket_listen", args), &rec6Listen{}
		if reply.Asked != asking {
			t.Errorf("%s asked before an outward tool by %q, not %s", window.harness.name, reply.Asked, asking)
		}
		window.data(reply, out)
		return out
	}

	// declined at the harness, the call never reaches ur
	if reply := window.move(&rec6Move{Op: rec6OpCall, Tool: "socket_listen", Args: args}); reply.Asked != asking || reply.Result != nil {
		t.Errorf("%s asked by %q and went on after Dana's no: %s", window.harness.name, reply.Asked, reply.Result)
	}
	pending := listen()
	if pending.Status != "approval_pending" || pending.ApprovalId == "" || pending.GrantId != "" || pending.Serving {
		t.Fatalf("%s listens before Dana's phone said yes: %+v", window.harness.name, pending)
	}
	card := self.dana.approve(ctx, t, "phone", self.Phone.app, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "listen", Reads: []string{name, strconv.Itoa(port)}})
	if approvalId, err := sidecar.ParseId(pending.ApprovalId); err != nil || card.ApprovalId.String() != approvalId.String() {
		t.Fatalf("the phone's card is %s's, not the call's %s: %v", card.ApprovalId, pending.ApprovalId, err)
	}
	self.awaitApproved(ctx, t, window, pending.ApprovalId)
	if serving := listen(); serving.Status != "listening" || serving.GrantId == "" || !serving.Serving {
		t.Fatalf("%s does not listen after Dana's yes: %+v", window.harness.name, serving)
	}
	self.statements = append(self.statements, [2]string{"grant_activate", "by laptop"})

	var ended struct {
		Status string `json:"status"`
	}
	window.data(window.Call("socket_unlisten", map[string]any{"name": name}), &ended)
	if ended.Status != "unlistened" {
		t.Errorf("%s still listens: %s", window.harness.name, ended.Status)
	}
}

// The model looks at its approval until the laptop has Dana's yes.
func (self *rec6World) awaitApproved(ctx context.Context, t testing.TB, window *rec6Window, approvalId string) {
	t.Helper()
	self.awaitDecided(ctx, t, window, approvalId, sidecar.ApprovalStatusApproved)
}

// The model looks at its approval until the laptop has the decision that Dana made.
func (self *rec6World) awaitDecided(ctx context.Context, t testing.TB, window *rec6Window, approvalId string, decided sidecar.ApprovalStatusState) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.Settings.ArriveTimeout)
	defer cancel()
	poll := time.NewTicker(self.settings.ApprovalInterval)
	defer poll.Stop()
	for {
		var status struct {
			Rows []struct {
				ApprovalId string `json:"approval_id"`
				State      string `json:"state"`
			} `json:"rows"`
		}
		reply := window.Call("approval_status", map[string]any{"approval": approvalId})
		if reply.Asked != "" {
			t.Fatalf("%s asked Dana before a read, by %s", window.harness.name, reply.Asked)
		}
		window.data(reply, &status)
		if len(status.Rows) == 1 && status.Rows[0].State == string(decided) {
			return
		}
		select {
		case <-poll.C:
		case <-waitCtx.Done():
			t.Fatalf("Dana's decision, %s, did not reach %s: %+v", decided, window.harness.name, status)
		}
	}
}

// An app on the laptop that a session asks to have reached.
func newRec6App(t testing.TB) *httptest.Server {
	t.Helper()
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "the parser's page") }))
	t.Cleanup(app.Close)
	return app
}

// The files that changed since before but the transcripts the recorded harnesses keep.
func (self *rec6World) changed(t testing.TB, before map[string]string) []string {
	t.Helper()
	return slices.DeleteFunc(self.Laptop.Changed(t, before), func(name string) bool { return strings.Contains(name, "/"+rec6SessionsFolder+"/") })
}

// The skill files an install writes below root for files, beside those held already has.
func (self *rec6World) skillFiles(files *rec6Files, root string, held map[string]string) []string {
	names := []string{}
	for _, folder := range files.Skills {
		for _, skill := range self.skills {
			if name := root + folder + "/" + skill + "/SKILL.md"; held[name] == "" {
				names = append(names, name)
			}
		}
	}
	return names
}

// Sets ur up in one harness of Dana's own, and fails unless it wrote that harness's files and no other.
func (self *rec6World) Install(ctx context.Context, t testing.TB, harness *rec6Harness) {
	t.Helper()
	held := self.Laptop.Files(t)
	shown := self.Laptop.Install(ctx, t, harness.name)
	expected := append(self.skillFiles(&harness.user, "", held), harness.user.config()...)
	slices.Sort(expected)
	if changed := self.changed(t, held); !slices.Equal(changed, expected) {
		t.Fatalf("ur install %s wrote %v, not %v", harness.name, changed, expected)
	}
	for _, name := range expected {
		if !strings.Contains(shown, self.Laptop.Path(name)) {
			t.Errorf("ur install %s did not show %s before it wrote it", harness.name, name)
		}
	}
	seal := self.Laptop.Seals(t)[harness.name]
	if seal == nil || !strings.Contains(shown, seal.ConfigSha256) || !slices.Equal(self.Laptop.SealedFiles(t, seal), harness.user.config()) {
		t.Fatalf("ur install %s sealed %+v and said %s", harness.name, seal, shown)
	}
}

// The files of a round trip: their bytes before ur was installed.
func (self *rec6World) read(t testing.TB) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, harness := range self.harness {
		for _, name := range harness.user.config() {
			body, err := os.ReadFile(self.Laptop.Path(name))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			files[name] = string(body)
		}
	}
	return files
}

// Takes ur out of one harness and fails unless its files are as they were, a file ur made gone.
func (self *rec6World) Uninstall(ctx context.Context, t testing.TB, harness *rec6Harness, original map[string]string) string {
	t.Helper()
	terminal := self.Laptop.Terminal(ctx, t, "uninstall", harness.name)
	shown := terminal.Shown("[y/N] ")
	terminal.Answer("y")
	shown += terminal.Exit(0)
	held := self.read(t)
	for _, name := range harness.user.config() {
		before, existed := original[name]
		after, exists := held[name]
		if existed != exists || before != after {
			t.Errorf("ur uninstall %s left %s with %q, not %q (there %t, before %t)", harness.name, name, after, before, exists, existed)
		}
	}
	if self.Laptop.Seals(t)[harness.name] != nil {
		t.Errorf("%s is still sealed", harness.name)
	}
	return shown
}

// What each harness's installed configuration is changed to: Claude Code's ask rule taken away, a tool Codex no longer
// asks before, a hook of Grok Build's and one of Antigravity's moved off its event, Gemini CLI's entry trusted, and
// Copilot CLI's narrowed.
var rec6Edits = map[string]struct{ file, old, new string }{
	"claude":  {file: ".claude/settings.json", old: `"mcp__ur__socket_listen"`, new: `"mcp__ur__nothing"`},
	"codex":   {file: ".codex/config.toml", old: `approval_mode = "prompt"`, new: `approval_mode = "approve"`},
	"grok":    {file: ".cursor/hooks.json", old: `"afterShellExecution"`, new: `"afterShellExecutionOff"`},
	"agy":     {file: ".gemini/config/hooks.json", old: `"PostInvocation"`, new: `"PostInvocationOff"`},
	"gemini":  {file: ".gemini/settings.json", old: `"args": [`, new: `"trust": true, "args": [`},
	"copilot": {file: ".copilot/mcp-config.json", old: `"*"`, new: `"evs_repos"`},
}

// The six harnesses of one laptop, each installed, used, asked, changed, updated and uninstalled.
func TestE2eUserRec6(t *testing.T) {
	update := rec6ReleaseUr(t, defaultRec6Settings().Update)
	runRec6(t, rec6Installed(), func(ctx context.Context, t testing.TB, world *rec6World) {
		laptop := world.Laptop
		before, original := laptop.Files(t), world.read(t)

		// `ur install <binary>` for each, and a session in each
		for _, harness := range world.harness {
			world.Install(ctx, t, harness)
		}
		original[".codex/config.toml"] += world.TrustHooks(ctx, t)
		installed, app := laptop.Files(t), newRec6App(t)
		disturbed := world.Disturb(t)
		texts := map[string]string{}
		world.Round(ctx, t, "Split the parser", world.harness, false, func(window *rec6Window) {
			if reply := window.Call("evs_repos", nil); reply.Asked != "" {
				t.Errorf("%s asked Dana before a read, by %s", window.harness.name, reply.Asked)
			}
			var skill struct {
				Name string `json:"name"`
				Text string `json:"text"`
			}
			window.data(window.Call("skill_read", map[string]any{"name": rec6EditedSkill}), &skill)
			if skill.Name != rec6EditedSkill || skill.Text == "" || !strings.HasSuffix(strings.TrimSpace(window.opened.Skills[rec6EditedSkill]), strings.TrimSpace(skill.Text)) {
				t.Errorf("%s reads another text of %s from ur than from its folder", window.harness.name, rec6EditedSkill)
			}
			texts[window.harness.name] = window.opened.Skills[rec6EditedSkill]
			world.Listen(ctx, t, window, app, world.askingFile(window.harness, laptop.Home.Home, &window.harness.user))
		})
		disturbed()
		for _, harness := range world.harness {
			if texts[harness.name] != texts["claude"] {
				t.Errorf("%s reads another %s than claude", harness.name, rec6EditedSkill)
			}
		}
		if changed := world.changed(t, installed); len(changed) != 0 {
			t.Errorf("the sessions changed %v", changed)
		}

		// a changed ask rule, entry or hook taints the harness's next run, and no run once it is put back
		held := world.read(t)
		for _, harness := range world.harness {
			edit := rec6Edits[harness.name]
			if !strings.Contains(held[edit.file], edit.old) {
				t.Fatalf("%s holds no %s: %s", edit.file, edit.old, held[edit.file])
			}
			laptop.Write(t, edit.file, strings.Replace(held[edit.file], edit.old, edit.new, 1))
			laptop.CheckConfig(ctx, t, harness.name, true)
		}
		world.Round(ctx, t, "Name the parser's cases", world.harness, true, func(window *rec6Window) { window.Call("evs_repos", nil) })
		for _, harness := range world.harness {
			file := rec6Edits[harness.name].file
			laptop.Write(t, file, held[file])
			laptop.CheckConfig(ctx, t, harness.name, false)
		}

		// an edited skill taints nothing: `ur status` names it, and no release writes over it
		edited := ".claude/skills/" + rec6EditedSkill + "/SKILL.md"
		laptop.Write(t, edited, laptop.Read(t, edited)+"\nWe squash before a merge.\n")
		changed := laptop.Files(t)
		laptop.Stop()
		if err := os.Rename(update, laptop.binary); err != nil {
			t.Fatal(err)
		}
		laptop.profile.version = inst1Version(ctx, t, laptop.binary)
		laptop.Start(ctx, t)
		laptop.AwaitConfig(ctx, t, world.config)
		if output, _, _ := laptop.Script(ctx, t, "--version"); !strings.Contains(output, computetest.FakeReleaseBinaryVersion(world.settings.Update)) {
			t.Fatalf("the laptop's ur is %q after its update", output)
		}
		world.Round(ctx, t, "Time the parser", world.harness, false, func(window *rec6Window) { window.Call("evs_repos", nil) })
		if changed := world.changed(t, changed); len(changed) != 0 {
			t.Errorf("the updated ur changed %v", changed)
		}
		output, _, _ := laptop.Script(ctx, t, "status")
		count := strconv.Itoa(len(world.skills))
		for _, line := range []string{
			"skills:     claude in your own files, " + strconv.Itoa(len(world.skills)-1) + " installed (",
			", differs from this release (" + rec6EditedSkill + ")",
			"skills:     codex in your own files, " + count + " installed (",
			"skills:     grok in your own files, " + count + " installed (",
			"skills:     agy in your own files at ~/.agents/skills, " + count + " installed (",
			"skills:     agy in your own files at ~/.gemini/config/skills, " + count + " installed (",
			"skills:     gemini in your own files, " + count + " installed (",
			"skills:     copilot in your own files, " + count + " installed (",
		} {
			if !strings.Contains(output, line) {
				t.Errorf("ur status does not say %q:\n%s", line, output)
			}
		}
		if strings.Contains(output, sidecar.SupportSkillName) {
			t.Errorf("ur status names a skill that is off:\n%s", output)
		}

		// `ur uninstall <binary>` puts each file back as it was, the shared skills with the last harness that reads them
		for index, harness := range world.harness {
			shown := world.Uninstall(ctx, t, harness, original)
			if kept := strings.Contains(shown, "keeping edited skill "+strconv.Quote(laptop.Path(edited))); kept != (harness.name == "claude") {
				t.Errorf("ur uninstall %s named the edited skill %t: %s", harness.name, kept, shown)
			}
			_, err := os.Lstat(laptop.Path(".agents/skills/" + rec6EditedSkill + "/SKILL.md"))
			if gone := errors.Is(err, os.ErrNotExist); gone != (index == len(world.harness)-1) {
				t.Errorf("after ur uninstall %s the shared skill is gone %t: %v", harness.name, gone, err)
			}
		}
		if left := world.changed(t, before); !slices.Equal(left, []string{edited, ".codex/config.toml"}) || laptop.Read(t, ".codex/config.toml") != original[".codex/config.toml"] {
			t.Errorf("after the uninstalls %v differ from before the installs", left)
		}
		// what is left tells ur nothing
		for _, harness := range world.harness {
			window := world.Open(ctx, t, harness, rec6Start{Trusted: true})
			if window.opened.Server != "" || len(window.opened.Hooked)+len(window.opened.Skipped) != 0 {
				t.Errorf("%s still has ur's %q and the hooks %v", harness.name, window.opened.Server, window.opened.Hooked)
			}
			window.Prompt("Close the parser's window")
			window.End()
		}
	})
}

// `ur install --project` writes a repository's files for the three harnesses that have such a form, whose sessions there
// record and ask as Dana's own do; the other three are refused with nothing written.
func TestE2eUserRec6Project(t *testing.T) {
	runRec6(t, rec6Installed(), func(ctx context.Context, t testing.TB, world *rec6World) {
		laptop := world.Laptop
		folder, err := filepath.Rel(laptop.Home.Home, laptop.Project)
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.ToSlash(folder) + "/"
		laptop.Write(t, root+"README.md", "# Parser\n")
		laptop.Write(t, root+".mcp.json", "{\n  \"mcpServers\": {\n    \"tickets\": {\"command\": \"tickets-mcp\"}\n  }\n}\n")
		laptop.Write(t, root+".claude/settings.json", "{\n    \"permissions\": { \"allow\": [\"Bash(make test)\"] }\n}\n")
		inst12Git(ctx, t, laptop.Project, "init", "--quiet")
		inst12Git(ctx, t, laptop.Project, "add", "--all")
		inst12Git(ctx, t, laptop.Project, "commit", "--quiet", "--message", "Start the parser")
		start := strings.TrimSpace(inst12Git(ctx, t, laptop.Project, "rev-parse", "HEAD"))

		var committed []*rec6Harness
		for _, harness := range world.harness {
			held := laptop.Files(t)
			terminal := laptop.Terminal(ctx, t, "install", harness.name, "--project")
			if harness.project == nil {
				if words := terminal.Exit(1); !strings.Contains(words, "`ur install "+harness.name+"` without --project") {
					t.Errorf("ur install %s --project was refused with %q", harness.name, words)
				}
				if changed := laptop.Changed(t, held); len(changed) != 0 {
					t.Errorf("the refused ur install %s --project wrote %v", harness.name, changed)
				}
				continue
			}
			shown := terminal.Shown("[y/N] ")
			terminal.Answer("y")
			shown += terminal.Exit(0)
			expected := world.skillFiles(harness.project, root, held)
			for _, name := range harness.project.config() {
				expected = append(expected, root+name)
			}
			if held[root+".ur"] == "" {
				// the network this project's harnesses work in
				expected = append(expected, root+".ur")
			}
			slices.Sort(expected)
			if changed := laptop.Changed(t, held); !slices.Equal(changed, expected) {
				t.Fatalf("ur install %s --project wrote %v, not %v", harness.name, changed, expected)
			}
			if trust := map[string]string{"claude": "claude: approve ur's server in .mcp.json", "codex": "codex: open codex and trust ur's hooks in /hooks",
				"grok": "grok: trust this project's hooks"}[harness.name]; !strings.Contains(shown, trust) {
				t.Errorf("ur install %s --project did not say %q: %s", harness.name, trust, shown)
			}
			committed = append(committed, harness)
		}
		inst12Git(ctx, t, laptop.Project, "add", "--all")
		inst12Git(ctx, t, laptop.Project, "commit", "--quiet", "--message", "Record the parser's sessions")
		world.TrustHooks(ctx, t)

		app := newRec6App(t)
		disturbed := world.Disturb(t)
		world.Round(ctx, t, "Split the parser", committed, false, func(window *rec6Window) {
			if server := filepath.Join(laptop.Project, window.harness.project.Servers[0]); window.opened.Server != server {
				t.Errorf("%s took ur's server from %s, not %s", window.harness.name, window.opened.Server, server)
			}
			window.Call("evs_repos", nil)
			world.Listen(ctx, t, window, app, world.askingFile(window.harness, laptop.Project, window.harness.project))
		})
		disturbed()
		if status := inst12Git(ctx, t, laptop.Project, "status", "--porcelain"); status != "" {
			t.Errorf("the sessions changed the repository:\n%s", status)
		}

		// the committed files changed under one harness: its next run alone is tainted
		grok := world.named(t, "grok")
		hooks := root + grok.project.Hooks[0]
		held := laptop.Read(t, hooks)
		laptop.Write(t, hooks, strings.Replace(held, rec6Edits["grok"].old, rec6Edits["grok"].new, 1))
		world.Round(ctx, t, "Name the parser's cases", []*rec6Harness{grok}, true, func(window *rec6Window) { window.Call("evs_repos", nil) })
		laptop.Write(t, hooks, held)
		world.Round(ctx, t, "Time the parser", []*rec6Harness{world.named(t, "claude")}, false, func(window *rec6Window) { window.Call("evs_repos", nil) })

		for _, harness := range committed {
			terminal := laptop.Terminal(ctx, t, "uninstall", harness.name, "--project")
			terminal.Await("[y/N] ")
			terminal.Answer("y")
			if words, removed := terminal.Exit(0), "removed ur's "+mcp.HarnessDisplayName(harness.name)+" project install"; !strings.Contains(words, removed) {
				t.Errorf("ur uninstall %s --project said %q", harness.name, words)
			}
		}
		// the project's network stays named; every other file is the first commit's
		inst12Git(ctx, t, laptop.Project, "add", "--all")
		if left := strings.TrimSpace(inst12Git(ctx, t, laptop.Project, "diff", "--cached", "--name-only", start)); left != ".ur" {
			t.Errorf("after the uninstalls %q differ from the commit before the installs", left)
		}
	})
}

// Dana's own settings in every file ur writes, as she typed them, by their paths below the home. Each has a server or a
// hook of hers; Claude Code's has an entry of ur's she typed from memory.
func rec6ByHand() map[string]string {
	return map[string]string{
		".claude.json":                    "{\n\t\"numStartups\": 41,\n\t\"mcpServers\": {\"tickets\": {\"command\": \"/opt/tickets/bin/serve\"}, \"ur\": {\"command\": \"ur\", \"args\": [\"mcp\"]}},\n\t\"projects\": {}\n}",
		".claude/settings.json":           "{ \"permissions\": {\"allow\": [\"Read\"], \"ask\": [\"Bash(git push:*)\"]},\n  \"hooks\": {\"Stop\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"true\"}]}]} }\n",
		".codex/config.toml":              inst1CodexSettings("Dana's own"),
		".codex/hooks.json":               "{\"hooks\": {\"Stop\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"true\"}]}]}}\n",
		".cursor/mcp.json":                "{\n    \"mcpServers\": {\n        \"tickets\": { \"command\": \"/opt/tickets/bin/serve\", \"args\": [] }\n    }\n}\n",
		".cursor/hooks.json":              "{\"version\": 1, \"hooks\": {\"stop\": [{\"command\": \"true\"}]}}\n",
		".gemini/config/mcp_config.json":  "{\"mcpServers\": {}}",
		".gemini/config/hooks.json":       "{\n  \"hooks\": {\n    \"Stop\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"true\"}]}]\n  }\n}\n",
		".gemini/settings.json":           "{\n  \"theme\": \"Default\",\n  \"mcpServers\": {\"tickets\": {\"command\": \"/opt/tickets/bin/serve\"}},\n  \"hooks\": {\"AfterAgent\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"true\"}]}]}\n}\n",
		".copilot/mcp-config.json":        "{\r\n  \"mcpServers\": {\r\n    \"tickets\": {\"command\": \"/opt/tickets/bin/serve\", \"tools\": [\"*\"]}\r\n  }\r\n}\r\n",
		".agents/skills/release/SKILL.md": "---\nname: release\ndescription: How we cut a release.\n---\nTag it, then announce it.\n",
	}
}

// Every harness is configured by hand already: ur writes beside what is there, in the file as Dana typed it, and takes
// out its own alone. The entry of ur's she had typed is replaced where she sees it, which no uninstall undoes, so ur
// says so and changes nothing there (QD-1810).
func TestE2eUserRec6ConfiguredByHand(t *testing.T) {
	runRec6(t, rec6Installed(), func(ctx context.Context, t testing.TB, world *rec6World) {
		laptop := world.Laptop
		for name, body := range rec6ByHand() {
			laptop.Write(t, name, body)
		}
		before, original := laptop.Files(t), world.read(t)
		shown := laptop.Install(ctx, t, "claude")
		if !slices.ContainsFunc(strings.Split(shown, "\n"), func(line string) bool {
			return strings.HasPrefix(line, "-") && strings.Contains(line, `"ur": {"command": "ur"`)
		}) {
			t.Errorf("the preview does not show the entry it replaces: %s", shown)
		}
		for _, harness := range world.harness[1:] {
			world.Install(ctx, t, harness)
		}
		original[".codex/config.toml"] += world.TrustHooks(ctx, t)

		world.skills = append(world.skills, "release")
		disturbed := world.Disturb(t)
		claude, others := world.harness[0], world.harness[1:]
		world.Round(ctx, t, "Split the parser", others, false, func(window *rec6Window) { window.Call("evs_repos", nil) })
		world.skills = slices.DeleteFunc(world.skills, func(name string) bool { return name == "release" })
		world.Round(ctx, t, "Split the parser", []*rec6Harness{claude}, false, func(window *rec6Window) { window.Call("evs_repos", nil) })
		disturbed()

		// no uninstall can tell the entry it replaced, so ur takes nothing out of any of them
		installed := laptop.Files(t)
		_, complaints, code := laptop.Script(ctx, t, "uninstall", "--all", "--yes")
		if code == 0 || !strings.Contains(complaints, "nothing changed") || !strings.Contains(complaints, laptop.Path(".claude.json")) {
			t.Errorf("ur uninstall --all exited %d and said %q", code, complaints)
		}
		if changed := world.changed(t, installed); len(changed) != 0 || len(laptop.Seals(t)) != len(world.harness) {
			t.Fatalf("the refused uninstall changed %v and left %d seals", changed, len(laptop.Seals(t)))
		}
		for _, harness := range others {
			world.Uninstall(ctx, t, harness, original)
		}
		if left := world.changed(t, before); slices.ContainsFunc(left, func(name string) bool {
			return name != ".codex/config.toml" && !slices.Contains(claude.user.config(), name) && !strings.HasPrefix(name, ".claude/skills/")
		}) {
			t.Errorf("after the uninstalls %v differ from before the installs", left)
		}
	})
}

// Two versions of Claude Code and of Codex are installed: `ur install` sets each up once, naming both programs, and a
// session of either version records.
func TestE2eUserRec6TwoVersions(t *testing.T) {
	installed := []*computetest.FakeHomeHarness{
		{Name: "claude", Form: computetest.FakeHomeNative, Version: "2.1.40", Configured: true},
		{Name: "claude", Form: computetest.FakeHomeNpm, Version: "1.0.128"},
		{Name: "codex", Form: computetest.FakeHomeNpm, Version: "0.150.0", Configured: true},
		{Name: "codex", Form: computetest.FakeHomeOnPath, Version: "0.139.0"},
	}
	runRec6(t, installed, func(ctx context.Context, t testing.TB, world *rec6World) {
		laptop := world.Laptop
		before, original := laptop.Files(t), world.read(t)
		terminal := laptop.Terminal(ctx, t, "install")
		rows := terminal.AwaitChecklist("claude", "codex")
		if len(rows) != 2 || !strings.Contains(rows[0].Label, "/claude, also at ") || !strings.Contains(rows[1].Label, "/codex, also at ") {
			t.Fatalf("the checklist shows %+v, not each harness once with both its programs", rows)
		}
		terminal.Press(inst1KeyEnter)
		terminal.Await("[y/N] ")
		terminal.Answer("y")
		terminal.Exit(0)
		laptop.CheckSealed(t, "claude", "codex")
		original[".codex/config.toml"] += world.TrustHooks(ctx, t)

		disturbed := world.Disturb(t)
		windows := []*rec6Window{}
		for _, version := range []struct{ harness, version string }{{"claude", "2.1.40"}, {"claude", "1.0.128"}, {"codex", "0.150.0"}, {"codex", "0.139.0"}} {
			window := world.Open(ctx, t, world.named(t, version.harness), rec6Start{Trusted: true, Version: version.version})
			world.CheckWindow(t, window)
			window.Prompt("Split the parser " + world.Canary("prompt "+version.harness+" "+version.version))
			window.Call("evs_repos", nil)
			windows = append(windows, window)
		}
		for _, window := range windows {
			window.End()
		}
		for _, window := range windows {
			world.AwaitWindow(ctx, t, window, false)
		}
		disturbed()
		for _, name := range []string{"claude", "codex"} {
			world.Uninstall(ctx, t, world.named(t, name), original)
		}
		if left := world.changed(t, before); !slices.Equal(left, []string{".codex/config.toml"}) {
			t.Errorf("after the uninstalls %v differ from before the installs", left)
		}
	})
}

// Dana has not trusted the folder: a harness runs none of the project's hooks and no server of its files there, so the
// session tells ur nothing, and Gemini CLI connects no server at all. Once she trusts it, the same files record.
func TestE2eUserRec6UntrustedFolder(t *testing.T) {
	runRec6(t, rec6Installed(), func(ctx context.Context, t testing.TB, world *rec6World) {
		laptop := world.Laptop
		var committed []*rec6Harness
		for _, harness := range world.harness {
			if harness.project == nil {
				continue
			}
			terminal := laptop.Terminal(ctx, t, "install", harness.name, "--project")
			terminal.Await("[y/N] ")
			terminal.Answer("y")
			terminal.Exit(0)
			committed = append(committed, harness)
		}
		for _, harness := range committed {
			window := world.Open(ctx, t, harness, rec6Start{})
			if opened := window.opened; opened.Server != "" || len(opened.Hooked)+len(opened.Skipped)+len(opened.Skills) != 0 {
				t.Errorf("%s took ur's server from %q and the hooks %v in a folder Dana has not trusted", harness.name, opened.Server, opened.Hooked)
			}
			// no run of it reaches her record, which the case's end holds to the sessions below
			window.Prompt("Look at the parser")
			window.End()
		}
		gemini := world.named(t, "gemini")
		if shown := laptop.Install(ctx, t, gemini.name); !strings.Contains(shown, "trust the folder you work in for ur's tools to load there") {
			t.Errorf("ur install gemini does not say a folder must be trusted: %s", shown)
		}
		disturbed := world.Disturb(t)
		window := world.Open(ctx, t, gemini, rec6Start{})
		if window.opened.Server != "" || len(window.opened.Hooked) == 0 {
			t.Errorf("gemini connected %q with the hooks %v in a folder Dana has not trusted", window.opened.Server, window.opened.Hooked)
		}
		window.Prompt("Look at the parser " + world.Canary("prompt untrusted gemini"))
		window.End()
		world.AwaitWindow(ctx, t, window, false)

		world.TrustHooks(ctx, t)
		world.Round(ctx, t, "Split the parser", append(committed, gemini), false, func(window *rec6Window) { window.Call("evs_repos", nil) })
		disturbed()
	})
}
