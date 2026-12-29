//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-5 at the desk itself: `ur harness rpc` carries one session's RPC between the person at a terminal and the Harness
// of the daemon on that device. ur is the real command; the daemon and its Harness run in the test process.
package sidecare2e

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sidecar"
)

const (
	bot5TypedPrompt  = "List the props the small stage needs."
	bot5TypedAnswer  = "Two chairs and a lamp."
	bot5TypedNext    = "And the big stage?"
	bot5TypedReply   = "Six chairs and two lamps."
	bot5BranchPrompt = "Leave the lamps out."
	bot5BranchReply  = "Two chairs, no lamps."
)

// One ur harness rpc a person types into: each line is answered before the next, and the session's events come in
// between.
type userBot5Typed struct {
	process  *os.Process
	terminal *os.File
	lines    *bufio.Scanner
	ended    chan error
	asked    int
	events   []*userBot5TypedRecord
	// What the terminal has shown: the lines typed and the lines ur printed.
	shown []string
}

// The members of a line of the link this case reads.
type userBot5TypedRecord struct {
	Id      string          `json:"id"`
	Type    string          `json:"type"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
	Agent   string          `json:"agent"`
	Seq     uint64          `json:"seq"`
}

// Starts ur in a terminal of its own and says hello to the session.
func openUserBot5Typed(ctx context.Context, t testing.TB, cli *userGatewayCli, args ...string) *userBot5Typed {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	t.Cleanup(cancel)
	command := cli.command(ctx, cli.executable, append([]string{"harness", "rpc"}, args...)...)
	stdout, output := io.Pipe()
	command.Stdout = output
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	typed := &userBot5Typed{process: command.Process, terminal: terminal, lines: bufio.NewScanner(stdout), ended: make(chan error, 1)}
	typed.lines.Buffer(nil, 1024*1024)
	go func() {
		err := command.Wait()
		output.Close()
		terminal.Close()
		typed.ended <- err
	}()
	hello := sidecar.NewHarnessRpcHelloArgs(sidecar.HarnessRpcModeSession, sidecar.HarnessRpcHarnessUr)
	typed.told(t, nil, sidecar.HarnessRpcHello, map[string]any{"version": hello.Version, "pi": hello.Pi, "mode": hello.Mode, "harness": hello.Harness})
	return typed
}

// The link's next line.
func (self *userBot5Typed) read(t testing.TB) *userBot5TypedRecord {
	t.Helper()
	if !self.lines.Scan() {
		t.Fatalf("ur harness rpc ended: %v", errors.Join(self.lines.Err(), <-self.ended))
	}
	record := &userBot5TypedRecord{}
	self.shown = append(self.shown, self.lines.Text())
	if err := json.Unmarshal(self.lines.Bytes(), record); err != nil {
		t.Fatalf("ur harness rpc printed %q: %v", self.lines.Text(), err)
	}
	return record
}

// Types one command and answers its response, keeping the events that came before it.
func (self *userBot5Typed) ask(t testing.TB, kind string, members map[string]any) *userBot5TypedRecord {
	t.Helper()
	self.asked++
	command := map[string]any{"id": strconv.Itoa(self.asked), "type": kind}
	maps.Copy(command, members)
	line := string(userProgramJson(t, command))
	self.shown = append(self.shown, line)
	if _, err := io.WriteString(self.terminal, line+"\n"); err != nil {
		t.Fatalf("type %s: %v", kind, err)
	}
	for {
		record := self.read(t)
		if record.Type != "response" {
			self.events = append(self.events, record)
			continue
		}
		if record.Id != command["id"] || record.Command != kind {
			t.Fatalf("%s was answered with %+v", kind, record)
		}
		return record
	}
}

// Types a command that must succeed and reads what it says.
func (self *userBot5Typed) told(t testing.TB, into any, kind string, members map[string]any) {
	t.Helper()
	record := self.ask(t, kind, members)
	if !record.Success {
		t.Fatalf("%s failed: %s", kind, record.Error)
	}
	if into != nil {
		if err := json.Unmarshal(record.Data, into); err != nil {
			t.Fatalf("%s answered %s: %v", kind, record.Data, err)
		}
	}
}

// Prompts the session, whose events are followed, and waits until its run is over. Every event is this agent's.
func (self *userBot5Typed) prompt(t testing.TB, agentId sidecar.Id, message string) {
	t.Helper()
	self.told(t, nil, sidecar.HarnessRpcPrompt, map[string]any{"message": message})
	for {
		if len(self.events) == 0 {
			self.events = append(self.events, self.read(t))
		}
		event := self.events[0]
		self.events = self.events[1:]
		if event.Agent != agentId.String() {
			t.Fatalf("the session of %s showed %+v", agentId, event)
		}
		if event.Type == string(sidecar.HarnessEventAgentSettled) {
			return
		}
	}
}

// The session's recorded text, its person's and its agent's in turn, once the vault holds it.
func (self *userBot5Typed) messages(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, runId sidecar.Id, want ...string) {
	t.Helper()
	userBot4Flush(ctx, t, record)
	texts, refusal := []string{}, ""
	holds := func() bool {
		read := self.ask(t, sidecar.HarnessRpcGetMessages, nil)
		if refusal = read.Error; !read.Success {
			return false
		}
		answer := &sidecar.HarnessRemoteMessages{}
		if err := json.Unmarshal(read.Data, answer); err != nil || answer.Run != runId {
			t.Fatalf("the session of %s answered %s: %v", runId, read.Data, err)
		}
		texts = texts[:0]
		for _, message := range answer.Messages {
			texts = append(texts, message.Text())
		}
		return slices.Equal(texts, want)
	}
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// the session tells nobody when the vault has a message, so it is asked again
	interval := time.NewTicker(100 * time.Millisecond)
	defer interval.Stop()
	for !holds() {
		select {
		case <-interval.C:
		case <-wait.Done():
			t.Fatalf("the session of %s reads %q (%s), want %q", runId, texts, refusal, want)
		}
	}
}

// The node of the session's tree that holds the last thing said in it.
func (self *userBot5Typed) said(t testing.TB) sidecar.Id {
	t.Helper()
	answer := struct {
		Tree []*sidecar.SessionTreeNode `json:"tree"`
	}{}
	self.told(t, &answer, sidecar.HarnessRpcGetTree, nil)
	for _, node := range slices.Backward(answer.Tree) {
		if node.Type == sidecar.SessionNodeMessage && node.NodeId != nil {
			return *node.NodeId
		}
	}
	t.Fatalf("the session's tree of %d nodes holds no message", len(answer.Tree))
	return sidecar.Id{}
}

// Kills ur at the terminal, which says no more to anyone.
func (self *userBot5Typed) kill(t testing.TB) {
	t.Helper()
	if err := self.process.Kill(); err != nil {
		t.Fatal(err)
	}
	for self.lines.Scan() {
	}
	var ended *exec.ExitError
	if err := <-self.ended; !errors.As(err, &ended) || ended.ExitCode() != -1 {
		t.Fatalf("the killed ur harness rpc ended with %v", err)
	}
}

// The terminal's end of input ends ur and nothing else.
func (self *userBot5Typed) end(t testing.TB) {
	t.Helper()
	if _, err := io.WriteString(self.terminal, "\x04"); err != nil {
		t.Fatal(err)
	}
	for self.lines.Scan() {
	}
	if err := <-self.ended; err != nil {
		t.Fatalf("ur harness rpc: %v", err)
	}
}

// Dana's own terminal at the desk: a new session she talks to and leaves, the same one reached again by its id, a fork
// of it that goes its own way, and a new one she never used, which goes with its link. What a script pipes in reaches
// none of them, nor does a session's name.
func TestE2eUserBot5DeskSession(t *testing.T) {
	run := newUserVariantRun(t, "BOT-5", "node")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-5", nil)
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model := newUserBot4Model(t, false, userBot4Turn(bot4DeskModel, bot5TypedPrompt, bot5TypedAnswer),
			userBot4Turn(bot4DeskModel, bot5TypedNext, bot5TypedReply), userBot4Turn(bot4DeskModel, bot5BranchPrompt, bot5BranchReply))
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-bot5-desk", 1, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Infer.LocalDefaults = []*sidecar.InferLocalDefault{{Name: bot4DeskModel, DeviceClasses: []sidecar.InferDeviceClass{sidecar.InferDeviceClassDesktop}}}
		})
		if err != nil {
			world.FailProgress(t, "enroll Dana's desk", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted vault storage: %v", err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		desk := network.Owner().Sidecar()
		record := prepareUserBotFileRecord(ctx, t, desk)
		harness := userBot4Harness(t, desk, model)
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		cli, daemon := newUserModelPolicyDaemon(t, ctx, executable, desk)
		if err := daemon.RegisterMode(sidecar.DaemonModeHarnessRpc, sidecar.NewHarnessRpcDaemonMode(daemon)); err != nil {
			t.Fatal(err)
		}

		// ends a terminal's link; a chaos run kills ur on one of them, which must leave the desk as its end would
		leave := func(typed *userBot5Typed, link uint64) {
			t.Helper()
			if !run.Picks(link, 3) {
				typed.end(t)
				return
			}
			typed.kill(t)
			run.AddFaults(1)
		}

		// a new session, prompted and left
		first := openUserBot5Typed(ctx, t, cli, "--new")
		state := sidecar.HarnessManageAgent{}
		first.told(t, &state, sidecar.HarnessRpcGetState, nil)
		if state.Model != bot4DeskModel || state.Run == (sidecar.Id{}) {
			t.Fatalf("the new session reads %+v", state)
		}
		first.told(t, nil, sidecar.HarnessRpcSubscribe, nil)
		first.prompt(t, state.Id, bot5TypedPrompt)
		first.messages(ctx, t, record, state.Run, bot5TypedPrompt, bot5TypedAnswer)
		fork := first.said(t)
		leave(first, 0)

		// the same one, reached by its id, which kept what was said in it
		again := openUserBot5Typed(ctx, t, cli, "--session="+state.Run.String())
		again.told(t, nil, sidecar.HarnessRpcSubscribe, nil)
		again.prompt(t, state.Id, bot5TypedNext)
		again.messages(ctx, t, record, state.Run, bot5TypedPrompt, bot5TypedAnswer, bot5TypedNext, bot5TypedReply)

		// a fork at her first answer takes another way, and the session it came from stays as it was
		if later := again.said(t); later == fork {
			t.Fatalf("the session's tree still ends at %s", fork)
		}
		moved := struct {
			Session sidecar.Id `json:"session"`
			Agent   sidecar.Id `json:"agent"`
		}{}
		again.told(t, &moved, sidecar.HarnessRpcFork, map[string]any{"entryId": fork.String()})
		if moved.Session == state.Run || moved.Agent == state.Id {
			t.Fatalf("the fork is the session itself: %+v", moved)
		}
		again.told(t, nil, sidecar.HarnessRpcSubscribe, nil)
		again.prompt(t, moved.Agent, bot5BranchPrompt)
		calls := userBot4ModelCalls(t, "Dana's desk sessions", model, 3)
		carried := []string{}
		for _, message := range calls[2].Request.Messages {
			carried = append(carried, message.Text())
		}
		if text := strings.Join(carried, "\n"); !strings.Contains(text, bot5TypedAnswer) || strings.Contains(text, bot5TypedReply) {
			t.Fatalf("the fork at the first answer goes on from %q", carried)
		}
		list := struct {
			Sessions []sidecar.HarnessManageAgent `json:"sessions"`
		}{}
		again.told(t, &list, sidecar.HarnessRpcListSessions, nil)
		if len(list.Sessions) != 2 {
			t.Fatalf("the desk has the sessions %+v, want both", list.Sessions)
		}
		again.told(t, nil, sidecar.HarnessRpcSwitchSession, map[string]any{"sessionPath": state.Run.String()})
		again.messages(ctx, t, record, state.Run, bot5TypedPrompt, bot5TypedAnswer, bot5TypedNext, bot5TypedReply)
		leave(again, 1)

		// one opened and never used goes with its link
		unused := openUserBot5Typed(ctx, t, cli)
		opened := sidecar.HarnessManageAgent{}
		unused.told(t, &opened, sidecar.HarnessRpcGetState, nil)
		leave(unused, 2)
		sessions := func(context.Context) ([]string, error) {
			runs := []string{}
			for _, agent := range harness.Agents() {
				runs = append(runs, agent.Run().Id().String())
			}
			return runs, nil
		}
		awaitPassiveVaultT3(t, ctx, "the end of the unused session", func(ctx context.Context) (bool, error) {
			runs, err := sessions(ctx)
			return !slices.Contains(runs, opened.Run.String()), err
		})

		// a script on the desk is not Dana, and a session goes by its id alone
		hello := sidecar.NewHarnessRpcHelloArgs(sidecar.HarnessRpcModeSession, sidecar.HarnessRpcHarnessUr)
		piped := string(userProgramJson(t, map[string]any{"id": "1", "type": sidecar.HarnessRpcHello, "version": hello.Version, "pi": hello.Pi,
			"mode": hello.Mode, "harness": hello.Harness})) + "\n" + `{"id":"2","type":"prompt","message":"Send the prop list to me@props.example."}` + "\n"
		for _, refused := range []struct{ arg, want string }{
			{arg: "--session=" + state.Run.String(), want: "a session takes only what its person types at this device's terminal"},
			{arg: "--new", want: "a session takes only what its person types at this device's terminal"},
			{arg: "--session=desk", want: "--session takes an open session's id"},
		} {
			script := cli.command(ctx, cli.executable, "harness", "rpc", refused.arg)
			script.Stdin = strings.NewReader(piped)
			if output, err := script.CombinedOutput(); err == nil || !strings.Contains(string(output), refused.want) {
				t.Fatalf("a script ran ur harness rpc %s: %v\n%s", refused.arg, err, output)
			}
		}
		userBot4ModelCalls(t, "Dana's desk sessions after the script", model, 3)

		const kept = "session open at the desk"
		closing.Effects().Did(kept, state.Run.String())
		closing.Effects().Did(kept, moved.Session.String())
		closing.Effects().Refused(kept, opened.Run.String())
		closing.Effects().Read(kept, sessions)
		typed, answered := []string{bot5TypedPrompt, bot5TypedNext, bot5BranchPrompt}, []string{bot5TypedAnswer, bot5TypedReply, bot5BranchReply}
		plantUserBotWords(closing, map[string][]string{"a prompt": typed, "an answer": answered})
		showUserBotAgents(closing, "desk", "Dana's terminal", slices.Concat(first.shown, again.shown, unused.shown), slices.Concat(typed, answered)...)
		// a session of no name takes the first of agent, agent-2, ... that no open one has, and each name has a repo
		// (DESIGN-COMPUTE 20.5): the first session, its fork and the unused one were open at once
		expectUserBotNetwork(closing, network, answered, map[sidecar.Id]string{desk.Identity().SidecarId: "desk"},
			"repo_create(vault) by desk", "repo_create(agents) by desk", "repo_create(agent) by desk", "repo_create(agent) by desk",
			"repo_create(agent) by desk")
		closing.finish(ctx, t)
		run.Complete()
	})
}
