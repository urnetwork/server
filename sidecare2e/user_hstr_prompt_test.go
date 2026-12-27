//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-15: what the release says to a model. The release's own audit reads its source files whole, prompts, reminders,
// tool descriptions and skills. Beside it stand the texts as agents really get them: on the bench's host for each
// strength and profile, and on Sam's laptop with their own instructions beside the prompt.
//
//	prompt    a weak agent's system text is the prompt, a blank line and the skill's core, whose head names it
//	outside   the core, a person's standing instructions behind it, and a program's, which open the first message
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	hstr15Release = "fixture-release-r1"
	hstr15Words   = 300
	// where the skill's core begins behind the weak prompt
	hstr15Core = "\n\n---\nname: sidecar\n"
	// the source both prompts are in, with the end of the weak one and the start of the strong one's paragraph
	hstr15PromptFile  = "harness_strength_prompt.go"
	hstr15WeakEnd     = "and say what you produced and where.`"
	hstr15StrongStart = "const harnessStrongLimits = `"
)

// Each emphasis word and re-check phrase of the release's list, as a prompt might have it.
var hstr15Phrases = []string{"IMPORTANT", "MUST", "Think harder", "be thorough", "Take care", "check again", "Check your work again", "show your reasoning",
	"write out your reasoning", "explain your reasoning", "reveal your reasoning"}

// What an agent of one strength is given: its system text without the salt line, what opens its conversation, and its
// tools.
type hstr15Rendered struct {
	system  string
	opening string
	tools   []*sidecar.InferTool
}

// The sidecar skill's core, as a device's Harness renders it.
type hstr15Skill struct{ par16Skill }

// The profile's rendering.
func (hstr15Skill) Text(profile sidecar.HarnessProfile) (string, error) {
	named, err := sidecar.SkillProfileForHarness(profile, false)
	if err != nil {
		return "", err
	}
	return sidecar.SkillText(named)
}

// The bench's host over one weak and one strong model, whose first request the renderings are read from.
type hstr15Host struct {
	*par16Host
	request *sidecar.InferRequest
}

// Opens it for profile, with a window every strong tool fits.
func openHstr15Host(t testing.TB, ctx context.Context, profile harnessbench.Profile) *hstr15Host {
	t.Helper()
	models := []*sidecar.InferManifestModel{}
	for _, strength := range []sidecar.HarnessStrength{sidecar.HarnessStrengthWeak, sidecar.HarnessStrengthStrong} {
		model := computetest.ScriptedManifestModel(string(strength))
		model.HarnessStrength, model.Measured, model.MeasuredOn, model.ContextWindow = strength, true, "2026-12-21", 200_000
		models = append(models, model)
	}
	host := &hstr15Host{}
	host.par16Host = newPar16HostWith(t, ctx, par16Strong, profile, &par16Container{}, func(bench *par16Host, args *sidecar.HarnessArgs) {
		// the release's own core and tools: the bench's two stand-ins are no part of it
		args.Skill = hstr15Skill{}
		delete(args.Tools, par16SendTool)
		delete(args.Tools, par16BuildTool)
		args.Settings.SmallToolNames = sidecar.DefaultHarnessSettings().SmallToolNames
		threads, err := sidecar.NewThreadStore(bench.writer, sidecar.DefaultThreadSettings(), sidecar.RealClock{})
		if err != nil {
			t.Fatal(err)
		}
		args.Threads = threads
	}, models[0], models[1])
	host.worker = func(ctx context.Context, request *sidecar.InferRequest, open sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error) {
		host.request = request
		if err := host.model.Script(parSays("Ready.")); err != nil {
			return nil, err
		}
		return open(ctx, request)
	}
	return host
}

// Runs one agent of strength, given instructions as a program gives them, and returns what its model was sent.
func (self *hstr15Host) render(ctx context.Context, strength sidecar.HarnessStrength, instructions string) *hstr15Rendered {
	t := self.t
	t.Helper()
	self.request = nil
	agent, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("reader-%d", self.trials), Model: "local-" + string(strength) + "-off",
		Hedge: sidecar.HarnessHedgeOff, Instructions: instructions})
	if err != nil {
		t.Fatalf("open the %s agent: %v", strength, err)
	}
	defer agent.Close()
	self.trials++
	if err := agent.Prompt(ctx, "Say you are ready.", nil); err != nil {
		t.Fatal(err)
	}
	stuck := time.NewTimer(par16TrialLimit)
	defer stuck.Stop()
	for settled := false; !settled; {
		select {
		case event := <-self.events:
			settled = event.Agent == agent.Id().String() && event.Type == sidecar.HarnessEventAgentSettled
		case <-stuck.C:
			t.Fatalf("the %s agent did not settle", strength)
		}
	}
	if self.request == nil {
		t.Fatalf("the %s agent asked its model nothing", strength)
	}
	return renderedHstr15(t, self.request)
}

// What request holds before the model's first word.
func renderedHstr15(t testing.TB, request *sidecar.InferRequest) *hstr15Rendered {
	t.Helper()
	if request.Messages[0].Role != sidecar.InferRoleSystem {
		t.Fatalf("the request opens with a %s message", request.Messages[0].Role)
	}
	salt, system := sidecar.InferCacheSaltCut(request.Messages[0].Text())
	if salt == "" {
		t.Error("the system text has no salt line")
	}
	rendered := &hstr15Rendered{system: system, tools: request.Tools}
	for _, message := range request.Messages[1:] {
		rendered.opening += message.Text() + "\n"
	}
	return rendered
}

// Both strengths on profile.
func renderHstr15(t testing.TB, ctx context.Context, profile harnessbench.Profile) map[sidecar.HarnessStrength]*hstr15Rendered {
	t.Helper()
	host := openHstr15Host(t, ctx, profile)
	defer host.harness.Close()
	rendered := map[sidecar.HarnessStrength]*hstr15Rendered{}
	for _, strength := range []sidecar.HarnessStrength{sidecar.HarnessStrengthWeak, sidecar.HarnessStrengthStrong} {
		rendered[strength] = host.render(ctx, strength, "")
	}
	return rendered
}

// The weak prompt of a system text, without the core and what follows it.
func (self *hstr15Rendered) prompt(t testing.TB) string {
	t.Helper()
	prompt, _, found := strings.Cut(self.system, hstr15Core)
	if !found {
		t.Fatalf("the weak system text has no skill core behind a prompt:\n%s", self.system)
	}
	return prompt
}

// Every text of it is free of the release's list.
func (self *hstr15Rendered) scan(t testing.TB, name string) {
	t.Helper()
	texts := map[string]string{"its system text": self.system}
	for _, tool := range self.tools {
		texts[tool.Name] = tool.Description + "\n" + string(tool.Schema)
	}
	for part, text := range texts {
		for _, finding := range harnessbench.ScanModelText(part, text) {
			t.Errorf("%s has in %s an %s", name, finding.Source, finding.Note)
		}
	}
}

// The release's source folder.
func hstr15Source(t testing.TB) fs.FS {
	t.Helper()
	locate := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	located, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the release's source: %v", err)
	}
	directory := strings.TrimSpace(string(located))
	if _, err := os.Stat(filepath.Join(directory, hstr15PromptFile)); err != nil {
		t.Fatalf("the audit reads the release's source files, which this runner's %s lacks: %v", directory, err)
	}
	return os.DirFS(directory)
}

// HSTR-15. The weak prompt keeps to its 300 words, and nothing the release says to a model presses it to try harder.
func TestE2eUserHstr15(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "HSTR-15", nil)
	closing.leaveOut("the case holds each request to its scripted answer, one for one, and Sam's instructions to standing in it once", sidecartest.CaseCheckOnce)
	closing.leaveOut("its runs are the Harness's ordinary ones, whose signed record HSTR-16 reads back", sidecartest.CaseCheckRecord)
	source := hstr15Source(t)
	audit := checkHstr15Release(t, source)
	checkHstr15Copies(t, source, audit)
	synctest.Test(t, func(t *testing.T) {
		for _, profile := range []harnessbench.Profile{harnessbench.ProfileLocal, harnessbench.ProfileEnclave} {
			checkHstr15Profile(t, profile, audit)
		}
	})
	if t.Failed() {
		return
	}
	withDueDesk(t, &dueOptions{Close: closing}, func(t testing.TB, ctx context.Context, desk *dueDesk) { runHstr15Person(t, ctx, desk, closing, audit) })
}

// 3 and the second hold. The release's texts have none of the list, and its report is kept with the prompt's count.
func checkHstr15Release(t testing.TB, source fs.FS) *harnessbench.ReleaseAudit {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prompt-audit.json")
	audit, err := harnessbench.KeepReleaseAudit(source, hstr15Release, path)
	if err != nil {
		t.Fatalf("audit the release: %v", err)
	}
	for _, finding := range audit.Findings {
		t.Errorf("%s: %s", finding.Source, finding.Note)
	}
	if audit.WeakPromptWords == 0 || hstr15Words < audit.WeakPromptWords {
		t.Errorf("the weak prompt is %d words", audit.WeakPromptWords)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var kept struct {
		Release  string            `json:"release"`
		Words    int               `json:"weak_prompt_words"`
		Limit    int               `json:"weak_prompt_word_limit"`
		Files    map[string]string `json:"files"`
		Findings []any             `json:"findings"`
	}
	if err := json.Unmarshal(data, &kept); err != nil {
		t.Fatal(err)
	}
	if kept.Release != hstr15Release || kept.Words != audit.WeakPromptWords || kept.Limit != hstr15Words || len(kept.Files) != len(audit.Files) || len(kept.Findings) != len(audit.Findings) {
		t.Errorf("the kept report is %s at %d of %d words, %d files, %d findings", kept.Release, kept.Words, kept.Limit, len(kept.Files), len(kept.Findings))
	}
	// a prompt, a reminder, the tools the spec names and a skill are among what it read
	for _, name := range []string{hstr15PromptFile, "agents_summary.go", "harness_ur.go", "harness_problem.go", "skill/sidecar/SKILL.md"} {
		if kept.Files[name] == "" {
			t.Errorf("the audit read no %s", name)
		}
	}
	t.Logf("the audit read %d files: the weak prompt is %d words, ur's description %d", len(audit.Files), audit.WeakPromptWords, audit.CommandWords)
	return audit
}

// The release's audited files with one text of its prompts changed.
func hstr15Copy(t testing.TB, source fs.FS, audit *harnessbench.ReleaseAudit, from, to string) *harnessbench.ReleaseAudit {
	t.Helper()
	copied := fstest.MapFS{}
	for name := range audit.Files {
		data, err := fs.ReadFile(source, name)
		if err != nil {
			t.Fatal(err)
		}
		if name == hstr15PromptFile {
			if strings.Count(string(data), from) != 1 {
				t.Fatalf("%s has %q %d times", name, from, strings.Count(string(data), from))
			}
			data = []byte(strings.Replace(string(data), from, to, 1))
		}
		copied[name] = &fstest.MapFile{Data: data}
	}
	changed, err := harnessbench.AuditRelease(copied)
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

// 2, and also: a paragraph too many fails the weak prompt's count by the words it is over. The strong prompt has no
// count, and each word of the list is found in it.
func checkHstr15Copies(t testing.TB, source fs.FS, audit *harnessbench.ReleaseAudit) {
	t.Helper()
	paragraph := strings.TrimSpace(strings.Repeat("Name the files you changed and the reason for each. ", 12))
	over := audit.WeakPromptWords + len(strings.Fields(paragraph)) - hstr15Words
	if over <= 0 {
		t.Fatalf("the test's paragraph leaves the prompt %d words under its cap", -over)
	}
	longer := hstr15Copy(t, source, audit, hstr15WeakEnd, strings.TrimSuffix(hstr15WeakEnd, "`")+"\n\n"+paragraph+"`")
	want := fmt.Sprintf("weak prompt exceeds %d words by %d", hstr15Words, over)
	if len(longer.Findings) != 1 || longer.Findings[0].Source != hstr15PromptFile || longer.Findings[0].Note != want {
		t.Errorf("a weak prompt with a paragraph more is found %+v, want %q", longer.Findings, want)
	}
	filler := strings.Repeat("Name the files you changed. ", 100)
	if strong := hstr15Copy(t, source, audit, hstr15StrongStart, hstr15StrongStart+filler); len(strong.Findings) != 0 || strong.WeakPromptWords != audit.WeakPromptWords {
		t.Errorf("a strong prompt with 500 words more is found %+v", strong.Findings)
	}
	for _, phrase := range hstr15Phrases {
		pressed := hstr15Copy(t, source, audit, hstr15StrongStart, hstr15StrongStart+phrase+" with this. ")
		if len(pressed.Findings) != 1 || !strings.HasPrefix(pressed.Findings[0].Source, hstr15PromptFile+":") || !strings.HasSuffix(pressed.Findings[0].Note, phrase) {
			t.Errorf("a strong prompt that says %q is found %+v", phrase, pressed.Findings)
		}
	}
}

// 1 and the first hold, as one profile's agents are given it. The prompt is the audited one, whichever profile it runs
// in and whatever its program says.
func checkHstr15Profile(t *testing.T, profile harnessbench.Profile, audit *harnessbench.ReleaseAudit) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	host := openHstr15Host(t, ctx, profile)
	defer host.harness.Close()
	weak, strong := host.render(ctx, sidecar.HarnessStrengthWeak, ""), host.render(ctx, sidecar.HarnessStrengthStrong, "")
	prompt := weak.prompt(t)
	if count := len(strings.Fields(prompt)); count != audit.WeakPromptWords || hstr15Words < count {
		t.Errorf("the weak prompt in %s is %d words, the audit's %d", profile, count, audit.WeakPromptWords)
	}
	index := slices.IndexFunc(weak.tools, func(tool *sidecar.InferTool) bool { return tool.Name == "ur" })
	if index < 0 {
		t.Fatalf("the weak agent in %s has no ur", profile)
	}
	// "about 40"
	if count := len(strings.Fields(weak.tools[index].Description)); count != audit.CommandWords || count < 30 || 50 < count {
		t.Errorf("ur's description in %s is %d words, the audit's %d", profile, count, audit.CommandWords)
	}
	for _, name := range []string{sidecar.HarnessToolReportProblem, sidecar.AgentToolWorkPlan} {
		if !slices.ContainsFunc(weak.tools, func(tool *sidecar.InferTool) bool { return tool.Name == name }) {
			t.Errorf("the weak agent in %s has no %s to read of", profile, name)
		}
	}
	// a strong agent's own paragraphs stand around the core, and none of the weak prompt is among them
	if strings.Count(strong.system, hstr15Core) != 1 || strings.Contains(strong.system, prompt) || len(strong.tools) <= len(weak.tools) {
		t.Errorf("the strong agent in %s has %d tools and the text\n%s", profile, len(strong.tools), strong.system)
	}
	weak.scan(t, fmt.Sprintf("the weak agent in %s", profile))
	strong.scan(t, fmt.Sprintf("the strong agent in %s", profile))

	// a program's own words open the conversation, and the prompt stays as it is
	instructions := hstr15Instructions("The program's")
	program := host.render(ctx, sidecar.HarnessStrengthWeak, instructions)
	if program.prompt(t) != prompt || strings.Contains(program.system, instructions) || !strings.Contains(program.opening, instructions) {
		t.Errorf("a program's instructions in %s changed the prompt or are lost:\n%s", profile, program.opening)
	}
}

// More words than the whole prompt may have, some of them the kind the release never writes.
func hstr15Instructions(whose string) string {
	return whose + " rule is IMPORTANT and MUST hold." + strings.Repeat(" Name the files you changed.", 80)
}

// Sam's own standing instructions, longer than the cap and as emphatic as they like, reach both agents beside the
// prompt and count for nothing in it. Every tool of the laptop's Harness reads as the release's audit found it.
func runHstr15Person(t testing.TB, ctx context.Context, desk *dueDesk, closing *caseClose, audit *harnessbench.ReleaseAudit) {
	for _, method := range sidecar.HarnessInstructionsDaemonMethods(func(ctx context.Context, call *sidecar.DaemonCall) bool {
		return call.Sidecar == nil || call.Hello == nil || call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
	}) {
		if err := desk.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	word := desk.privacy.word("Sam's own instructions")
	instructions, preferences := hstr15Instructions("Sam's")+" Ask for "+word+" first.", desk.app.HarnessPreferences()
	raw, err := preferences.Instructions()
	held := userReviewJson[sidecar.HarnessInstructions](t, raw, err)
	if held.Text != "" {
		t.Fatalf("Settings opens Sam's instructions as %q", held.Text)
	}
	if err := preferences.SetInstructions(held.VaultId.String(), held.Text, instructions, true); err != nil {
		t.Fatalf("write Sam's instructions in Settings: %v", err)
	}
	raw, err = preferences.Instructions()
	closing.Screens().Showed("laptop", "Settings", userReviewJson[sidecar.HarnessInstructions](t, raw, err).Text)
	closing.Screens().Says("laptop", "Settings", instructions)
	closing.transferLedger(desk.network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+desk.network.Name, desk.network.Name, 1)
	// where the runner asks for a fault, the store restarts between the write and the runs that read it
	desk.interruptStore(t)
	for _, model := range []string{dueWeak, dueWorker} {
		id, live := desk.agent(t, "reader-"+map[string]string{dueWeak: "weak", dueWorker: "strong"}[model], model)
		role := desk.role(model)
		turn := role.turn(t, "The shop is open.")
		if err := desk.view.Prompt(id, "Open the shop."); err != nil {
			t.Fatal(err)
		}
		rendered := renderedHstr15(t, role.request(ctx, t, turn))
		turn.stall.Release()
		desk.idle(ctx, t, live)
		live.Close()
		if strings.Count(rendered.system, instructions) != 1 {
			t.Errorf("the agent on %s does not have Sam's instructions once:\n%s", model, rendered.system)
		}
		if model == dueWeak {
			prompt := rendered.prompt(t)
			if count := len(strings.Fields(prompt)); count != audit.WeakPromptWords || strings.Contains(prompt, "Sam's rule") {
				t.Errorf("beside Sam's instructions the weak prompt is %d words, the audit's %d", count, audit.WeakPromptWords)
			}
		}
		// what is Sam's aside, it holds nothing of the list
		rendered.system = strings.Replace(rendered.system, instructions, "", 1)
		rendered.scan(t, "Sam's agent on "+model)
	}

	read, absent := map[string]bool{}, []string{}
	for name := range sidecar.HarnessToolSpecsForTest() {
		for _, profile := range []sidecar.HarnessProfile{sidecar.HarnessProfileLocal, sidecar.HarnessProfileEnclave} {
			tool, _, served := desk.harness.Tools().Tool(name, profile)
			if !served {
				continue
			}
			read[name] = true
			for _, finding := range harnessbench.ScanModelText(name, tool.Description()+"\n"+string(tool.Schema())) {
				t.Errorf("the tool %s has an %s", finding.Source, finding.Note)
			}
		}
		if !read[name] {
			absent = append(absent, name)
		}
	}
	slices.Sort(absent)
	t.Logf("read %d tools of Sam's laptop; it serves none of %v", len(read), absent)
	for _, name := range []string{"ur", sidecar.HarnessToolReportProblem, sidecar.AgentToolWorkPlan} {
		if !read[name] {
			t.Errorf("the laptop's Harness has no %s", name)
		}
	}
	// a reminder as a strong agent hears it
	for _, finding := range harnessbench.ScanModelText("the summary reminder", sidecar.AgentSummaryReminderText) {
		t.Errorf("%s has an %s", finding.Source, finding.Note)
	}
}
