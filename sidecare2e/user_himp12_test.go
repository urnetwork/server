//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-12: an enclave runs the ur Harness and no other, over the world of user_enclave_world_test.go. PiG is only the
// source of the goldens this file reads (sidecar/testdata/harness, DESIGN-COMPUTE D-HIMP-7), and none of it runs. The
// device's link opens with `ur harness rpc --manage`, over which the person's terminal starts an agent there, as their
// app does, and reaches those that are open (QD-2088). `ur harness rpc --new` serves a device's own terminal alone
// (TestE2eUserBot5DeskSession).
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The version the enclave's ur was released as, which a release's build names and a test's doesn't.
const himp12Version = "2.0.1"

var himp12Pig = regexp.MustCompile(`(?i)\bpig\b`)

// Members whose value is whatever a tool, a program or a card holds.
var himp12Free = []string{"args", "arguments", "details", "parameters", "data", "sections", "replacement", "statement"}

// What the Harness writes beyond the golden lines: Pi's optional members no golden line holds, and sidecar's own, which
// come after Pi's and which a Pi reader passes over.
var himp12Added = map[string][]string{
	"event":               {"agent", "seq", "enclave"},
	"event/agent_end":     {"check", "checkDetail", "asks", "leftOpen"},
	"event/agent_settled": {"agent", "seq", "enclave", "stopReason"},
	// the id of the entry the session holds the message as, and whether the run did not trust its text
	"event/message_end":  {"entry", "untrusted"},
	"message/user":       {"personMessage", "sidecarQuestionStartsPrompt"},
	"message/assistant":  {"errorMessage", "durationMs", "thinkingLevel", "sidecarUsage"},
	"message/toolResult": {"details", "turnMeter"},
	"entry/session":      {"parentSession"},
	"entry/model_change": {"previousModelId", "changedBy", "harnessSource", "harnessStrength"},
	// who wrote the text of an entry the run did not trust, which an import reads back
	"entry/message": {"untrusted"},
}

// The repository's files as this build was made from them.
func himp12Source(t *testing.T) string {
	t.Helper()
	locate := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	found, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the image recipe: %v", err)
	}
	return strings.TrimSpace(string(found))
}

// Fails if a file of the image recipe, its measured package lists or a module's requirements names PiG. A module's list
// covers every platform it builds for.
func checkHimp12Recipe(t *testing.T, source string) {
	t.Helper()
	read, lists := 0, 0
	for _, root := range []string{"enclave/image", "enclave/container"} {
		err := filepath.WalkDir(filepath.Join(source, root), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			text, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			read += 1
			if himp12Pig.Match(text) || himp12Pig.MatchString(entry.Name()) {
				t.Errorf("the image recipe's %s names PiG", path)
			}
			if entry.Name() == "packages" {
				lists += 1
				if len(strings.Fields(string(text))) == 0 {
					t.Errorf("the measured package list %s is empty", path)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("read the image recipe: %v", err)
		}
	}
	if read == 0 || lists != 2 {
		t.Errorf("the image recipe holds %d files and %d measured package lists, wanted the guest's list and the container's", read, lists)
	}
	for _, module := range []string{"go.mod", "cli/go.mod"} {
		text, err := os.ReadFile(filepath.Join(source, module))
		if err != nil {
			t.Fatal(err)
		}
		if himp12Pig.Match(text) {
			t.Errorf("%s requires PiG", module)
		}
	}
}

// Fails if the ur these tests run was built with a module of PiG's.
func checkHimp12Build(t testing.TB, executable string) {
	t.Helper()
	info, err := buildinfo.ReadFile(executable)
	if err != nil {
		t.Fatalf("read what ur was built from: %v", err)
	}
	if len(info.Deps) == 0 {
		t.Error("ur names no module it was built from")
	}
	for _, module := range info.Deps {
		if himp12Pig.MatchString(module.Path) || module.Replace != nil && himp12Pig.MatchString(module.Replace.Path) {
			t.Errorf("ur was built with %s", module.Path)
		}
	}
}

// One JSON object's member names in order, and their values.
func himp12Members(raw json.RawMessage) ([]string, map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, nil, fmt.Errorf("no object: %s", raw)
	}
	names, values := []string{}, map[string]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, nil, err
		}
		name, value := token.(string), json.RawMessage{}
		if err := decoder.Decode(&value); err != nil {
			return nil, nil, err
		}
		names, values[name] = append(names, name), value
	}
	return names, values, nil
}

// Visits every object of raw with its kind: an event's, entry's, line's or block's type or a message's role is part of
// it, and any other object's kind is the member that holds it.
func himp12Walk(kind string, raw json.RawMessage, visit func(kind string, names []string)) error {
	raw = bytes.TrimSpace(raw)
	switch {
	case bytes.HasPrefix(raw, []byte("[")):
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return err
		}
		for _, item := range items {
			if err := himp12Walk(kind, item, visit); err != nil {
				return err
			}
		}
	case bytes.HasPrefix(raw, []byte("{")):
		names, values, err := himp12Members(raw)
		if err != nil {
			return err
		}
		for _, by := range []string{"role", "type"} {
			var value string
			if json.Unmarshal(values[by], &value) == nil && value != "" {
				kind += "/" + value
				break
			}
		}
		visit(kind, names)
		for _, name := range names {
			inner := name
			switch name {
			case "messages", "toolResults":
				inner = "message"
			case "content":
				inner = "block"
			}
			if slices.Contains(himp12Free, name) {
				continue
			}
			if err := himp12Walk(inner, values[name], visit); err != nil {
				return err
			}
		}
	}
	return nil
}

// The member names of each kind of object in golden files, one list for each time a golden line holds it.
type himp12Goldens map[string][][]string

// Reads golden lines, each an object of kind.
func readHimp12Goldens(t *testing.T, source string, kind string, name string) himp12Goldens {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(source, "testdata/harness", name))
	if err != nil {
		t.Fatal(err)
	}
	goldens := himp12Goldens{}
	for line := range strings.Lines(string(text)) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if err := himp12Walk(kind, json.RawMessage(line), func(kind string, names []string) {
			goldens[kind] = append(goldens[kind], names)
		}); err != nil {
			t.Fatalf("read a line of %s: %v", name, err)
		}
	}
	return goldens
}

// Fails unless raw has the goldens' shape: each object holds the members every golden of its kind holds, and no member
// the goldens and himp12Added don't name. An event's and an RPC line's stand in the goldens' order too. An exported
// entry's don't: the record keeps each entry as RFC 8785 JSON, whose members are sorted (DESIGN-COMPUTE §24.5), and the
// export writes it as kept. Answers raw's own kind.
func (self himp12Goldens) check(t testing.TB, kind string, raw json.RawMessage) string {
	t.Helper()
	own, ordered := "", kind != "entry"
	if err := himp12Walk(kind, raw, func(kind string, names []string) {
		if own == "" {
			own = kind
		}
		lines := self[kind]
		if len(lines) == 0 {
			return
		}
		base, _, _ := strings.Cut(kind, "/")
		known := slices.Concat(himp12Added[base], himp12Added[kind])
		for _, golden := range lines {
			known = append(known, golden...)
			theirs := slices.DeleteFunc(slices.Clone(golden), func(name string) bool { return !slices.Contains(names, name) })
			ours := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !slices.Contains(golden, name) })
			if ordered && !slices.Equal(theirs, ours) {
				t.Errorf("a %s has its members in the order %v, and Pi's %v", kind, ours, theirs)
			}
		}
		for _, name := range lines[0] {
			always := !slices.ContainsFunc(lines, func(golden []string) bool { return !slices.Contains(golden, name) })
			if always && !slices.Contains(names, name) {
				t.Errorf("a %s has no %s: %v", kind, name, names)
			}
		}
		for _, name := range names {
			if !slices.Contains(known, name) {
				t.Errorf("a %s has %s, which no golden has", kind, name)
			}
		}
	}); err != nil {
		t.Errorf("read a %s: %v", kind, err)
	}
	return own
}

// A management session at an enclave's own Harness, whose lines the test reads and writes itself. The link stands where
// the enclave's SSH server puts the channel whose signed origin it verified (sidecar/ssh_device_attach.go).
type himp12Link struct {
	link   sidecar.HarnessAttachLink
	reader *bufio.Reader
	ended  chan error
}

// A link from one device to the enclave's own Harness, which refuses every other peer.
func openHimp12Link(ctx context.Context, t testing.TB, enclave *sidecar.Sidecar, device sidecar.Id) *himp12Link {
	t.Helper()
	harness, err := enclave.Harness()
	if err != nil {
		t.Fatalf("the enclave's Harness: %v", err)
	}
	server, err := sidecar.NewHarnessRpcServer(harness, func(_ context.Context, _ sidecar.HarnessAttachLink, peer sidecar.Id, target *sidecar.Harness) error {
		if peer != device || target != harness {
			return sidecar.ErrHarnessRpcRefused
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	near, far := sidecar.NewHarnessAttachPipe(&sidecar.HarnessAttachHeader{
		SidecarId: device, Mode: sidecar.HarnessAttachModeCarried, Origin: sidecar.HarnessPersonOrigin(),
	}, nil)
	self := &himp12Link{link: near, reader: bufio.NewReader(near), ended: make(chan error, 1)}
	go func() { self.ended <- server.ServeManage(ctx, far) }()
	context.AfterFunc(ctx, func() { near.Close() })
	t.Cleanup(func() { near.Close() })
	return self
}

// Sends one line and answers the line that comes back.
func (self *himp12Link) ask(t testing.TB, line map[string]any) (json.RawMessage, *sidecar.HarnessRpcResponse) {
	t.Helper()
	if _, err := io.WriteString(self.link, userBot4Json(t, line)+"\n"); err != nil {
		t.Fatalf("send %v to the enclave's Harness: %v", line["type"], err)
	}
	answered, err := self.reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("the enclave's Harness answered %v with %q, %v", line["type"], answered, err)
	}
	response, err := sidecar.ParseHarnessRpcResponse(bytes.TrimSpace(answered))
	if err != nil {
		t.Fatalf("read the answer to %v: %v", line["type"], err)
	}
	return answered, response
}

// Whether said, ur's answer to ur harness rpc --harness pig, names the option it doesn't have and then the forms it has,
// none of which holds that option.
func himp12NoSuchOption(said string) bool {
	refusal, usage, found := strings.Cut(said, "Usage:")
	return found && strings.Contains(refusal, "ur harness rpc has no option --harness") && strings.Contains(usage, "ur harness rpc --manage") &&
		!strings.Contains(usage, "--harness")
}

// The hello a device sends that wants a harness.
func himp12Hello(harness string) map[string]any {
	hello := sidecar.NewHarnessRpcHelloArgs(sidecar.HarnessRpcModeManage, harness)
	return map[string]any{"id": "hello", "type": sidecar.HarnessRpcHello, "version": hello.Version, "pi": hello.Pi, "mode": hello.Mode, "harness": hello.Harness}
}

// Answers `ur harness export` at a desk, as ur daemon does (sidecar/cli/cmd_harness_history.go).
func registerHimp12Export(t testing.TB, desk *userToolDesk) {
	t.Helper()
	method := userTeeOfferMethod(sidecar.HarnessDaemonMethodExport, true, func(ctx context.Context, params *sidecar.HarnessExportParams) (any, error) {
		args := &sidecar.SessionPiExportArgs{RunId: params.Run, Confirmed: true}
		if spool, err := desk.core.Spool(); err == nil {
			args.Redactor = spool.Redactor()
		}
		exported, err := desk.record.SessionPiExport().Export(ctx, args)
		if err != nil {
			return nil, err
		}
		return sidecar.HarnessExportReplyOf(exported), nil
	})
	if err := desk.daemon.RegisterMethod(method); err != nil {
		t.Fatalf("answer ur harness export at the desk: %v", err)
	}
}

// The events a terminal printed, one a line.
func himp12Events(t testing.TB, shown string) []json.RawMessage {
	t.Helper()
	events := []json.RawMessage{}
	for line := range strings.Lines(shown) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "{") {
			if !json.Valid([]byte(line)) {
				t.Errorf("the terminal printed a line that is no event: %s", line)
				continue
			}
			events = append(events, json.RawMessage(line))
		}
	}
	return events
}

// HIMP-12 from the image's recipe to agents opened in the enclave from Dana's terminal and her app.
func TestE2eUserHimp12(t *testing.T) {
	qualification := readUserToolQualification(t, "HIMP-12")
	source := himp12Source(t)
	// 1. nothing the image or ur is made from is PiG
	checkHimp12Recipe(t, source)
	eventGoldens := readHimp12Goldens(t, source, "event", "pi-1.5.0/events.jsonl")
	entryGoldens := readHimp12Goldens(t, source, "entry", "pi-1.5.0/entries.jsonl")
	lineGoldens := readHimp12Goldens(t, source, "line", "rpc/responses.jsonl")

	settings := newUserEncSettings("dana-himp12")
	closing := newCaseClose(t, "HIMP-12", nil)
	settings.ConfigureWorld = closing.join
	settings.Measured, settings.Models, settings.Timeout = newUserTeeEnclaves(t), userEncWideModels(), 9*time.Minute
	// a host is asked once an interval, and one asked before the configuration moved reads unknown until the next
	// (DESIGN-COMPUTE §7.10, QD-1416)
	settings.Computer = func(settings *sidecar.SidecarSettings) {
		settings.Ssh.RemoteHarnessProbeInterval = 200 * time.Millisecond
	}
	settings.Guest = func(guest *sidecar.SidecarSettings) { guest.AppVersion = himp12Version }
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const (
			name   = "dev"
			ask    = "Quince canary: which machine are you on?"
			answer = "I am on the quince canary machine, dev."
			hosts  = "Which harnesses do I have?"
			listed = "One, on dev."
		)
		world.public.expectImportWindows(closing)
		desk, client := world.desk, world.registerAgents(ctx, t)
		checkHimp12Build(t, desk.cli.executable)
		registerHimp12Export(t, desk)
		room, _ := world.create(ctx, t, name, false, "--egress=auto")
		world.expectRoomEnds(closing, room)
		world.openEdge(ctx, t, room)
		world.measure(ctx, t, room)
		par15RegisterSsh(t, ctx, desk.core)
		link := world.reach(ctx, t, room, desk.core)
		if err := os.WriteFile(room.path("bin/quincewhere"), []byte("#!/bin/sh\necho 'quince canary machine'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		phone := world.manage(ctx, t, room, name)

		// 2. Nothing runs in the enclave yet, so Dana's own terminal starts her first agent there, on a model of the
		// enclave's own, and leaves it open.
		started := desk.cli.converse(ctx, []userFlAnswer{
			{question: "Attach to an existing session on enclave", reply: "y"},
			{question: "No agent is open there. Name one to start", until: "or press Enter to leave: ", reply: "builder"},
			{question: `Model "` + userImportRoomModelName + `"`, until: "Enter the model to start it on: ", reply: userImportRoomModelName},
			{question: `Start agent "builder" on model "` + userImportRoomModelName + `" at enclave:` + name + "?", until: "or press Enter to leave: ", reply: "Do what Dana asks of you."},
			{question: "Attached to remote agent ", until: "Type /help for commands.", reply: "/quit"},
		}, "harness", "--enclave="+name, "--json")
		if started.err != nil {
			t.Fatalf("start an agent in %s from the terminal: %v\n%s", name, started.err, started.output)
		}
		_, builder, _ := strings.Cut(started.output, "Attached to remote agent ")
		builder, _, _ = strings.Cut(builder, ".")
		if id, err := sidecar.ParseId(builder); err != nil || phone.run(t, id.String()).Tainted() {
			t.Fatalf("the terminal attached to %q: %v", builder, err)
		}
		phone.read[builder] = 0
		phone.follow(ctx, t)
		world.awaitEnclaveAgent(ctx, t, client, room, "builder")
		agents := map[string]string{"builder": builder}
		for _, agent := range []string{"linter", "writer"} {
			agents[agent] = phone.launch(ctx, t, agent)
			world.awaitEnclaveAgent(ctx, t, client, room, agent)
		}

		// The terminal attaches again, and the enclave's Harness answers and runs the agent it left open.
		if err := phone.model.Script(append(
			userEncPlannedCalls(t, &computetest.ScriptedMatch{AfterUserText: ask}, "Name the machine", parDeskCall(t, "where", "bash", map[string]any{"command": "quincewhere"})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "where"}, answer),
		)...); err != nil {
			t.Fatal(err)
		}
		dials := link.count()
		shown := desk.cli.converse(ctx, []userFlAnswer{
			{question: "Attach to an existing session on enclave", reply: "y"},
			{question: agents["writer"], until: "Enter the id to attach to: ", reply: agents["builder"]},
			{question: "Attached to remote agent " + agents["builder"], until: "Type /help for commands.", reply: ask},
			{question: answer, until: `"type":"` + string(sidecar.HarnessEventAgentSettled) + `"`, reply: "/quit"},
		}, "harness", "--enclave="+name, "--json")
		if shown.err != nil {
			t.Fatalf("attach to %s: %v\n%s", name, shown.err, shown.output)
		}
		if link.count() == dials {
			t.Error("the terminal attached with no link to the enclave")
		}
		for agent, id := range agents {
			if !strings.Contains(shown.output, id) {
				t.Errorf("the enclave did not offer its agent %s", agent)
			}
		}
		if turn := phone.awaitTurn(ctx, t, agents["builder"]); turn.answer != answer || turn.call(t, "where").failed {
			t.Errorf("the enclave's agent answered %q after %s", turn.answer, turn.call(t, "where").text)
		}

		// Its container ran what the agent asked for and nothing else but the Harness's own looks, which start no program:
		// a fixed command that lists what is there (DESIGN-COMPUTE §31.9), and bash reading the agent's command for its
		// grammar (-n). No harness is a process there.
		commands := []string{}
		for _, run := range room.system.started() {
			if !strings.Contains(run.command, "compgen -c | sort -u") && !strings.HasPrefix(run.command, "/bin/bash -n -c ") {
				commands = append(commands, run.command)
			}
		}
		if len(commands) != 1 || !strings.Contains(commands[0], "quincewhere") {
			t.Errorf("the agents' container ran %q before Dana started anything there", commands)
		}

		// A device that asks for PiG is refused, at the link and at each command line, and the ur Harness answers.
		refusing := openHimp12Link(ctx, t, room.room.guest.Sidecar(), desk.core.Identity().SidecarId)
		line, refused := refusing.ask(t, himp12Hello("pig"))
		lineGoldens.check(t, "line", line)
		if refused.Success || !strings.Contains(refused.Error, `harness "pig", this end "ur"`) {
			t.Errorf("a hello that wants PiG was answered %s", line)
		}
		if err := <-refusing.ended; !errors.Is(err, sidecar.ErrHarnessRpcHandshake) {
			t.Errorf("the session of a hello that wants PiG ended as %v", err)
		}
		if stdout, stderr, err := desk.run(ctx, "harness", "rpc", "--harness", "pig"); err == nil || stdout != "" || !himp12NoSuchOption(stderr) {
			t.Errorf("ur harness rpc --harness pig on the desk: %v\n%s%s", err, stdout, stderr)
		}
		there := desk.cli.converse(ctx, []userFlAnswer{{question: "Connect as agent to", reply: "y"}}, "ssh", name, "ur harness rpc --harness pig")
		if there.err == nil || !himp12NoSuchOption(there.output) {
			t.Errorf("ur harness rpc --harness pig in %s: %v\n%s", name, there.err, there.output)
		}
		managed := openHimp12Link(ctx, t, room.room.guest.Sidecar(), desk.core.Identity().SidecarId)
		line, greeted := managed.ask(t, himp12Hello(sidecar.HarnessRpcHarnessUr))
		lineGoldens.check(t, "line", line)
		theirs := &sidecar.HarnessRpcHelloArgs{}
		if !greeted.Success || json.Unmarshal(greeted.Data, theirs) != nil || theirs.Harness != "ur" || theirs.Pi != sidecar.HarnessRpcPiVersion {
			t.Errorf("the enclave's Harness greeted the device with %s", line)
		}
		// the management session reaches every agent of the enclave's Harness
		line, listing := managed.ask(t, map[string]any{"id": "agents", "type": sidecar.HarnessRpcListAgents})
		lineGoldens.check(t, "line", line)
		reached, rows := map[string]string{}, &sidecar.HarnessManageListReply{}
		if err := json.Unmarshal(listing.Data, rows); err != nil {
			t.Errorf("read the management session's list %s: %v", line, err)
		}
		for _, row := range rows.Agents {
			reached[row.Name] = row.Id.String()
		}
		if !listing.Success || len(rows.Agents) != len(agents) {
			t.Errorf("the management session lists %s", line)
		}
		for agent, id := range agents {
			if reached[agent] != id {
				t.Errorf("the management session reaches %s as %q, wanted %s", agent, reached[agent], id)
			}
		}
		line, failed := managed.ask(t, map[string]any{"id": "tree", "type": "get_tree"})
		lineGoldens.check(t, "line", line)
		if failed.Success {
			t.Errorf("a command this link does not serve was answered %s", line)
		}
		managed.link.Close()
		if err := <-managed.ended; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, sidecar.ErrHarnessRpcClosed) {
			t.Errorf("the management session ended as %v", err)
		}

		// 3. The run's events and its exported session are Pi's, member for member.
		events, seen := himp12Events(t, shown.output), map[string]int{}
		for _, raw := range events {
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal(raw, event); err != nil || event.Enclave != "enclave:"+name || event.Agent != agents["builder"] || event.Seq == 0 {
				t.Errorf("the terminal printed an event of another agent: %s, %v", raw, err)
				continue
			}
			if !sidecar.HarnessEventTypeRegistered(event.Type) {
				t.Errorf("the enclave sent a %s, which is no event of ur's", event.Type)
			}
			seen[eventGoldens.check(t, "event", raw)] += 1
		}
		for _, want := range []sidecar.HarnessEventType{
			sidecar.HarnessEventAgentStart, sidecar.HarnessEventTurnStart, sidecar.HarnessEventMessageStart, sidecar.HarnessEventMessageUpdate,
			sidecar.HarnessEventMessageEnd, sidecar.HarnessEventToolExecutionStart, sidecar.HarnessEventToolExecutionEnd,
			sidecar.HarnessEventTurnEnd, sidecar.HarnessEventAgentEnd, sidecar.HarnessEventAgentSettled,
		} {
			if seen["event/"+string(want)] == 0 {
				t.Errorf("the run showed no %s in %v", want, seen)
			}
		}
		runId := phone.run(t, agents["builder"]).Id()
		world.requireHistory(ctx, t, runId, answer)
		awaitPassiveVaultT3(t, ctx, "the desk to hold the enclave's run", func(step context.Context) (bool, error) {
			view, err := desk.record.SessionReader().Open(step, world.vaultId, runId)
			if err != nil {
				return false, step.Err()
			}
			return slices.ContainsFunc(view.Nodes, func(node *sidecar.SessionReadNode) bool {
				return node.Body != nil && bytes.Contains(node.Body.GetItem(), []byte(answer))
			}), nil
		})
		path := filepath.Join(t.TempDir(), "dev.jsonl")
		if exported := desk.cli.converse(ctx, []userFlAnswer{{question: "Export run " + runId.String() + " as a Pi session", reply: "y"}},
			"harness", "export", runId.String(), "--out="+path); exported.err != nil {
			t.Fatalf("ur harness export: %v\n%s", exported.err, exported.output)
		}
		session, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		kinds := map[string]int{}
		for line := range strings.Lines(string(session)) {
			kind := entryGoldens.check(t, "entry", json.RawMessage(line))
			if len(entryGoldens[kind]) == 0 {
				t.Errorf("the exported session holds a %s, which is no entry of Pi's: %s", kind, line)
			}
			if kinds[kind] += 1; len(kinds) == 1 && kind != "entry/session" {
				t.Errorf("the exported session begins with a %s", kind)
			}
		}
		if kinds["entry/session"] != 1 || kinds["entry/message"] < 4 || !strings.Contains(string(session), answer) || !strings.Contains(string(session), "quincewhere") {
			t.Errorf("the exported session holds %v:\n%s", kinds, session)
		}

		// Her bot's list names the ur Harness alone, with its version and whether its link is up, which only a live list
		// asks. The names of her own hosts stand between the markers and taint no run (DESIGN-COMPUTE §7.10).
		for _, host := range []*sidecar.Sidecar{room.room.guest.Sidecar(), world.phone.app.Core()} {
			id := host.Identity().SidecarId.String()
			desk.model.own = append(desk.model.own, "Harness "+id, "agent card by "+id)
		}
		scout := desk.newAgent(ctx, "scout", sidecar.AgentToolWorkPlan, sidecar.HarnessToolList)
		desk.script(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: hosts}, parDeskCall(t, "hosts", sidecar.HarnessToolList, map[string]any{"live": true})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "hosts"}, listed),
		)...)
		list := desk.prompt(ctx, scout, hosts).call(t, "hosts")
		if want := regexp.MustCompile(`enclave ` + name + ` \(running, allowed\), harness ur ` + regexp.QuoteMeta(himp12Version) + `, link up`); list.failed || !want.MatchString(list.text) || himp12Pig.MatchString(list.text) {
			t.Errorf("harness_list answered\n%s", list.text)
		}
		if count := strings.Count(list.text, "harness "); count != strings.Count(list.text, "harness ur") {
			t.Errorf("harness_list names a harness that is not ur:\n%s", list.text)
		}

		phone.check(t)
		phone.view.Unmanage(phone.harness)
		qualification.interruptRead(ctx, t, world.World, world.phoneRecord.SessionReader(), world.vaultId, runId)
		world.requireHistory(ctx, t, runId, answer)
		userEncShowed(closing, "laptop", "ur harness --enclave", shown.output, map[string]string{"prompt": "Quince canary", "command": "quincewhere"})
		userEncShowed(closing, "laptop", "the exported session", string(session), map[string]string{"answer": "quince canary machine"})
		userEncShowed(closing, "laptop", "harness_list", list.text, nil)
		closing.Screens().Says("laptop", "harness_list", "harness ur "+himp12Version)
		userEncShowed(closing, "phone", "the enclave's agent's history", world.historyText(ctx, t, runId), map[string]string{"prompt": "Quince canary"})
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}
