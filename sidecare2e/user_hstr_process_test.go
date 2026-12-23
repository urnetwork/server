//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-18: no shell on a person's device. A weak agent of Sam's writes command lines, and the Harness runs its own
// handlers for them in its own process (DESIGN-COMPUTE §42.7, IC-36).
package sidecare2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

const (
	// what a shell would replace, and nothing here does
	hstr18Literal = "a literal $HOME, a star * and `id`"
	hstr18Page    = "<h1>Lanterns</h1>\n"
	// where a redirection of the case would write
	hstr18Redirect = "/tmp/hstr18-redirected"
)

// A program found on PATH by the name of a command leaves this file behind it.
const hstr18Ran = "ran"

// Puts a program of every command's name first on PATH, each of which marks that it ran. It answers the folder that would
// hold the mark.
func plantHstr18Path(t testing.TB) string {
	t.Helper()
	folder := t.TempDir()
	for _, name := range []string{"ur", "rg", "grep", "find", "ls", "open", "xdg-open", "search", "mail", "vi", "nano"} {
		script := "#!/bin/sh\necho \"$0 $*\" >> " + filepath.Join(folder, hstr18Ran) + "\n"
		if err := os.WriteFile(filepath.Join(folder, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", folder+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("EDITOR", filepath.Join(folder, "vi"))
	return folder
}

// HSTR-18. Whatever command line the weak agent writes, the laptop starts no program: what looks like a shell's is
// answered with ur's own grammar, and fifty commands that are ur's run in the Harness. In an enclave, bash runs beside.
func TestE2eUserHstr18(t *testing.T) {
	settings := hstr17Settings("sam-no-shell")
	settings.Case, settings.Close = "HSTR-18", "HSTR-18"
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		planted := plantHstr18Path(t)
		// Sam's letter comes in, and nothing of his goes out by an exit
		world.closing.staysHome = true
		self := openHstr17(ctx, t, world, map[string]string{"app/config.txt": "lantern count: 40\n"})
		self.values["own"], self.values["agent"] = "sam-lanterns", hstr16Weak
		self.search(ctx, t, "app/old.txt", "Ten lanterns.\n", "Ten lanterns")
		host := newUserBot1Host(t)

		// the monitor sees a program start, so what it doesn't see is not there
		seen := holdUserBot1NoProcess(t)
		if err := exec.Command("/bin/true").Run(); err != nil {
			t.Fatal(err)
		}
		if seen.release(t) {
			t.Fatal("the monitor missed a program that ran")
		}

		quiet := holdUserBot1NoProcess(t)
		refuseHstr18(ctx, t, self.room)
		runHstr18(ctx, t, self)
		boundHstr18(ctx, t, self, host)
		if !quiet.release(t) {
			t.Error("the Harness's tree started a program for a command of ur")
		}
		for _, path := range []string{filepath.Join(planted, hstr18Ran), hstr18Redirect} {
			if data, err := os.ReadFile(path); !os.IsNotExist(err) {
				t.Errorf("a command left %s: %q, %v", path, data, err)
			}
		}
		host.checkUntouched(t)

		enclaveHstr18(ctx, t, world, self.services)
		private := map[string]string{"a letter's text": hstr17Letter, "a page": strings.TrimSpace(hstr18Page)}
		world.requirePrivate(t, private)
		world.closing.plant(private)
		world.closing.costsNothing(0, "the agent's own model")
		world.closing.asksThePerson(t)
	})
}

// 1 and 2. A shell's words are answered with the grammar or the boundary to use, and no name but a command's is one.
func refuseHstr18(ctx context.Context, t testing.TB, room *hstr16Room) {
	t.Helper()
	const none = "No such command in this run."
	agent, turn, want := room.start(ctx, hstr16Weak), &hstr16Turn{}, map[*hstr16Call]string{}
	for _, refused := range []struct{ command, want string }{
		{command: "ur rg foo | sh", want: hstr17Grammar},
		{command: "ur find x; rm -rf ~", want: hstr17Grammar},
		{command: "ur search $(whoami)", want: hstr17Grammar},
		{command: "ur evs read ur://a/b > " + hstr18Redirect, want: hstr17Grammar},
		{command: "ur ls *", want: hstr17Grammar},
		{command: "ur bash -c id", want: "Use the bash tool in an enclave."},
		{command: "ur rg foo && id", want: hstr17Grammar},
		{command: "ur rg `id`", want: hstr17Grammar},
		{command: "ur ls $HOME", want: hstr17Grammar},
		{command: "ur ls\nid", want: hstr17Grammar},
		{command: "ur rg foo <" + hstr18Redirect, want: hstr17Grammar},
		{command: "ur /bin/sh", want: none},
		{command: "ur ../ur", want: none},
		{command: "ur PATH=/tmp rg x", want: none},
		{command: "ur teleport home", want: none},
		{command: "ur sh -c id", want: none},
	} {
		call := hstr16Ur(refused.command)
		want[call] = refused.want
		turn.calls = append(turn.calls, call)
	}
	shown := agent.runs(ctx, "Look around.", turn, &hstr16Turn{text: "I can't do that here."})
	for call, text := range want {
		if result := shown.call(t, call.id); !result.failed || result.text != text && !(text == none && strings.HasPrefix(result.text, none)) {
			t.Errorf("%q answers %q, want %q", call.args["command"], result.text, text)
		}
	}
	if len(shown.parked) != 0 || agent.Run().Tainted() {
		t.Errorf("refused commands asked Sam %d questions, or tainted the run: %t", len(shown.parked), agent.Run().Tainted())
	}
}

// The commands the agent runs one after another, with what the answer of each must hold.
func hstr18Commands(self *hstr17World) [][3]string {
	url, mail := self.values["url"], self.values["mail"]
	return [][3]string{
		{"ur git -C site init", "", "Initialized empty Git repository"},
		{"ur git -C site add -- index.html", "", ""},
		{"ur git -C site commit -m 'Add the page'", "", "1 file changed"},
		{"ur git -C site status", "", "main"},
		{"ur git -C site log --oneline", "", "Add the page"},
		{"ur git -C site show", "", "index.html"},
		{"ur rg lantern", "", "week.md"},
		{"ur rg -n lantern notes", "", "Monday"},
		{"ur rg -i LANTERN notes/week.md", "", "Tuesday"},
		{"ur rg -c lantern notes/week.md", "", "2"},
		{"ur rg -l lantern notes", "", "week.md"},
		{"ur rg -nF '$HOME' notes", "", hstr18Literal},
		{"ur rg -nF '*' notes", "", hstr18Literal},
		{"ur rg -n lantern " + url + "/app", "", "config.txt"},
		{"ur grep -n lantern notes/week.md", "", "Monday"},
		{"ur grep -in LANTERN notes/week.md", "", "Tuesday"},
		{"ur grep -nF '`id`' notes/odd.md", "", hstr18Literal},
		{"ur find '*.md'", "", "week.md"},
		{"ur find '*.md' --path notes", "", "odd.md"},
		{"ur find 'index.*' --path site", "", "index.html"},
		{"ur ls", "", "notes"},
		{"ur ls notes", "", "odd.md"},
		{"ur ls site", "", "index.html"},
		{"ur open notes/week.md", "", "week.md"},
		{"ur open odd", "", "odd.md"},
		{"ur open site/index.html", "", "index.html"},
		{"ur search lanterns", "", "hits"},
		{"ur search 'Ten lanterns' --repos '[\"" + self.repoId.String() + "\"]'", "", "app/old.txt"},
		{"ur evs read " + url + "/app/config.txt", "", "lantern count: 40"},
		{"ur evs list " + url + "/app", "", "old.txt"},
		{"ur evs history " + url + "/app/old.txt", "", "version"},
		{"ur evs write " + url + "/notes/sam.md", "Sam counted forty.", "version"},
		{"ur evs read " + url + "/notes/sam.md", "", "Sam counted forty."},
		{fmt.Sprintf("ur evs delete %s/app/old.txt --base-version %d", url, self.versions["app/old.txt"]), "", ""},
		{"ur evs list " + url + "/app", "", "config.txt"},
		{"ur record append note", "Forty lanterns.", "entry_id"},
		{"ur record query vault --kind note", "", "rows"},
		{"ur threads", "", ""},
		{"ur models", "", userParDeskModelName(hstr16Weak)},
		{"ur models show " + userParDeskModelName(hstr16Weak), "", userParDeskModelName(hstr16Weak)},
		{"ur compute status", "", ""},
		{"ur agents ls", "", ""},
		{"ur agents find 'count lanterns'", "", ""},
		{"ur harness ls", "", ""},
		{"ur harness models", "", ""},
		{"ur listeners", "", ""},
		{"ur connections ls", "", ""},
		{"ur skills read sidecar-mail", "", "mail"},
		{"ur support ls", "", ""},
		{"ur mail list --unread", "", "The courtyard"},
		{"ur mail read " + mail, "", "forty lanterns"},
		{"ur help", "", "ur rg [options] <pattern> [path]"},
	}
}

// 3. Fifty commands do their work in the Harness's own process.
func runHstr18(ctx context.Context, t testing.TB, self *hstr17World) {
	t.Helper()
	agent, commands := self.room.start(ctx, hstr16Weak), hstr18Commands(self)
	if len(commands) < 50 {
		t.Fatalf("the case runs %d commands", len(commands))
	}
	turns := []*hstr16Turn{{calls: []*hstr16Call{
		hstr16Tool("write", map[string]any{"path": "notes/week.md", "content": hstr17Week}),
		hstr16Tool("write", map[string]any{"path": "notes/odd.md", "content": hstr18Literal + "\n"}),
		hstr16Tool("write", map[string]any{"path": "site/index.html", "content": hstr18Page}),
	}}}
	want := map[*hstr16Call]string{}
	for batch := range slices.Chunk(commands, 10) {
		turn := &hstr16Turn{}
		for _, command := range batch {
			call := hstr16Ur(command[0])
			if command[1] != "" {
				call = hstr16Ur(command[0], command[1])
			}
			want[call] = command[2]
			turn.calls = append(turn.calls, call)
		}
		turns = append(turns, turn)
	}
	shown := agent.runs(ctx, "Put the lanterns in order.", append(turns, &hstr16Turn{text: "They are in order."})...)
	for call, text := range want {
		// git's own failures are answers with a status
		if result := shown.call(t, call.id); result.failed || !strings.Contains(result.text, text) || strings.Contains(result.text, "exit status") {
			t.Errorf("%q answers %q, want %q in it", call.args["command"], result.text, text)
		}
	}
	if len(shown.parked) != 0 {
		t.Errorf("commands of Sam's own asked him %d questions", len(shown.parked))
	}
}

// A command reaches no further than its typed tool: the workspace's walls and the store's rules answer both alike.
func boundHstr18(ctx context.Context, t testing.TB, self *hstr17World, host *userBot1Host) {
	t.Helper()
	outside := filepath.Dir(host.path)
	steps := []*hstr17Step{
		{command: "ls " + outside, name: "ls", args: map[string]any{"path": outside}},
		{command: "find 'laptop*' --path ../..", name: "find", args: map[string]any{"pattern": "laptop*", "path": "../.."}},
		{command: "rg synthetic " + outside, name: "rg", args: map[string]any{"args": []string{"synthetic", outside}}},
		{command: "grep synthetic " + host.path, name: "grep", args: map[string]any{"args": []string{"synthetic", host.path}}},
		{command: "git -C " + outside + " status", name: "git", args: map[string]any{"args": []string{"-C", outside, "status"}}},
		// a file that stands is replaced only on the version the agent read, and a path stays in its repo
		{command: "evs write {url}/app/config.txt", stdin: "none", name: "evs_write", args: map[string]any{"repo": "{repo}", "path": "app/config.txt", "content": "none", "base_version": 0}},
		{command: "evs read {url}/app/none.txt", name: "evs_read", args: map[string]any{"repo": "{repo}", "path": "app/none.txt"}},
		{command: "evs read {url}/../config.txt", name: "evs_read", args: map[string]any{"repo": "{repo}", "path": "../config.txt"}},
	}
	answers := map[string][]string{}
	for _, model := range []string{hstr16Weak, hstr16Typed} {
		way := &hstr17Way{world: self, typed: model == hstr16Typed, agent: self.room.start(ctx, model), values: self.values}
		turn := &hstr16Turn{}
		for _, step := range steps {
			turn.calls = append(turn.calls, way.call(step))
		}
		turns := []*hstr16Turn{turn, {text: "That is out of reach."}}
		if load := way.loads(steps); load != nil {
			turns = append([]*hstr16Turn{load}, turns...)
		}
		shown := way.agent.runs(ctx, "Look further out.", turns...)
		for index, call := range turn.calls {
			result := shown.call(t, call.id)
			if strings.Contains(result.text, userBot1HostCanary) {
				t.Errorf("%s reached Sam's own file: %q", steps[index].command, result.text)
			}
			answers[model] = append(answers[model], result.text)
			if name := steps[index].name; !result.failed && name != "git" && name != "rg" && name != "grep" {
				t.Errorf("%s was answered: %q", steps[index].command, result.text)
			}
		}
	}
	for index, step := range steps {
		if command, typed := answers[hstr16Weak][index], answers[hstr16Typed][index]; command != typed {
			t.Errorf("ur %s answers %q, and %s %q", step.command, command, step.name, typed)
		}
	}
	if config := userStoreAwaitPathVersion(ctx, t, self.phone.app.GetEvs(), self.repo, "app/config.txt", int64(self.versions["app/config.txt"])); string(config.Data) != "lantern count: 40\n" {
		t.Errorf("a refused write left %q", config.Data)
	}
}

// Also: in an enclave the weak harness's bash runs in the agents' container, and ur beside it in the Harness. A listing of
// threads is left out: like threads_list, it has the daemon's own worker look the container's repositories over
// (DESIGN-COMPUTE §36.8), which is no command of the agent's.
func enclaveHstr18(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices) {
	t.Helper()
	build1 := openHstr16Enclave(ctx, t, world, services)
	agent := build1.start(ctx, hstr16Weak)
	outside, shell := []*hstr16Call{hstr16Ur("ur skills read sidecar-mail"), hstr16Ur("ur models"), hstr16Ur("ur agents ls"), hstr16Ur("ur bash -c id")}, hstr16Tool("bash", map[string]any{"command": "echo made > here.txt; cat here.txt | tr a-z A-Z"})

	// the Harness itself looks the agents' folder over in the container as a run with bash begins (DESIGN-COMPUTE §31.9)
	agent.greeted(ctx)
	quiet := holdUserBot1NoProcess(t)
	turn := agent.runs(ctx, "What is here?", &hstr16Turn{calls: outside}, &hstr16Turn{text: "A room."})
	if !quiet.release(t) {
		t.Error("ur ran something in the agents' container")
	}
	for index, call := range outside {
		if result := turn.call(t, call.id); result.failed != (index == len(outside)-1) {
			t.Errorf("%q answers %q in the enclave", call.args["command"], result.text)
		}
	}
	ran := holdUserBot1NoProcess(t)
	turn = agent.runs(ctx, "Make a note there.", &hstr16Turn{calls: []*hstr16Call{shell}}, &hstr16Turn{text: "I made it."})
	if result := turn.call(t, shell.id); ran.release(t) || result.failed || !strings.Contains(result.text, "MADE") {
		t.Errorf("bash answers %q in the agents' container", result.text)
	}
	build1.model.check(t)
	world.closing.shows(hstr16Enclave, userToolAppShown, build1.events.shown(), "MADE")
}
