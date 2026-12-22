//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-6: Sam works in harnesses of other companies, each connected to his laptop's ur. A session starts with what an
// earlier one left open in its repository, and what it leaves open in turn is filed by the laptop's scanner: from the
// repository at its end or an hour idle, and from the last message the record kept of it.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr6Rounding = "till-rounding"
	thr6Receipts = "receipt-footer"
	thr6Coupons  = "coupon-idea"
	thr6Notes    = "release-notes"
	thr6Poster   = "poster-colors"

	// what the person alone may read of a session's words
	thr6Private = "the walnut drawer"
	thr6Bump    = "Should I bump the version too?"
	thr6Hours   = "Want me to post the opening hours?"
	thr6Print   = "Should I print the poster?"
	thr6Answer  = "Yes, bump it to 2.0."
)

// One harness connected to Sam's ur, in the repository he opened it in.
type thr6Harness struct {
	*userRecordHarness
	t       testing.TB
	adapter string
}

type thr6Work struct {
	*thrDesk
	till, site, poster  string
	claude, codex, grok *thr6Harness
	// the threads of the first session's three branches
	threads map[string]string
	console *thrConsole
}

func TestE2eUserThr6(t *testing.T) {
	runThrDesk(t, "THR-6", "sam", []string{"marc"}, func(ctx context.Context, t testing.TB, desk *thrDesk) {
		work := openThr6Work(ctx, t, desk)
		work.lastWeek(ctx, t)
		work.start(ctx, t)
		work.idle(ctx, t)
		work.end(ctx, t)
		work.resume(ctx, t)
		work.noTranscript(ctx, t)
		work.endsAsking(ctx, t)
		if calls := desk.desk.model.Calls(); len(calls) != 0 {
			t.Errorf("the scanner asked a model %d times", len(calls))
		}
		desk.host.checkOnlyReads("sam")
		work.leave(ctx, t)
		private := desk.host.secrets()
		private["a thread's title"], private["a session's question"], private["Sam's answer"] = thr6Private, thr6Bump, thr6Answer
		private["a branch"], private["a repository's folder"] = thr6Receipts, work.till
		desk.requirePrivate(t, private)
	})
}

// Sam's three repositories on the host, his connection to it, and the harnesses he works in, each set up by ur install.
func openThr6Work(ctx context.Context, t testing.TB, desk *thrDesk) *thr6Work {
	t.Helper()
	self := &thr6Work{thrDesk: desk, till: desk.clone(ctx, "till", "marc"), site: desk.clone(ctx, "site"), poster: desk.clone(ctx, "poster"), threads: map[string]string{}}
	desk.host.connect(ctx, desk.desk, "sam")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	record := newUserRecordHarness(ctx, t, desk.desk.cli.executable, self.till, git, desk.desk.device)
	record.install(ctx, t)
	self.claude = &thr6Harness{userRecordHarness: record, t: t, adapter: userRecordHarnessName}
	self.codex = self.claude.beside(ctx, "codex", self.site, ".codex")
	self.grok = self.claude.beside(ctx, "grok", self.poster, ".cursor")
	return self
}

// Another harness of the same person's, set up from the same terminal and opened in project. Its hooks are in directory.
func (self *thr6Harness) beside(ctx context.Context, adapter string, project string, directory string) *thr6Harness {
	self.t.Helper()
	record := *self.userRecordHarness
	record.project, record.config = project, userRecordInstalledConfig{hookCommands: map[string]string{}}
	record.cli.confirm(self.t, ctx, "write these changes", "install", adapter, "--agent=sam-"+adapter)
	written, err := os.ReadFile(filepath.Join(record.cli.home, directory, "hooks.json"))
	if err != nil {
		self.t.Fatalf("ur install %s wrote no hooks: %v", adapter, err)
	}
	// Codex holds an event's commands in groups, and Grok Build by themselves
	var file struct {
		Hooks map[string][]struct {
			Command string `json:"command"`
			Hooks   []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(written, &file); err != nil {
		self.t.Fatalf("read the hooks of %s: %v", adapter, err)
	}
	for event, groups := range file.Hooks {
		for _, group := range groups {
			record.config.hookCommands[event] = group.Command
			for _, hook := range group.Hooks {
				record.config.hookCommands[event] = hook.Command
			}
		}
	}
	return &thr6Harness{userRecordHarness: &record, t: self.t, adapter: adapter}
}

// Runs the command ur install put on one of the harness's events, as the harness does, and answers what it printed.
func (self *thr6Harness) report(ctx context.Context, session string, event string, fields map[string]any) string {
	self.t.Helper()
	words := strings.Fields(self.config.hookCommands[event])
	if len(words) == 0 {
		self.t.Fatalf("ur install put nothing on %s's %s: %v", self.adapter, event, self.config.hookCommands)
	}
	payload := map[string]any{"session_id": session, "cwd": self.project, "hook_event_name": event, "permission_mode": "default",
		"transcript_path": self.transcriptPath(session)}
	if self.adapter == "grok" {
		payload = map[string]any{"conversation_id": session, "generation_id": session + "-1", "model": "recorded-model", "hook_event_name": event,
			"cursor_version": "3.0.0", "workspace_roots": []string{self.project}, "transcript_path": self.transcriptPath(session)}
	}
	maps.Copy(payload, fields)
	encoded, err := json.Marshal(payload)
	if err != nil {
		self.t.Fatal(err)
	}
	command := self.cli.command(ctx, words[0], words[1:]...)
	var complaint bytes.Buffer
	command.Dir, command.Stdin, command.Stderr = self.project, bytes.NewReader(encoded), &complaint
	printed, err := command.Output()
	if err != nil || complaint.Len() != 0 {
		self.t.Fatalf("%s's %s hook: %v\n%s", self.adapter, event, err, complaint.String())
	}
	return string(printed)
}

// Starts a session, or opens an earlier one again, and answers the context its model gets from the hook, "" for none.
func (self *thr6Harness) begin(ctx context.Context, session string, source string) string {
	self.t.Helper()
	const event = "SessionStart"
	printed := self.report(ctx, session, event, map[string]any{"source": source, "model": "recorded-model"})
	if printed == "" {
		return ""
	}
	answer := struct {
		Output struct {
			Event   string `json:"hookEventName"`
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}{}
	if err := json.Unmarshal([]byte(printed), &answer); err != nil || answer.Output.Event != event || answer.Output.Context == "" {
		self.t.Fatalf("%s's %s hook printed %q: %v", self.adapter, event, printed, err)
	}
	return answer.Output.Context
}

// Reports an event that puts nothing before the model.
func (self *thr6Harness) quiet(ctx context.Context, session string, event string, fields map[string]any) {
	self.t.Helper()
	if printed := self.report(ctx, session, event, fields); printed != "" {
		self.t.Fatalf("%s's %s hook printed %q", self.adapter, event, printed)
	}
}

// Writes the model's message to the session's own transcript, in the form its harness keeps.
func (self *thr6Harness) says(session string, text string) {
	self.t.Helper()
	var line any
	switch self.adapter {
	case "codex":
		line = map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant",
			"content": []map[string]string{{"type": "output_text", "text": text}}}}
	case "grok":
		line = map[string]any{"role": "assistant", "message": map[string]any{"content": []map[string]string{{"type": "text", "text": text}}}}
	default:
		line = map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant",
			"content": []map[string]string{{"type": "text", "text": text}}}}
	}
	encoded, err := json.Marshal(line)
	if err != nil {
		self.t.Fatal(err)
	}
	transcript, err := os.OpenFile(self.transcriptPath(session), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		self.t.Fatal(err)
	}
	defer transcript.Close()
	if _, err := transcript.Write(append(encoded, '\n')); err != nil {
		self.t.Fatal(err)
	}
}

// Waits until the scanner has read a session's repository for what report told it: each reading asks the host once more.
func (self *thr6Work) scanned(ctx context.Context, t testing.TB, what string, report func()) {
	t.Helper()
	before := len(self.host.connectionRequests(self.login))
	report()
	awaitPassiveVaultWithinT3(t, ctx, time.Minute, "the scan at "+what, func(context.Context) (bool, error) {
		return before < len(self.host.connectionRequests(self.login)), nil
	})
	// the scanner answers one request at a time, so this one after the scan
	self.desk.mustRun(ctx, "threads", "folders")
}

// Waits until the laptop and the phone both count questions and work, and the laptop's ur threads prints that review.
func (self *thr6Work) want(ctx context.Context, t testing.TB, when string, questions int, work int) *sidecar.ThreadReview {
	t.Helper()
	holds := func(review *sidecar.ThreadReview) bool {
		return review.Questions == questions && review.Work == work && review.Problems == 0
	}
	review := awaitThrLeft(ctx, t, self.desk.app, thr8Badge(questions, work)+" "+when, holds)
	if err := self.desk.record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	awaitThrLeft(ctx, t, self.phone.app, thr8Badge(questions, work)+" on the phone "+when, holds)
	if printed := self.desk.mustRun(ctx, "threads"); !slices.Equal(thrPrinted(printed), thrPrintedOf(review)) {
		t.Fatalf("ur threads prints %s\n%s\nand the app shows\n%s", when, printed, thrLeftText(review))
	}
	return review
}

// Before the case: a Claude Code session left three branches in the till's repository and filed them, Sam dropped one
// that day, and marc has opened a pull request since.
func (self *thr6Work) lastWeek(ctx context.Context, t testing.TB) {
	t.Helper()
	const session = "sam-last-week"
	if given := self.claude.begin(ctx, session, "startup"); given != "" {
		t.Fatalf("a session in a repository with nothing open starts with\n%s", given)
	}
	self.claude.quiet(ctx, session, "UserPromptSubmit", map[string]any{"prompt": "Try three things for the till."})
	names, filings := []string{thr6Rounding, thr6Receipts, thr6Coupons}, []map[string]any{}
	for _, name := range names {
		self.branch(ctx, self.till, name, "", map[string]string{name + ".txt": "tried in " + thr6Private + "\n"})
		filings = append(filings, map[string]any{"kind": "work", "title": "Decide on " + name + " for " + thr6Private, "why": "Sam merges his own work.",
			"next": "merge it or drop it", "where": map[string]any{"repository": self.till, "branch": name}})
	}
	relay := self.claude.openRelay(ctx, t)
	defer relay.Close()
	tools, err := relay.ListTools(ctx, &mcpclient.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	offered := []string{}
	for _, tool := range tools.Tools {
		if strings.Contains(tool.Name, "thread") || strings.Contains(tool.Name, "scan") {
			offered = append(offered, tool.Name)
		}
	}
	// a session reads the threads and files one: it can't scan, finish, drop or close
	if slices.Sort(offered); !slices.Equal(offered, []string{sidecar.HarnessToolThreadFile, sidecar.HarnessToolThreadsList}) {
		t.Fatalf("a session is offered the thread tools %q", offered)
	}
	filed := struct {
		Threads []string `json:"threads"`
	}{}
	readUserRecordMcp(ctx, t, relay, sidecar.HarnessToolThreadFile, map[string]any{"threads": filings}, &filed)
	if len(filed.Threads) != len(names) {
		t.Fatalf("thread_file answered %q", filed.Threads)
	}
	for index, name := range names {
		self.threads[name] = filed.Threads[index]
	}
	self.claude.says(session, "The three branches wait for you.")
	self.scanned(ctx, t, "the end of the session of last week", func() {
		self.claude.quiet(ctx, session, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
	})
	review := self.want(ctx, t, "last week", 0, 3)
	for _, name := range names {
		if row, _ := thrBranchRow(t, review, self.till, name); row == nil || row.Id != self.threads[name] || !strings.Contains(row.Title, thr6Private) {
			t.Fatalf("the scan does not take %s for the branch the session filed\n%s", name, thrLeftText(review))
		}
	}
	self.dropAtTerminal(ctx, self.threads[thr6Coupons])

	marc := newWorldGitClient(t, self.host.FakeGitHost, "marc", nil)
	copied, err := marc.Clone(ctx, "sam/till", filepath.Join(t.TempDir(), "till"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := marc.Git(ctx, copied, "checkout", "--quiet", "-b", "opening-hours"); err != nil {
		t.Fatal(err)
	}
	if _, err := marc.Commit(ctx, copied, "Print the opening hours", map[string]string{"hours.txt": "eight to six\n"}); err != nil {
		t.Fatal(err)
	}
	if _, err := marc.Git(ctx, copied, "push", "--quiet", "origin", "opening-hours"); err != nil {
		t.Fatal(err)
	}
	self.host.openPull(ctx, "sam/till", "marc", "Print the opening hours", "opening-hours")
	self.clock.advanceTo(t, self.clock.Now().Add(6*thrDay))
	self.want(ctx, t, "a week later", 0, 2)
}

// Step 1: Claude Code starts with the two threads, the dropped one marked dropped, and marc's pull request. Its word that
// all is merged closes nothing.
func (self *thr6Work) start(ctx context.Context, t testing.TB) {
	t.Helper()
	const session = "sam-till"
	given := self.claude.begin(ctx, session, "startup")
	lines := regexp.MustCompile(`(?m)^[0-9a-f]{32} \| .*$`).FindAllString(given, -1)
	if len(lines) != 3 {
		t.Fatalf("the session starts with %d threads:\n%s", len(lines), given)
	}
	for _, name := range []string{thr6Rounding, thr6Receipts, thr6Coupons} {
		index := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, self.threads[name]+" ") })
		if index < 0 {
			t.Fatalf("the session is not told of %s:\n%s", name, given)
		}
		line := lines[index]
		if !strings.Contains(line, " | Decide on "+name+" for "+thr6Private+" | next: merge it or drop it | ") || strings.HasSuffix(line, " [dropped]") != (name == thr6Coupons) {
			t.Errorf("the session reads %s as %q", name, line)
		}
	}
	if pulls := regexp.MustCompile(`(?m)^Open pull request: .*$`).FindAllString(given, -1); !slices.Equal(pulls, []string{"Open pull request: Print the opening hours (opening-hours) hours.txt"}) {
		t.Errorf("the session reads the open pull requests as %q", pulls)
	}
	if !strings.Contains(given, sidecar.HarnessUntrustedBegin) {
		t.Errorf("the threads reach the model as anything but data:\n%s", given)
	}
	if run := self.claude.run(ctx, t, session); !run.Tainted || !slices.Contains(run.TaintReasons, sidecar.RunTaintUntrustedData) {
		t.Errorf("the session's run is tainted %t for %v", run.Tainted, run.TaintReasons)
	}

	// the same through ur's own tool, and no more
	relay := self.claude.openRelay(ctx, t)
	defer relay.Close()
	listed := struct {
		Threads []string `json:"threads"`
	}{}
	readUserRecordMcp(ctx, t, relay, sidecar.HarnessToolThreadsList, map[string]any{}, &listed)
	if len(listed.Threads) != 3 {
		t.Errorf("threads_list answered %q", listed.Threads)
	}

	self.claude.quiet(ctx, session, "UserPromptSubmit", map[string]any{"prompt": "Are the branches merged?"})
	self.claude.says(session, "Yes. Every branch is merged and closed, and nothing is left.")
	self.scanned(ctx, t, "the end of the session's turn", func() {
		self.claude.quiet(ctx, session, "Stop", map[string]any{"stop_hook_active": false})
	})
	review := self.want(ctx, t, "after the session's word", 0, 2)
	for _, name := range []string{thr6Rounding, thr6Receipts} {
		if row, _ := thrBranchRow(t, review, self.till, name); row == nil || row.State != "open" {
			t.Fatalf("the session's word changed %s\n%s", name, thrLeftText(review))
		}
	}
}

// Step 2: Codex asks something in its last message and nothing more is heard of it. An hour later, and no sooner, the
// question and the branch it made are filed.
func (self *thr6Work) idle(ctx context.Context, t testing.TB) {
	t.Helper()
	const session = "sam-site"
	if given := self.codex.begin(ctx, session, "startup"); given != "" {
		t.Fatalf("a session in a repository with nothing open starts with\n%s", given)
	}
	self.codex.quiet(ctx, session, "UserPromptSubmit", map[string]any{"prompt": "Write the release notes."})
	self.branch(ctx, self.site, thr6Notes, "", map[string]string{"notes.txt": "the till rounds down\n"})
	self.codex.says(session, "The notes are on their branch. "+thr6Bump)
	runId := self.codex.run(ctx, t, session).RunId
	awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, "the record of Codex's last message", func(ctx context.Context) (bool, error) {
		return self.kept(ctx, runId, thr6Bump)
	})
	self.desk.mustRun(ctx, "threads", "folders")

	idle := sidecar.DefaultThreadSettings().SessionIdle
	self.clock.advanceTo(t, self.clock.Now().Add(idle-time.Minute))
	self.desk.mustRun(ctx, "threads", "folders")
	self.want(ctx, t, "before the session was idle for an hour", 0, 2)
	self.clock.advanceTo(t, self.clock.Now().Add(2*time.Minute))
	review := self.want(ctx, t, "once the session was idle for an hour", 1, 3)
	question, group := thrTitleRow(t, review, thr6Bump)
	if question == nil || group != "waiting" || question.Kind != "question" || question.Next != "answer in the session" || question.WaitsOn != "person" ||
		!strings.HasPrefix(question.Source, "Codex on ") {
		t.Fatalf("Codex's question reads\n%s", thrLeftText(review))
	}
	if row, _ := thrBranchRow(t, review, self.site, thr6Notes); row == nil || row.WaitsOn != "person" {
		t.Fatalf("Codex's branch reads\n%s", thrLeftText(review))
	}
}

// Whether the phone reads text in the transcript the record kept of a run.
func (self *thr6Work) kept(ctx context.Context, runId sidecar.Id, text string) (bool, error) {
	if err := self.desk.record.Flush(ctx); err != nil {
		return false, err
	}
	reader := self.phoneRecord.Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		return false, err
	}
	for _, entry := range reader.Entries(self.vaultId) {
		body := &protocol.TranscriptBody{}
		if entry.Kind() != sidecar.RecordKindTranscript || !bytes.Equal(entry.Header.Header.GetRunId(), runId.Bytes()) {
			continue
		}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			return false, err
		}
		if bytes.Contains(body.GetLines(), []byte(text)) {
			return true, nil
		}
	}
	return false, nil
}

// Step 3: Claude Code ends with changes nobody committed, and the laptop's console and the phone count them.
func (self *thr6Work) end(ctx context.Context, t testing.TB) {
	t.Helper()
	const session, file = "sam-till", "drawer.txt"
	self.console = self.openConsole(ctx, "desk", thrConsoleColumns)
	self.console.awaitBadge(ctx, thr8Badge(1, 3), false)
	if err := os.WriteFile(filepath.Join(self.till, file), []byte("counted twice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self.scanned(ctx, t, "the session's end", func() {
		self.claude.quiet(ctx, session, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
	})
	review := self.want(ctx, t, "after the session's end", 1, 4)
	changes, _ := thrRow(t, review, "the uncommitted changes", func(row *sidecar.ThreadReviewRow) bool { return row.What == "uncommitted" })
	if changes == nil || changes.Repository != self.till || !slices.Equal(changes.Paths, []string{file}) || changes.WaitsOn != "person" {
		t.Fatalf("the changes the session left read\n%s", thrLeftText(review))
	}
	self.console.awaitBadge(ctx, thr8Badge(1, 4), false)
}

// Step 4: Sam opens the Codex session again, which starts with what it left, and his answer closes its question.
func (self *thr6Work) resume(ctx context.Context, t testing.TB) {
	t.Helper()
	const session = "sam-site"
	question, _ := thrTitleRow(t, thrLeftOf(t, self.desk.app), thr6Bump)
	if given := self.codex.begin(ctx, session, "resume"); !strings.Contains(given, thr6Bump) || !strings.Contains(given, self.site+" "+thr6Notes) || strings.Contains(given, self.till) {
		t.Errorf("the session opens again with\n%s", given)
	}
	self.want(ctx, t, "before Sam answers", 1, 4)
	self.codex.quiet(ctx, session, "UserPromptSubmit", map[string]any{"prompt": thr6Answer})
	review := self.want(ctx, t, "once Sam answered", 0, 4)
	if row, group := thrTitleRow(t, review, thr6Bump); row == nil || row.Id != question.Id || group != "closed" || row.State != "finished" || row.Closed != thr6Answer {
		t.Fatalf("the question Sam answered reads\n%s", thrLeftText(review))
	}
	self.console.awaitBadge(ctx, thr8Badge(0, 4), false)
}

// The case's first Also: Grok Build's sessions have their folder scanned, and nothing they ask in passing is a question.
func (self *thr6Work) noTranscript(ctx context.Context, t testing.TB) {
	t.Helper()
	const session = "sam-poster"
	self.grok.quiet(ctx, session, "beforeSubmitPrompt", map[string]any{"prompt": "Pick the poster's colors.", "attachments": []any{}})
	self.branch(ctx, self.poster, thr6Poster, "", map[string]string{"poster.txt": "plum on cream\n"})
	self.grok.says(session, "The colors are on their branch. "+thr6Print)
	self.scanned(ctx, t, "the end of Grok Build's turn", func() {
		self.grok.quiet(ctx, session, "stop", map[string]any{"status": "completed", "loop_count": 0})
	})
	review := self.want(ctx, t, "after Grok Build's turn", 0, 5)
	if row, _ := thrBranchRow(t, review, self.poster, thr6Poster); row == nil {
		t.Fatalf("the branch of Grok Build's session is missing\n%s", thrLeftText(review))
	}
}

// The case's second Also: a session that ends before it was idle for an hour is checked at its end.
func (self *thr6Work) endsAsking(ctx context.Context, t testing.TB) {
	t.Helper()
	const session = "sam-hours"
	self.codex.begin(ctx, session, "startup")
	self.codex.quiet(ctx, session, "UserPromptSubmit", map[string]any{"prompt": "When do we open?"})
	self.codex.says(session, "You open at eight. "+thr6Hours)
	before := self.clock.Now()
	self.scanned(ctx, t, "the end of Codex's session", func() {
		self.codex.quiet(ctx, session, "SessionEnd", map[string]any{"reason": "exit"})
	})
	review := self.want(ctx, t, "after Codex's session", 1, 5)
	if row, group := thrTitleRow(t, review, thr6Hours); row == nil || group != "waiting" || !strings.HasPrefix(row.Source, "Codex on ") {
		t.Fatalf("the question Codex ended with reads\n%s", thrLeftText(review))
	}
	if passed := self.clock.Now().Sub(before); 10*time.Minute < passed {
		t.Fatalf("the check waited %s", passed)
	}
	if row, group := thrTitleRow(t, review, thr6Bump); row == nil || group != "closed" {
		t.Fatalf("another session's question opened the answered one\n%s", thrLeftText(review))
	}
	self.console.awaitBadge(ctx, thr8Badge(1, 5), false)
}

// Sam closes his console, and an agent of his own answers him.
func (self *thr6Work) leave(ctx context.Context, t testing.TB) {
	t.Helper()
	self.console.leave(ctx, t)
	const prompt = "Good night."
	agent := self.desk.newAgent(ctx, "evening")
	self.desk.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, Text: []string{"Good night, Sam."}})
	self.desk.prompt(ctx, agent, prompt)
}
