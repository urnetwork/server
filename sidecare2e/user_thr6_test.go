//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-6: Sam works in harnesses of other companies, each connected to his laptop's ur. A session starts with what an
// earlier one left open in its repository, and what it leaves open in turn is filed by the laptop's scanner: from the
// repository at its end or an hour idle, and from the last message the record kept of it.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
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

	// the name Sam gave his laptop
	thr6Laptop = "sam-laptop"

	// what the person alone may read of a session's words
	thr6Private = "the walnut drawer"
	thr6Bump    = "Should I bump the version too?"
	thr6Hours   = "Want me to post the opening hours?"
	thr6Print   = "Should I print the poster?"
	thr6Answer  = "Yes, bump it to 2.0."
)

// One harness connected to Sam's ur, in the repository he opens it in.
type thr6Harness struct {
	*userRecordHarness
	t       testing.TB
	adapter string
}

// One session of it, in a process of its own, as a harness has: ur knows by the ancestry of a command whether a harness
// or Sam runs it. DEC-8's stand-in is that process: it holds ur's MCP server and runs the hooks.
type thr6Session struct {
	*thr6Harness
	id     string
	socket string
	relay  *mcpclient.ClientSession
	closed bool
}

// THR-6's day: three harnesses at work on one desk, and the threads they left.
type thr6Work struct {
	*thrDesk
	till, site, poster  string
	claude, codex, grok *thr6Harness
	// the threads of the first session's three branches
	threads map[string]string
	console *thrConsole
	// the two sessions that stay open from one step to the next
	atTill, atSite *thr6Session
}

// See the file's comment.
func TestE2eUserThr6(t *testing.T) {
	runThrCase(t, "THR-6", "sam", []string{"marc"}, func(ctx context.Context, t testing.TB, desk *thrDesk) {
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
		// the console's agent and the evening's
		desk.closesSigned(ctx, t, map[string]string{"a thread's title": thr6Private, "a session's question": thr6Bump, "Sam's answer": thr6Answer,
			"a branch": thr6Receipts, "a repository's folder": work.till}, func() {
			desk.keepsBundles()
			desk.closing.registered(userToolLaptop, userToolLaptop)
		})
	})
}

// Sam's three repositories on the host, his connection to it, and the harnesses he works in, each set up by ur install.
func openThr6Work(ctx context.Context, t testing.TB, desk *thrDesk) *thr6Work {
	t.Helper()
	self := &thr6Work{thrDesk: desk, till: desk.clone(ctx, "till", "marc"), site: desk.clone(ctx, "site"), poster: desk.clone(ctx, "poster"), threads: map[string]string{}}
	desk.host.connect(ctx, desk.desk, "sam")
	desk.nameDevices(ctx, thr6Laptop, "sam-phone")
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
	record.config.relay = record.cli.executable
	record.config.relayArgs = []string{"mcp", "--harness", adapter, "--agent", "sam-" + adapter, "--instance", record.cli.instance}
	return &thr6Harness{userRecordHarness: &record, t: self.t, adapter: adapter}
}

// Opens the harness in its repository, in a process of its own that starts ur's MCP server.
func (self *thr6Harness) open(ctx context.Context, id string) *thr6Session {
	self.t.Helper()
	// a socket's path has 100 characters at most, which the test's own folder can pass
	directory, err := os.MkdirTemp("", "thr6-")
	if err != nil {
		self.t.Fatal(err)
	}
	self.t.Cleanup(func() { os.RemoveAll(directory) })
	session := &thr6Session{thr6Harness: self, id: id, socket: filepath.Join(directory, "hooks.sock")}
	args, err := json.Marshal(&userDec8ProcessArgs{ParentPid: os.Getpid(), Socket: session.socket, Relay: append([]string{self.config.relay}, self.config.relayArgs...)})
	if err != nil {
		self.t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		self.t.Fatal(err)
	}
	command := self.cli.command(ctx, program, "-test.run=^TestUserDec8HarnessProcess$")
	command.Dir, command.Stderr = self.project, os.Stderr
	command.Env = append(slices.Clone(command.Env), userDec8ProcessEnv+"="+string(args))
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "thr6-" + self.adapter, Version: "1"}, nil)
	session.relay, err = client.Connect(ctx, &mcpclient.CommandTransport{Command: command}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		self.t.Fatalf("start %s with ur's MCP server: %v", self.adapter, err)
	}
	self.t.Cleanup(session.close)
	return session
}

// Leaves the harness, which ends its process.
func (self *thr6Session) close() {
	self.t.Helper()
	if self.closed {
		return
	}
	self.closed = true
	if err := self.relay.Close(); err != nil {
		self.t.Errorf("leave %s's session %s: %v", self.adapter, self.id, err)
	}
}

// Has the harness run the command ur install put on one of its events, and answers what it printed.
func (self *thr6Session) report(ctx context.Context, event string, fields map[string]any) string {
	self.t.Helper()
	command := self.config.hookCommands[event]
	if command == "" {
		self.t.Fatalf("ur install put nothing on %s's %s: %v", self.adapter, event, self.config.hookCommands)
	}
	payload := map[string]any{"session_id": self.id, "cwd": self.project, "hook_event_name": event, "permission_mode": "default",
		"transcript_path": self.transcriptPath(self.id)}
	if self.adapter == "grok" {
		payload = map[string]any{"conversation_id": self.id, "generation_id": self.id + "-1", "model": "recorded-model", "hook_event_name": event,
			"cursor_version": "3.0.0", "workspace_roots": []string{self.project}, "transcript_path": self.transcriptPath(self.id)}
	}
	maps.Copy(payload, fields)
	encoded, err := json.Marshal(payload)
	if err != nil {
		self.t.Fatal(err)
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", self.socket)
	if err != nil {
		self.t.Fatalf("reach the process of %s: %v", self.adapter, err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	if err := json.NewEncoder(conn).Encode(&userDec8HookCall{Command: command, Payload: encoded}); err != nil {
		self.t.Fatal(err)
	}
	answer := &userDec8HookAnswer{}
	if err := json.NewDecoder(conn).Decode(answer); err != nil || answer.Exit != 0 || answer.Stderr != "" {
		self.t.Fatalf("%s's %s hook: %v, exit %d\n%s", self.adapter, event, err, answer.Exit, answer.Stderr)
	}
	return answer.Stdout
}

// Starts the session, or opens an earlier one again, and answers the open threads its model gets from the hook, "" for
// none. A session that starts gets the text on ur before them (DESIGN-COMPUTE §60.7a), which one opened again still has.
func (self *thr6Session) begin(ctx context.Context, source string) string {
	self.t.Helper()
	given := self.context(ctx, source)
	if most := sidecar.DefaultSidecarSettings().Ingest.HookContextByteCount; most < len(given) {
		self.t.Fatalf("%s's session %s is given %d bytes, and a harness adds %d at most", self.adapter, self.id, len(given), most)
	}
	standing := sidecar.SkillStandingText()
	if source == "resume" {
		if strings.Contains(given, standing) {
			self.t.Fatalf("%s's session %s is given the text on ur again:\n%s", self.adapter, self.id, given)
		}
		return given
	}
	threads, ok := strings.CutPrefix(given, standing)
	if !ok || threads != "" && !strings.HasPrefix(threads, "\n\n") {
		self.t.Fatalf("%s's session %s starts without the text on ur, or with more joined to it:\n%s", self.adapter, self.id, given)
	}
	return strings.TrimPrefix(threads, "\n\n")
}

// The whole context that the hook puts before the model as a session starts from source, "" for none.
func (self *thr6Session) context(ctx context.Context, source string) string {
	self.t.Helper()
	const event = "SessionStart"
	printed := self.report(ctx, event, map[string]any{"source": source, "model": "recorded-model"})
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
func (self *thr6Session) quiet(ctx context.Context, event string, fields map[string]any) {
	self.t.Helper()
	if printed := self.report(ctx, event, fields); printed != "" {
		self.t.Fatalf("%s's %s hook printed %q", self.adapter, event, printed)
	}
}

// Writes the model's message to the session's own transcript, in the form its harness keeps.
func (self *thr6Session) says(text string) {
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
	transcript, err := os.OpenFile(self.transcriptPath(self.id), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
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
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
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
	session := self.claude.open(ctx, "sam-last-week")
	if given := session.begin(ctx, "startup"); given != "" {
		t.Fatalf("a session in a repository with nothing open is told of\n%s", given)
	}
	session.quiet(ctx, "UserPromptSubmit", map[string]any{"prompt": "Try three things for the till."})
	names, filings := []string{thr6Rounding, thr6Receipts, thr6Coupons}, []map[string]any{}
	for _, name := range names {
		self.branch(ctx, self.till, name, "", map[string]string{name + ".txt": "tried in " + thr6Private + "\n"})
		filings = append(filings, map[string]any{"kind": "work", "title": "Decide on " + name + " for " + thr6Private, "why": "Sam merges his own work.",
			"next": "merge it or drop it", "where": map[string]any{"repository": self.till, "branch": name}})
	}
	tools, err := session.relay.ListTools(ctx, &mcpclient.ListToolsParams{})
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
	readUserRecordMcp(ctx, t, session.relay, sidecar.HarnessToolThreadFile, map[string]any{"threads": filings}, &filed)
	if len(filed.Threads) != len(names) {
		t.Fatalf("thread_file answered %q", filed.Threads)
	}
	for index, name := range names {
		self.threads[name] = filed.Threads[index]
	}
	session.says("The three branches wait for you.")
	self.scanned(ctx, t, "the end of the session of last week", func() {
		session.quiet(ctx, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
	})
	session.close()
	review := self.want(ctx, t, "last week", 0, 3)
	for _, name := range names {
		if row, _ := thrBranchRow(t, review, self.till, name); row == nil || sidecar.ToolIdTextOf(row.Id) != self.threads[name] || !strings.Contains(row.Title, thr6Private) {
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
	session := self.claude.open(ctx, "sam-till")
	self.atTill = session
	given := session.begin(ctx, "startup")
	lines := regexp.MustCompile(`(?m)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12} \| .*$`).FindAllString(given, -1)
	if len(lines) != 3 {
		t.Fatalf("the session starts with %d threads:\n%s\n%s", len(lines), given, self.startReasons(ctx, session))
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
	if run := session.run(ctx, t, session.id); !run.Tainted || !slices.Contains(run.TaintReasons, sidecar.RunTaintUntrustedData) {
		t.Errorf("the session's run is tainted %t for %v", run.Tainted, run.TaintReasons)
	}

	// the same through ur's own tool, and no more
	listed := struct {
		Threads []string `json:"threads"`
	}{}
	readUserRecordMcp(ctx, t, session.relay, sidecar.HarnessToolThreadsList, map[string]any{}, &listed)
	if len(listed.Threads) != 3 {
		t.Errorf("threads_list answered %q", listed.Threads)
	}

	session.quiet(ctx, "UserPromptSubmit", map[string]any{"prompt": "Are the branches merged?"})
	session.says("Yes. Every branch is merged and closed, and nothing is left.")
	self.scanned(ctx, t, "the end of the session's turn", func() {
		session.quiet(ctx, "Stop", map[string]any{"stop_hook_active": false})
	})
	review := self.want(ctx, t, "after the session's word", 0, 2)
	for _, name := range []string{thr6Rounding, thr6Receipts} {
		if row, _ := thrBranchRow(t, review, self.till, name); row == nil || row.State != "open" {
			t.Fatalf("the session's word changed %s\n%s", name, thrLeftText(review))
		}
	}
}

// What a failure prints of a session that started without its threads: the hook answers nothing whatever kept them from it,
// so each thing it asks is asked again, the model rule, the Harness, ur's own tool and the hook itself.
func (self *thr6Work) startReasons(ctx context.Context, session *thr6Session) string {
	said := []string{}
	core := self.desk.core
	rule, err := core.McpModelFloor(ctx, core.Identity().NetworkId)
	said = append(said, fmt.Sprintf("the model rule of a read: %q, %v", rule, err))
	opening, err := self.desk.harness.SessionThreadOpening(ctx, sidecar.ThreadSource{Kind: sidecar.ThreadSourceSession, Harness: userRecordHarnessName,
		Session: session.id, Folder: session.project}, sidecar.DefaultSidecarSettings().Ingest.HookContextByteCount)
	if err != nil {
		said = append(said, fmt.Sprintf("the Harness's opening: %v", err))
	} else {
		said = append(said, fmt.Sprintf("the Harness's opening: %d threads in %d bytes", opening.Count, len(opening.Context)))
	}
	reply, err := session.relay.CallTool(ctx, &mcpclient.CallToolParams{Name: sidecar.HarnessToolThreadsList, Arguments: map[string]any{}})
	listed, _ := json.Marshal(reply)
	said = append(said, fmt.Sprintf("threads_list: %v %s", err, listed))
	runs, err := session.runs.List(ctx)
	for _, run := range runs {
		said = append(said, fmt.Sprintf("the run of %q in process %d: tainted %t for %v, gaps %v", run.SessionIds, run.ProcessId, run.Tainted, run.TaintReasons, run.Gaps))
	}
	if err != nil {
		said = append(said, fmt.Sprintf("the runs: %v", err))
	}
	said = append(said, fmt.Sprintf("the hook asked again prints %d bytes", len(session.report(ctx, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"}))))
	return strings.Join(said, "\n")
}

// Step 2: Codex asks something in its last message and nothing more is heard of it. An hour later, and no sooner, the
// question and the branch it made are filed.
func (self *thr6Work) idle(ctx context.Context, t testing.TB) {
	t.Helper()
	session := self.codex.open(ctx, "sam-site")
	self.atSite = session
	if given := session.begin(ctx, "startup"); given != "" {
		t.Fatalf("a session in a repository with nothing open is told of\n%s", given)
	}
	session.quiet(ctx, "UserPromptSubmit", map[string]any{"prompt": "Write the release notes."})
	self.branch(ctx, self.site, thr6Notes, "", map[string]string{"notes.txt": "the till rounds down\n"})
	session.says("The notes are on their branch. " + thr6Bump)
	runId := session.run(ctx, t, session.id).RunId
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
	if question == nil || group != "repository" || question.Kind != "question" || question.Next != "answer in the session" || question.WaitsOn != "person" ||
		question.Source != "Codex on "+thr6Laptop {
		t.Fatalf("Codex's question reads\n%s", thrLeftText(review))
	}
	if row, _ := thrBranchRow(t, review, self.site, thr6Notes); row == nil || row.WaitsOn != "person" {
		t.Fatalf("Codex's branch reads\n%s", thrLeftText(review))
	}
}

// Whether the phone reads text in the transcript the record kept of a run.
func (self *thr6Work) kept(ctx context.Context, runId sidecar.Id, text string) (bool, error) {
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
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
	const file = "drawer.txt"
	self.console = self.openConsole(ctx, "desk", thrConsoleColumns)
	self.console.awaitBadge(ctx, thr8Badge(1, 3), false)
	if err := os.WriteFile(filepath.Join(self.till, file), []byte("counted twice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self.scanned(ctx, t, "the session's end", func() {
		self.atTill.quiet(ctx, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
	})
	self.atTill.close()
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
	self.atSite.close()
	session := self.codex.open(ctx, self.atSite.id)
	question, _ := thrTitleRow(t, thrLeftOf(t, self.desk.app), thr6Bump)
	if given := session.begin(ctx, "resume"); !strings.Contains(given, thr6Bump) || !strings.Contains(given, self.site+" "+thr6Notes) || strings.Contains(given, self.till) {
		t.Errorf("the session opens again with\n%s", given)
	}
	self.want(ctx, t, "before Sam answers", 1, 4)
	session.quiet(ctx, "UserPromptSubmit", map[string]any{"prompt": thr6Answer})
	review := self.want(ctx, t, "once Sam answered", 0, 4)
	if row, group := thrTitleRow(t, review, thr6Bump); row == nil || row.Id != question.Id || group != "closed" || row.State != "finished" || row.Closed != thr6Answer {
		t.Fatalf("the question Sam answered reads\n%s", thrLeftText(review))
	}
	self.console.awaitBadge(ctx, thr8Badge(0, 4), false)
	session.close()
}

// The case's first Also: Grok Build's sessions have their folder scanned, and nothing they ask in passing is a question.
func (self *thr6Work) noTranscript(ctx context.Context, t testing.TB) {
	t.Helper()
	session := self.grok.open(ctx, "sam-poster")
	session.quiet(ctx, "beforeSubmitPrompt", map[string]any{"prompt": "Pick the poster's colors.", "attachments": []any{}})
	self.branch(ctx, self.poster, thr6Poster, "", map[string]string{"poster.txt": "plum on cream\n"})
	session.says("The colors are on their branch. " + thr6Print)
	self.scanned(ctx, t, "the end of Grok Build's turn", func() {
		session.quiet(ctx, "stop", map[string]any{"status": "completed", "loop_count": 0})
	})
	session.close()
	review := self.want(ctx, t, "after Grok Build's turn", 0, 5)
	if row, _ := thrBranchRow(t, review, self.poster, thr6Poster); row == nil {
		t.Fatalf("the branch of Grok Build's session is missing\n%s", thrLeftText(review))
	}
}

// The case's second Also: a session that ends before it was idle for an hour is checked at its end.
func (self *thr6Work) endsAsking(ctx context.Context, t testing.TB) {
	t.Helper()
	session := self.codex.open(ctx, "sam-hours")
	session.begin(ctx, "startup")
	session.quiet(ctx, "UserPromptSubmit", map[string]any{"prompt": "When do we open?"})
	session.says("You open at eight. " + thr6Hours)
	before := self.clock.Now()
	self.scanned(ctx, t, "the end of Codex's session", func() {
		session.quiet(ctx, "SessionEnd", map[string]any{"reason": "exit"})
	})
	session.close()
	review := self.want(ctx, t, "after Codex's session", 1, 5)
	if row, group := thrTitleRow(t, review, thr6Hours); row == nil || group != "repository" || row.Source != "Codex on "+thr6Laptop {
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
