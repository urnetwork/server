//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-1 on Community: Sam has one laptop with a stock `ur`, git and a harness, and nothing of hers is on a server.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	home1AgendaPath = "agenda.txt"
	home1SessionId  = "home-1-session"
	// where the seed may take the laptop down once more
	home1CutCount = 3
	home1Sender   = "rosa@sender.example"
)

// The answer of one sdk call that carries more than a result, or what it was refused with.
func tryHomeAnswer[T any](ctx context.Context, call func(callback connect.ApiCallback[T])) (T, error) {
	callback, results := connect.NewBlockingApiCallback[T](ctx)
	call(callback)
	select {
	case answer := <-results:
		return answer.Result, answer.Error
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

// tryHomeAnswer of a call that must be answered.
func homeAnswer[T any](ctx context.Context, t testing.TB, what string, call func(callback connect.ApiCallback[T])) T {
	t.Helper()
	answer, err := tryHomeAnswer(ctx, call)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return answer
}

// What an app's storage screen reads.
func homeStorageStatus(ctx context.Context, t testing.TB, app *sdk.Sidecar) *sdk.SidecarStorageStatus {
	t.Helper()
	status := homeAnswer(ctx, t, "the app's storage status", func(callback connect.ApiCallback[*sdk.SidecarStorageStatus]) {
		app.Storage().Status(callback)
	})
	if status == nil {
		t.Fatal("the app shows no storage status")
	}
	return status
}

// Sam's desktop app over the `ur` daemon of her computer, as the installed app finds it.
func openHomeDesktop(ctx context.Context, t testing.TB, native *userVariantNative) *sdk.Sidecar {
	t.Helper()
	// an app group's folder: a control socket's path has to stay short
	dir, err := os.MkdirTemp("", "ur-home-")
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, func() { os.RemoveAll(dir) })
	if err := os.Symlink(filepath.Join(native.dir, "ur", "s5.sock"), filepath.Join(dir, sidecar.DaemonAppGroupSocketName("s5"))); err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = "s5", dir
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatalf("open the %s's desktop app: %v", native.Name, err)
	}
	userVariantCleanup(t, app.Close)
	userRecoveryWait(ctx, t, "the "+native.Name+"'s desktop app to find its daemon", func() (bool, error) {
		id := app.GetSidecarId()
		return id != nil && id.String() == native.Binding.SidecarId.String(), nil
	})
	return app
}

// Calls a tool of the computer's own `ur mcp` as Sam's agent does, which must answer. What it answers is for her device
// alone, so it is not looked through.
func callHomeMcp(ctx context.Context, t testing.TB, native *userVariantNative, tool string, arguments map[string]any, output any) {
	t.Helper()
	refusal, err := callUserStartSelectionMcp(ctx, native.s5NativeUr, native.dir, tool, arguments, output)
	if err != nil || refusal != nil {
		t.Fatalf("%s on the %s: %v %+v\n%s", tool, native.Name, err, refusal, native.recentLog())
	}
}

// Whether text names id, in either of the forms a tool writes.
func homeNames(text string, id sidecar.Id) bool {
	return strings.Contains(text, id.String()) || strings.Contains(text, sidecar.EvsKeyId(id))
}

// One of Sam's messages as her agent's mail tools show it.
type homeMessage struct {
	Id      string `json:"id"`
	Repo    string `json:"repo"`
	Subject string `json:"subject"`
}

// Her inbox through `ur mcp`.
func listHomeMail(ctx context.Context, t testing.TB, native *userVariantNative) []*homeMessage {
	t.Helper()
	var page struct {
		Messages   []*homeMessage `json:"messages"`
		Unreadable int            `json:"unreadable"`
	}
	callHomeMcp(ctx, t, native, "mail_list", map[string]any{}, &page)
	if page.Unreadable != 0 {
		t.Fatalf("%d messages on the %s do not open", page.Unreadable, native.Name)
	}
	return page.Messages
}

// Turns mail on at the computer's terminal, and answers what a mail sender finds once the world serves the network's
// mail records.
func turnOnHomeMail(ctx context.Context, t testing.TB, world *userVariantWorld, native *userVariantNative) *WorldMailDns {
	t.Helper()
	terminal := native.Terminal(ctx, t, "mail", "enable")
	terminal.Await("Turn mail on for your network?")
	terminal.Await("[y/N] ")
	terminal.Answer("yes")
	if words := terminal.Finish(); !strings.Contains(words, "mail is on for the network") {
		t.Fatalf("ur mail enable does not say mail is on: %q", words)
	}
	status, receiving := "", false
	defer func() {
		if !receiving {
			logUserStartSelectionHang(t, native.s5NativeUr)
		}
	}()
	userRecoveryWait(ctx, t, "the "+native.Name+" to receive mail", func() (bool, error) {
		shown, err := native.run(ctx, "mail", "status")
		if status = shown; err != nil {
			return false, err
		}
		return strings.Contains(shown, "mail:       on") && strings.Contains(shown, "receiver:   receiving"), fmt.Errorf("ur mail status shows %q", status)
	})
	receiving = true
	domain := inst7Label(ctx, t, world) + "." + strings.TrimSuffix(world.World.HostsSettings().DnsRoot, ".")
	records, err := world.World.AwaitMailDns(ctx, domain, nil, nil)
	if err != nil {
		t.Fatalf("the network's mail records: %v\n%s", err, status)
	}
	return records
}

// A message from the internet to the network's own address, delivered once its receiver took it.
func deliverHomeMail(ctx context.Context, t testing.TB, world *userVariantWorld, records *WorldMailDns, receiver *userVariantNative, subject string, body string) {
	t.Helper()
	to := "admin@" + records.Domain
	if err := world.World.AwaitMailDelivery(ctx, &WorldMailDelivery{
		Dns: records, From: home1Sender, To: []string{to},
		Message: worldMailMessageBytes(home1Sender, to, subject, sidecar.NewId().String()+"@sender.example", body),
	}, nil); err != nil {
		status, statusErr := receiver.run(ctx, "mail", "status")
		t.Fatalf("Rosa's message was not taken: %v\n%s %v\n%s", err, status, statusErr, receiver.recentLog())
	}
}

// Claude Code on Sam's laptop, its recording turned on by `ur install`. Its hooks run as the installed config names
// them, with the lines a session of its sends.
type home1Harness struct {
	native *userVariantNative
	home   string
	// the hook command of each event, as the settings file holds it
	hooks map[string][]string
}

// `ur install claude`, with Sam's yes to what its screen shows. The yes makes her vault too, which on a lone device
// nothing else would.
func installHome1Harness(ctx context.Context, t testing.TB, native *userVariantNative) *home1Harness {
	t.Helper()
	self := &home1Harness{native: native, hooks: map[string][]string{}}
	for _, value := range native.env {
		if home, ok := strings.CutPrefix(value, "HOME="); ok {
			self.home = home
		}
	}
	settingsPath, mcpPath := filepath.Join(self.home, ".claude", "settings.json"), filepath.Join(self.home, ".claude.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{settingsPath: "{\"model\":\"personal-model\"}\n", mcpPath: "{\"numStartups\":7}\n"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	terminal := native.Terminal(ctx, t, "install", "claude", "--agent=rehearsal")
	preview := terminal.Await("write these changes")
	if !strings.Contains(preview, ".claude/settings.json") || !strings.Contains(preview, "recorded in your network's vault") {
		t.Fatalf("ur install does not show what its yes covers: %q", preview)
	}
	terminal.Answer("yes")
	words := terminal.Finish()
	if !strings.Contains(words, "its config is sealed") || strings.Contains(words, "your vault is not made yet") {
		t.Fatalf("ur install did not turn the recording on: %q\n%s", words, native.recentLog())
	}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var installed struct {
		Model string `json:"model"`
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &installed); err != nil || installed.Model != "personal-model" {
		t.Fatalf("ur install lost Sam's own settings: %v\n%s", err, data)
	}
	for event, groups := range installed.Hooks {
		if len(groups) == 1 && len(groups[0].Hooks) == 1 {
			self.hooks[event] = strings.Fields(groups[0].Hooks[0].Command)
		}
	}
	return self
}

// Runs the installed hook of event with the line the harness sends it.
func (self *home1Harness) hook(ctx context.Context, t testing.TB, folder string, event string, fields map[string]any) {
	t.Helper()
	words := self.hooks[event]
	if len(words) < 2 || words[0] != self.native.binary {
		t.Fatalf("the installed settings hold no `ur` hook for %s: %q", event, words)
	}
	line := map[string]any{"session_id": home1SessionId, "cwd": folder, "hook_event_name": event, "permission_mode": "default",
		"transcript_path": filepath.Join(self.home, ".claude", home1SessionId+".jsonl")}
	for name, value := range fields {
		line[name] = value
	}
	data, err := json.Marshal(line)
	if err != nil {
		t.Fatal(err)
	}
	command := self.native.command(ctx, words[1:]...)
	command.Dir, command.Stdin = folder, bytes.NewReader(data)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("the %s hook: %v\n%s", event, err, output)
	}
}

// One session: Sam asks for a file, and the agent writes it.
func (self *home1Harness) session(ctx context.Context, t testing.TB, folder string, prompt string, path string, body string) {
	t.Helper()
	self.hook(ctx, t, folder, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
	self.hook(ctx, t, folder, "UserPromptSubmit", map[string]any{"prompt": prompt})
	full := filepath.Join(folder, path)
	edit := map[string]any{"tool_name": "Write", "tool_use_id": "toolu_home_edit", "tool_input": map[string]any{"file_path": full, "content": body}}
	self.hook(ctx, t, folder, "PreToolUse", edit)
	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	edit["tool_response"] = map[string]any{"filePath": full, "success": true}
	self.hook(ctx, t, folder, "PostToolUse", edit)
	self.hook(ctx, t, folder, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
}

// Sam's laptop, and what she made on it that it must open again.
type home1Laptop struct {
	*userStore1Journey
	run     *userVariantRun
	desktop *sdk.Sidecar
	records *WorldMailDns
	// the repo's branch, a file of it, what her agent wrote through its tools, what she asked her harness, and Rosa's
	// message
	head, body, agenda, prompt, subject, letter string
	// the repo that holds her mailbox, known once a message is in it
	mailbox sidecar.Id
}

// With chaos, the laptop loses its network and its daemon once, where the seed picks.
func (self *home1Laptop) cut(ctx context.Context, t testing.TB, at uint64) {
	t.Helper()
	if !self.run.Chaos || self.run.Seed%home1CutCount != at {
		return
	}
	self.world.Ingress.SetOffline(userVariantLaptop, true)
	self.restart(ctx, t)
	self.world.Ingress.SetOffline(userVariantLaptop, false)
	self.run.AddFaults(1)
}

// Shuts the laptop down and starts it again. Its app is over the daemon, so it closes first.
func (self *home1Laptop) restart(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.desktop != nil {
		if err := self.desktop.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the desktop app: %v", err)
		}
		self.desktop = nil
	}
	laptop := self.world.Laptop
	laptop.Stop()
	laptop.EndSpawned(ctx, t)
	laptop.Start(ctx, t)
	laptop.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
}

// What Sam's record holds of what she typed to a harness, as record_query shows it.
func (self *home1Laptop) record(ctx context.Context, t testing.TB) string {
	t.Helper()
	shown, cursor := "", ""
	for {
		var page struct {
			Rows []struct {
				Kind string         `json:"kind"`
				Body map[string]any `json:"body"`
			} `json:"rows"`
			NextCursor string `json:"next_cursor"`
		}
		arguments := map[string]any{"log": "vault", "kind": "context", "untrusted": "include"}
		if cursor != "" {
			arguments["cursor"] = cursor
		}
		callHomeMcp(ctx, t, self.world.Laptop, "record_query", arguments, &page)
		for _, row := range page.Rows {
			body, err := json.Marshal(row.Body)
			if err != nil {
				t.Fatal(err)
			}
			shown += string(body) + "\n"
		}
		if cursor = page.NextCursor; cursor == "" {
			return shown
		}
	}
}

// Opens everything on the laptop, from its terminal, its agent's tools and its app.
func (self *home1Laptop) opens(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	laptop := self.world.Laptop
	clone := self.clone(ctx, t, laptop)
	if clone.head(ctx, t) != self.head {
		t.Errorf("%s a clone ends on %s, not on %s", when, clone.head(ctx, t), self.head)
	}
	for path, want := range map[string]string{self.fileName: self.body, home1AgendaPath: self.agenda} {
		if shown, err := clone.try(ctx, "show", "HEAD:"+path); err != nil || shown != want {
			t.Errorf("%s the clone's %s reads %q, %v", when, path, shown, err)
		}
	}
	var file struct {
		Content string `json:"content"`
	}
	callHomeMcp(ctx, t, laptop, "evs_read", map[string]any{"repo": self.repoId.String(), "path": home1AgendaPath}, &file)
	if !strings.Contains(file.Content, strings.TrimSpace(self.agenda)) {
		t.Errorf("%s the agent reads the agenda as %q", when, file.Content)
	}
	if count := strings.Count(self.record(ctx, t), self.prompt); count != 1 {
		t.Errorf("%s the record holds what Sam asked %d times", when, count)
	}
	messages := listHomeMail(ctx, t, laptop)
	if len(messages) != 1 || !strings.Contains(messages[0].Subject, self.subject) {
		t.Fatalf("%s the inbox shows %+v", when, messages)
	}
	mailbox, err := sidecar.ParseId(messages[0].Repo)
	if err != nil {
		t.Fatalf("%s the message names no repo: %v", when, err)
	}
	self.mailbox = mailbox
	var letter struct {
		Text string `json:"text"`
	}
	callHomeMcp(ctx, t, laptop, "mail_read", map[string]any{"id": messages[0].Id}, &letter)
	if !strings.Contains(letter.Text, self.letter) {
		t.Errorf("%s Rosa's message reads %q", when, letter.Text)
	}
	self.storage(ctx, t, when)

	if self.desktop == nil {
		self.desktop = openHomeDesktop(ctx, t, laptop)
	}
	status := homeStorageStatus(ctx, t, self.desktop)
	if status.Mode != string(sidecar.StorageModeIsland) || !status.HolderThis || status.HolderId == nil || status.HolderId.String() != laptop.Binding.SidecarId.String() ||
		status.StoreByteCount <= 0 || status.CapByteCount != 0 || status.DiskByteCount <= 0 || status.DiskFreeByteCount <= 0 || status.Full ||
		status.QueuedCount != 0 || status.MigrationPending || status.PairedCount != 0 {
		t.Errorf("%s the app's storage screen reads %+v", when, status)
	}
	inbox := self.desktop.GetMail().Inbox()
	userRecoveryWait(ctx, t, when+" Rosa's message in the app", func() (bool, error) {
		listed, err := inbox.List(`{"folder":"all","limit":50}`)
		page := readUserDecInbox(t, "the desktop app's inbox", listed, err)
		index := slices.IndexFunc(page.Messages, func(message *sidecar.MailInboxMessage) bool { return message.Subject == self.subject })
		if index < 0 {
			return false, fmt.Errorf("the app's inbox shows %s", listed)
		}
		opened, err := inbox.Read(page.Messages[index].Id)
		return err == nil && strings.Contains(opened, self.letter), err
	})
}

// What Sam's terminal says of her storage: on this device, its size and the disk's room, and no quota.
func (self *home1Laptop) storage(ctx context.Context, t testing.TB, when string) string {
	t.Helper()
	laptop := self.world.Laptop
	shown, err := laptop.run(ctx, "storage", "status")
	if err != nil {
		t.Fatalf("%s ur storage status: %v", when, err)
	}
	for _, want := range []string{"Your data lives on your devices", "On this device", "mode:       island", "store:      ", ", no cap; disk ", " free"} {
		if !strings.Contains(shown, want) {
			t.Errorf("%s ur storage status does not say %q: %q", when, want, shown)
		}
	}
	// ur status also asks its hosts, which a laptop with no network cannot reach, so its exit is not the storage's
	overview, _ := laptop.command(ctx, "status").CombinedOutput()
	if !strings.Contains(string(overview), "storage:    island on this device") {
		t.Errorf("%s ur status does not say where the data is: %q", when, overview)
	}
	for _, text := range []string{shown, string(overview)} {
		if lower := strings.ToLower(text); strings.Contains(lower, "quota") || strings.Contains(lower, "waiting") || strings.Contains(lower, "migration") {
			t.Errorf("%s the terminal shows a quota, a queue or a move: %q", when, text)
		}
	}
	return shown
}

// HOME-1, "Everything on one device, and nothing on a server": Sam's network, with one laptop. She pushes a repo, writes
// files, runs a recorded harness session and receives mail; with the cable out and the laptop started again all of it
// opens; and api's database, Redis and object stores hold nothing of it. With chaos the laptop goes down once more.
func TestE2eUserHome1(t *testing.T) {
	run := newUserVariantRun(t, "HOME-1", userVariantIsland)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "HOME-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Phone, settings.Laptop = false, true
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantMailWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		laptop := world.Laptop
		sam := &home1Laptop{run: run, userStore1Journey: &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary),
			author: privacy.Capture.CanaryText("commit author"), fileName: privacy.Capture.CanaryText("file name") + ".txt", holder: laptop}}

		// a repo with a first commit, then a file her agent writes through its tools
		sam.repoId = sam.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("repo name"))
		work := sam.clone(ctx, t, laptop)
		sam.body = privacy.Capture.CanaryText("committed file") + "\n"
		message := privacy.Capture.CanaryText("commit message")
		work.commit(ctx, t, sam.fileName, sam.body, message)
		work.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		sam.cut(ctx, t, 0)
		sam.agenda = privacy.Capture.CanaryText("the agent's file") + "\n"
		var wrote struct {
			Status string `json:"status"`
		}
		callHomeMcp(ctx, t, laptop, "evs_write", map[string]any{"repo": sam.repoId.String(), "path": home1AgendaPath, "content": sam.agenda,
			"base_version": 0, "message": "Add the agenda"}, &wrote)
		if wrote.Status != "written" {
			t.Fatalf("the agent's file is %q", wrote.Status)
		}
		work.run(ctx, t, "pull", "--ff-only", "origin", "main")

		// a recorded session in the working folder, whose file she pushes
		harness := installHome1Harness(ctx, t, laptop)
		sam.prompt = privacy.Capture.CanaryText("what Sam asked her harness")
		plan := privacy.Capture.CanaryText("the harness's file") + "\n"
		harness.session(ctx, t, work.dir, sam.prompt, "plan.md", plan)
		work.run(ctx, t, "add", "plan.md")
		work.run(ctx, t, "commit", "--quiet", "-m", "Keep the plan")
		work.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		sam.head = work.head(ctx, t)
		userRecoveryWait(ctx, t, "the session in Sam's record", func() (bool, error) {
			shown := sam.record(ctx, t)
			return strings.Contains(shown, sam.prompt), fmt.Errorf("it holds %q", shown)
		})
		sam.cut(ctx, t, 1)

		// mail from the internet
		sam.records = turnOnHomeMail(ctx, t, world, laptop)
		sam.subject, sam.letter = privacy.Capture.CanaryText("a message's subject"), privacy.Capture.CanaryText("a message's text")
		deliverHomeMail(ctx, t, world, sam.records, laptop, sam.subject, sam.letter)
		sam.cut(ctx, t, 2)
		sam.opens(ctx, t, "with the network")

		// the cable comes out, and the laptop starts again without it
		world.Ingress.SetOffline(userVariantLaptop, true)
		sam.restart(ctx, t)
		sam.opens(ctx, t, "with the cable out")
		offline := sam.storage(ctx, t, "with the cable out")
		world.Ingress.SetOffline(userVariantLaptop, false)

		// what the servers were asked, and what they hold
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("Sam's content went to the hosted services: %+v", calls)
		}
		if calls := world.Ingress.Calls(userVariantLaptop, "api", "/network/config"); len(calls) != 0 {
			t.Errorf("the island asked api for its config: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		privacy.Check(ctx, t)

		sam.arrangeClose(ctx, t, closing, map[string]string{
			"committed file": sam.body, "commit message": message, "agent's file": sam.agenda, "request": sam.prompt, "message": sam.letter,
		}, offline)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// What the shared close reads of HOME-1: each commit, message and request once, Sam's words on her laptop, and nothing
// of her network on a server.
func (self *home1Laptop) arrangeClose(ctx context.Context, t testing.TB, closing *caseClose, words map[string]string, storage string) {
	t.Helper()
	world, laptop := self.world, self.world.Laptop
	capture := world.World.T3().Net().Capture()
	for kind, text := range words {
		closing.Plant(capture, kind, text)
	}
	closing.Plant(capture, "message subject", self.subject)
	effects, screens := closing.Effects(), closing.Screens()
	clone := self.clone(ctx, t, laptop)
	for _, subject := range []string{words["commit message"], "Add the agenda", "Keep the plan"} {
		effects.Did("commit", subject)
	}
	effects.Read("commit", func(ctx context.Context) ([]string, error) {
		output, err := clone.try(ctx, "log", "--all", "--format=%s")
		return strings.Split(strings.TrimSpace(output), "\n"), err
	})
	effects.Did("message", self.subject)
	effects.Read("message", func(ctx context.Context) ([]string, error) {
		subjects := []string{}
		for _, message := range listHomeMail(ctx, t, laptop) {
			if strings.Contains(message.Subject, self.subject) {
				subjects = append(subjects, self.subject)
			} else {
				subjects = append(subjects, message.Subject)
			}
		}
		return subjects, nil
	})
	effects.Did("recorded request", "Sam's")
	effects.Read("recorded request", func(ctx context.Context) ([]string, error) {
		return slices.Repeat([]string{"Sam's"}, strings.Count(self.record(ctx, t), self.prompt)), nil
	})
	screens.Showed(laptop.Name, "storage with the cable out", storage)
	screens.Says(laptop.Name, "storage with the cable out", "On this device", " free")
	screens.Showed(laptop.Name, "log", clone.run(ctx, t, "log", "--format=%an%n%s", "HEAD"))
	screens.Says(laptop.Name, "log", words["commit message"], self.author)
	screens.Reads(laptop.Name, "notes", func(ctx context.Context) (string, error) {
		notes, err := clone.try(ctx, "show", "HEAD:"+self.fileName)
		if err != nil {
			return "", err
		}
		agenda, err := clone.try(ctx, "show", "HEAD:"+home1AgendaPath)
		return notes + agenda, err
	})
	screens.Says(laptop.Name, "notes", self.body, self.agenda)
	screens.Reads(laptop.Name, "inbox", func(ctx context.Context) (string, error) {
		shown := []string{}
		for _, message := range listHomeMail(ctx, t, laptop) {
			var letter struct {
				Text string `json:"text"`
			}
			callHomeMcp(ctx, t, laptop, "mail_read", map[string]any{"id": message.Id}, &letter)
			shown = append(shown, message.Subject, letter.Text)
		}
		return strings.Join(shown, "\n"), nil
	})
	screens.Says(laptop.Name, "inbox", self.subject, self.letter)
	screens.Reads(laptop.Name, "record", func(ctx context.Context) (string, error) { return self.record(ctx, t), nil })
	screens.Says(laptop.Name, "record", self.prompt)
	closing.leaveOut("the island's log is on the laptop's `ur` alone, which verified it, and the case reads the harness session back through record_query itself",
		sidecartest.CaseCheckRecord)
	closing.keepsItsOwnStore(world.Network, []sidecar.Id{laptop.Binding.SidecarId}, sidecar.Id(self.repoId.Bytes()), self.mailbox)
	ledger := closing.transferLedger(world.Network)
	ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+world.Network.Name, world.Network.Name)
	// Rosa's message came through the mail edges, which meter every network
	ledger.DrawsAtLeast(sidecar.QuotaMeterMx+" "+world.Network.Name, world.Network.Name, int64(len(self.letter)))
}

// HOME-1's "A phone and a browser of the same account each hold an island of their own", its phone: Sam's phone and her
// laptop, on one account, each keep what was made on them, and neither names, lists or opens the other's.
func TestE2eUserHome1EachDeviceItsOwnIsland(t *testing.T) {
	run := newUserVariantRun(t, "HOME-1", userVariantIsland)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "HOME-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Laptop = true
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		phone, laptop := world.Phone, world.Laptop
		core := phone.app.Core()
		phoneId := core.Identity().SidecarId

		// a note in the phone's app, and a pushed file on the laptop
		note := privacy.Capture.CanaryText("the phone's note")
		phoneRepoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("the phone's repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().Write(phoneRepoId, "note.txt", []byte(note), "", callback)
		})
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: laptop}
		journey.repoId = journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the laptop's repo name"))
		clone, body := journey.clone(ctx, t, laptop), privacy.Capture.CanaryText("the laptop's file")+"\n"
		clone.commit(ctx, t, "notes.txt", body, "Start the notes")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")

		if run.Chaos {
			// one going away is nothing to the other
			laptop.Stop()
			if file := userFindRead(ctx, t, phone.app.GetEvs(), phoneRepoId, "note.txt", 0); string(file.Data) != note {
				t.Error("the phone lost its note with the laptop off")
			}
			laptop.Start(ctx, t)
			laptop.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
			run.AddFaults(1)
		}

		// each says the data is on it
		shownOn := func(name string, app *sdk.Sidecar, id string) {
			t.Helper()
			status := homeStorageStatus(ctx, t, app)
			if status.Mode != string(sidecar.StorageModeIsland) || !status.HolderThis || status.HolderId == nil || status.HolderId.String() != id ||
				status.StoreByteCount <= 0 || status.CapByteCount != 0 || status.MigrationPending || status.PairedCount != 0 || status.QueuedCount != 0 {
				t.Errorf("the %s's storage screen reads %+v", name, status)
			}
		}
		shownOn("phone", phone.app, phoneId.String())
		shownOn("laptop", openHomeDesktop(ctx, t, laptop), laptop.Binding.SidecarId.String())

		// each network log holds its own device and repo alone
		state := core.ConfigFollower().Client().VerifiedState()
		if ids := state.SidecarIds(); len(ids) != 1 || ids[0] != phoneId {
			t.Errorf("the phone's island admits %v", ids)
		}
		if state.Repo(sidecar.Id(phoneRepoId.Bytes())) == nil || state.Repo(sidecar.Id(journey.repoId.Bytes())) != nil {
			t.Error("the phone's island holds another's repo, or not its own")
		}
		var opened strings.Builder
		if _, err := core.EvsClient().Repo(sidecar.Id(journey.repoId.Bytes())).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "notes.txt", Fresh: true, NoWait: true}, &opened); err == nil || opened.Len() != 0 {
			t.Errorf("the phone opened the laptop's file: %q, %v", opened.String(), err)
		}
		var repos json.RawMessage
		callHomeMcp(ctx, t, laptop, "evs_repos", map[string]any{}, &repos)
		if homeNames(string(repos), sidecar.Id(phoneRepoId.Bytes())) || !homeNames(string(repos), sidecar.Id(journey.repoId.Bytes())) {
			t.Errorf("the laptop's repos are %s", repos)
		}
		var read struct {
			Content string `json:"content"`
		}
		refusal, err := callUserStartSelectionMcp(ctx, laptop.s5NativeUr, laptop.dir, "evs_read", map[string]any{"repo": phoneRepoId.String(), "path": "note.txt"}, &read)
		if err != nil || refusal == nil || read.Content != "" {
			t.Errorf("the laptop opened the phone's note: %v %+v", err, refusal)
		}

		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("an island's content went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		privacy.Check(ctx, t)

		capture := world.World.T3().Net().Capture()
		closing.Plant(capture, "phone's note", note)
		closing.Plant(capture, "laptop's file", body)
		closing.Screens().Reads("phone", "note", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := core.EvsClient().Repo(sidecar.Id(phoneRepoId.Bytes())).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("phone", "note", note)
		closing.Screens().Reads(laptop.Name, "notes", func(ctx context.Context) (string, error) { return clone.try(ctx, "show", "HEAD:notes.txt") })
		closing.Screens().Says(laptop.Name, "notes", body)
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{laptop.Binding.SidecarId}, sidecar.Id(journey.repoId.Bytes()))
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{phoneId: "phone"},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(sidecar.Id(phoneRepoId.Bytes())), path: "note.txt",
				versions: []*caseFileWrite{{"phone", len(note)}}}},
			statements: []string{"repo_create by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-1's browser that holds an island of its own.
func TestE2eUserHome1BrowserIsland(t *testing.T) {
	t.Skip("a browser holds no Community island yet: the page's Worker becomes a member device with a store of its own in M13a (DESIGN.md §18, D-SDK-36), and the page's sdk has no Storage() until then")
}
