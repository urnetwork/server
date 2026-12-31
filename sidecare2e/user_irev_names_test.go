//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IREV-12's reading of the names a release shows a person and a model. It
// reads them where they are used: the native `ur` and the texts in it, the
// app's bindings, the tools a paired agent was offered, the saved settings
// and the picker. Nothing here reads source.
package sidecare2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/creack/pty"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The names the coach had before it was called the mentor, and pair names
// that would hold a reviewer.
var userReviewRetiredNames = []string{"reviewer_ask", "reviewer ask", "+review:", "+reviewer:", "Add a reviewer", "reviewer 2 consults"}

// Fails when text says any retired name.
func refuseUserReviewRetiredNames(t testing.TB, where, text string) {
	t.Helper()
	for _, name := range userReviewRetiredNames {
		if strings.Contains(text, name) {
			t.Errorf("%s says %q", where, name)
		}
	}
}

// Fails when text about one role names the other.
func checkUserReviewRole(t testing.TB, where, text, role string) {
	t.Helper()
	other := map[string]string{"mentor": "review", "review": "mentor"}[role]
	if lower := strings.ToLower(text); !strings.Contains(lower, role) || strings.Contains(lower, other) {
		t.Errorf("%s should speak of the %s alone: %s", where, role, text)
	}
}

// Saves a program whose agent has both, exports it as the app does, and
// reads the agent's entry in the file.
func checkUserReviewManifest(t testing.TB, ctx context.Context, app *sdk.Sidecar) {
	t.Helper()
	const name = "april-report"
	store, err := app.Core().ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	record, err := app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	// a program's version waits in no spool, so it is refused while the vault that keeps it is still being made
	awaitUserVaultReady(ctx, t, app.Core())
	spec := sidecar.HarnessAgentSpec{Name: name, Model: irevWorker, Profile: sidecar.HarnessProfileLocal, Instructions: irevGoal, Tools: []string{"read"},
		Mentor: irevMentor, Reviewer: &sidecar.HarnessReviewer{Model: irevJudge, On: true}}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Report the total for April.",
		Entry: name, Agents: []sidecar.ProgramAgent{{Spec: spec, Role: "Writer"}}, Trusted: true, Favorite: true}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	if err := record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	programs := app.Programs()
	raw, err := programs.ReviewExport(program.Id.String(), "")
	review := userReviewJson[sidecar.ProgramExportReview](t, raw, err)
	path := filepath.Join(t.TempDir(), "april-report.agentx")
	if _, err := programs.Export(review.ReviewId, path); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	unzip, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	for archive := tar.NewReader(unzip); ; {
		header, err := archive.Next()
		if err != nil {
			t.Fatalf("the exported program has no entry for its agent: %v", err)
		}
		if header.Name != "agents/"+name+".json" {
			continue
		}
		entry := struct {
			Mentor   string                   `json:"mentor"`
			Reviewer *sidecar.HarnessReviewer `json:"reviewer"`
		}{}
		if err := json.NewDecoder(archive).Decode(&entry); err != nil {
			t.Fatal(err)
		}
		if entry.Mentor != irevMentor || entry.Reviewer == nil || !entry.Reviewer.On || entry.Reviewer.Model != irevJudge {
			t.Errorf("the manifest's mentor and reviewer: %+v", entry)
		}
		return
	}
}

// Opens `ur harness` on a terminal and answers what it drew once it showed
// text. The person then leaves with Ctrl-D.
func (self *userReviewTerminal) screen(t testing.TB, ctx context.Context, text string) string {
	t.Helper()
	command := self.terminal.command(ctx, self.terminal.executable, "harness", "--model="+irevWorker)
	command.Env = append(slices.DeleteFunc(slices.Clone(command.Env), func(entry string) bool { return strings.HasPrefix(entry, "TERM=") }), "TERM=xterm-256color")
	screen, err := pty.StartWithSize(command, &pty.Winsize{Rows: 40, Cols: 160})
	if err != nil {
		t.Fatalf("open the terminal of ur harness: %v", err)
	}
	defer screen.Close()
	defer func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}()
	var drawn bytes.Buffer
	var buffer [4096]byte
	for left := false; ; {
		n, err := screen.Read(buffer[:])
		drawn.Write(buffer[:n])
		if !left && strings.Contains(drawn.String(), text) {
			if _, err := io.WriteString(screen, "\x04"); err != nil {
				t.Fatal(err)
			}
			left = true
		}
		if err != nil {
			break
		}
	}
	if err := command.Wait(); err != nil || !strings.Contains(drawn.String(), text) {
		t.Fatalf("ur harness left with %v before it showed %q:\n%s", err, text, sidecar.HarnessSanitize(drawn.String()))
	}
	return drawn.String()
}

// The release's types and parsers: what the app binds and a picker id can say
// about either role.
func checkUserReviewTypes(t testing.TB) {
	t.Helper()
	var _ interface {
		Mentors() (string, error)
		SetMentor(agent string, model string, acknowledged bool, confirmed bool) error
		Reviewers() (string, error)
		ReviewerPreview(agent string, program string, model string) (string, error)
		SetReviewer(agent string, program string, model string, quote string, confirmed bool) error
	} = (*sdk.SidecarHarness)(nil)
	spec := &sidecar.HarnessAgentSpec{Mentor: "coach", Reviewer: &sidecar.HarnessReviewer{Model: "judge", On: true}}
	if spec.Mentor != "coach" || spec.Reviewer.Model != "judge" {
		t.Error("one role replaced the other")
	}
	for _, role := range []string{"mentor", "fallback"} {
		id := "worker+" + role + ":coach"
		pair, ok := sidecar.ParsePickerCombination(id)
		if !ok || pair.Worker != "worker" || pair.Mentor != "coach" || pair.Role != role || pair.Id() != id {
			t.Errorf("pair did not round trip: %s", id)
		}
	}
	for _, bad := range []string{"worker+review:coach", "worker+reviewer:judge", "worker+mentor:coach+review:judge"} {
		if pair, ok := sidecar.ParsePickerCombination(bad); ok {
			t.Errorf("a picker id granted a review role: %+v", pair)
		}
	}
}

// Every text in the native `ur`, and what it prints of each command.
func checkUserReviewCommands(t testing.TB, ctx context.Context, desk *userReviewTerminal) {
	t.Helper()
	executable, err := os.ReadFile(desk.terminal.executable)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mentor_ask", "default_mentor", "default_reviewer", "Add a mentor"} {
		if !bytes.Contains(executable, []byte(name)) {
			t.Errorf("the native ur has no %q", name)
		}
	}
	for _, name := range userReviewRetiredNames {
		if bytes.Contains(executable, []byte(name)) {
			t.Errorf("the native ur still holds %q", name)
		}
	}
	// ur harness --help lists both with what each is for, and says where the page of one is, which has its usage line
	harness := desk.run(t, ctx, "harness", "--help")
	if !strings.Contains(harness, "ur harness <command> -h tells about one of them.") {
		t.Error("ur harness --help does not say where one of its commands is told about")
	}
	for command, role := range map[string]string{"mentor": "mentor", "reviewer": "review"} {
		for _, page := range []struct {
			name string
			text string
			line string
		}{
			{name: "ur harness --help", text: harness, line: "  " + command + " "},
			{name: "ur harness " + command + " -h", text: desk.run(t, ctx, "harness", command, "-h"), line: "  ur harness " + command + " <" + role + "_model>"},
		} {
			found := false
			for line := range strings.Lines(page.text) {
				if strings.HasPrefix(line, page.line) {
					found = true
					checkUserReviewRole(t, page.name, line, role)
				}
			}
			if !found {
				t.Errorf("%s has no line %q", page.name, page.line)
			}
		}
	}
	checkUserReviewRole(t, "ur help mentor ask", desk.run(t, ctx, "help", "mentor", "ask"), "mentor")
	refuseUserReviewRetiredNames(t, "ur help", desk.run(t, ctx, "help"))
	command := desk.terminal.command(ctx, desk.terminal.executable, "reviewer", "ask", "Is it right?")
	if output, err := runUserCliWithoutTty(command); err == nil || !strings.Contains(string(output), `no command "reviewer"`) {
		t.Errorf("a worker can ask the reviewer: %v", err)
	}
	guide := desk.screen(t, ctx, "Add a mentor")
	refuseUserReviewRetiredNames(t, "the guide", guide)
	_, row, _ := strings.Cut(guide, "Get more from your AI")
	row, _, _ = strings.Cut(row, "Add a mentor")
	checkUserReviewRole(t, "the guide's first row", row+"Add a mentor", "mentor")
}

// The picker names pairs of workers and mentors. The reviewer is beside
// them with a figure of its own, in the app and in the terminal alike.
func checkUserReviewPicker(t testing.TB, ctx context.Context, desk *userReviewTerminal) {
	t.Helper()
	models := desk.app.Models()
	for _, task := range sidecar.PickerTasks() {
		if err := models.SetPick(string(task), irevWorker, true); err != nil {
			t.Fatalf("pick the worker for %s: %v", task, err)
		}
		raw, err := models.Picker(string(task), true)
		picker := userReviewJson[sidecar.InferPicker](t, raw, err)
		if len(picker.Rows) == 0 {
			t.Fatalf("the picker shows nothing for %s", task)
		}
		for _, row := range picker.Rows {
			said, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			if row.Role != "" && row.Role != "mentor" && row.Role != "fallback" || strings.Contains(strings.ToLower(string(said)), "review") {
				t.Errorf("a combination for %s holds a reviewer: %s", task, said)
			}
		}
		printed := desk.run(t, ctx, "models", "--task="+string(task))
		refuseUserReviewRetiredNames(t, "ur models", printed)
		if task == sidecar.PickerChat {
			if picker.Reviewer != nil || strings.Contains(printed, "Independent review") {
				t.Error("a chat was offered a reviewer")
			}
			continue
		}
		reviewer := picker.Reviewer
		if reviewer == nil || picker.Entry(reviewer.Combination) == nil || reviewer.Model == "" || reviewer.Tag == nil || reviewer.Figure == "" || reviewer.Cost != "No charge a check" ||
			reviewer.Text != "Independent review: off · "+reviewer.Model+", another family" {
			t.Fatalf("the picker's reviewer for %s: %+v", task, reviewer)
		}
		if picker.Pick != irevWorker || reviewer.Combination != irevWorker || reviewer.Model == irevWorker {
			t.Errorf("%s picked %q, its reviewer %q checks %q", task, picker.Pick, reviewer.Model, reviewer.Combination)
		}
		if want := strings.Join([]string{reviewer.Text, reviewer.Figure, reviewer.Cost}, " · "); strings.Count(printed, want+"\n") != 1 {
			t.Errorf("ur models --task=%s does not show %q beside the combinations:\n%s", task, want, printed)
		}
	}
}

// Dana names a mentor and a reviewer for the same agent. Each is asked for,
// saved and shown under its own name.
func checkUserReviewSettings(t testing.TB, ctx context.Context, desk *userReviewTerminal, agent string) {
	t.Helper()
	for _, scope := range []string{"--default", "--agent=" + agent} {
		for command, model := range map[string]string{"mentor": irevMentor, "reviewer": irevJudge} {
			role, asked := "review", "for independent review before delivery"
			if command == "mentor" {
				role, asked = "mentor", "for paid advice on"
			}
			output, err := answerUserCliPrompt(t, desk.terminal.command(ctx, desk.terminal.executable, "harness", command, model, scope), asked, "[y/N] ", "y", nil)
			if err != nil {
				t.Fatalf("ur harness %s %s %s: %v\n%s", command, model, scope, err, output)
			}
			if strings.TrimSpace(string(output)) != "" {
				checkUserReviewRole(t, "ur harness "+command, string(output), role)
			}
		}
	}
	store, err := desk.core.MemberHarnessConfig()
	if err != nil {
		t.Fatal(err)
	}
	config, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for key, models := range map[string][2]string{"default_mentor": {irevMentor, irevJudge}, "default_reviewer": {irevJudge, irevMentor}} {
		if saved, ok := config.Key(key); !ok || !strings.Contains(string(saved), models[0]) || strings.Contains(string(saved), models[1]) {
			t.Errorf("harness.%s holds %s, want %s alone", key, saved, models[0])
		}
	}
	for what, read := range map[string]struct {
		read  func() (string, error)
		model string
		other string
	}{"mentors": {desk.view.Mentors, irevMentor, irevJudge}, "reviewers": {desk.view.Reviewers, irevJudge, irevMentor}} {
		if shown, err := read.read(); err != nil || !strings.Contains(shown, read.model) || strings.Contains(shown, read.other) {
			t.Errorf("the app's %s: %s: %v", what, shown, err)
		}
	}
}

// One finished run of that agent: the worker is offered its mentor as a
// tool and never its reviewer, which checks the work once at the end.
func checkUserReviewTools(t testing.TB, ctx context.Context, stack *userBot7Stack, desk *userReviewTerminal, name string, qualification *userReviewQualification) {
	t.Helper()
	// the app shows the turns of the agents opened in it
	agent := desk.open(t, name, irevWorker)
	id := agent.Id().String()
	defer func() {
		if err := desk.view.Close(id); err != nil {
			t.Errorf("close %s: %v", name, err)
		}
	}()
	// what its reviewer said of the first ask is lost, and its mentor does not judge in its place
	qualification.losesVerdict(t, stack.model, userReviewSays(irevJudge, irevPass), 0, []*computetest.ScriptedTurn{userReviewSays(irevWorker, "total 42")}, func() *userReviewTurn {
		if err := desk.view.Prompt(id, irevGoal); err != nil {
			t.Fatal(err)
		}
		return desk.turn(t, ctx, agent)
	})
	turns := []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{Model: irevWorker, UserText: irevGoal}, Text: []string{"total 42"}, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}},
		{Match: &computetest.ScriptedMatch{Model: irevJudge}, Text: []string{irevPass}, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}},
	}
	first := len(stack.model.Calls())
	if err := stack.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	if err := desk.view.Prompt(id, irevGoal); err != nil {
		t.Fatal(err)
	}
	turn := desk.turn(t, ctx, agent)
	calls := stack.model.Calls()[first:]
	if turn.reason != sidecar.HarnessStopEnded || turn.checks != 1 || len(calls) != len(turns) || stack.model.Remaining() != 0 {
		t.Fatalf("%s ended %q %s with %d checks and %d calls", name, turn.reason, turn.message, turn.checks, len(calls))
	}
	names := []string{}
	for _, tool := range calls[0].Request.Tools {
		names = append(names, tool.Name)
		if tool.Name == "mentor_ask" {
			checkUserReviewRole(t, "mentor_ask", tool.Description, "mentor")
		}
		if strings.Contains(tool.Name, "review") {
			t.Errorf("the worker was offered %s", tool.Name)
		}
	}
	if !slices.Contains(names, "mentor_ask") {
		t.Errorf("the paired worker has no mentor_ask among %q", names)
	}
	lines, err := sidecar.HarnessEventTerminalRendering(sidecar.HarnessEventReview)(turn.reviews[0])
	if err != nil || len(lines) < 2 {
		t.Fatalf("the check's card: %v", err)
	}
	checkUserReviewRole(t, "the check's card", strings.ReplaceAll(strings.Join(lines, "\n"), irevJudge, ""), "review")
}
