//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-12's terminal: Sam types into `ur harness` through a pseudo-terminal, one
// key at a time, and reads the screen the console paints. Beside it, the states
// a run can be held in and what holds and ends each.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// what the console clears the screen with before each frame
	userPar12Clear     = "\x1b[2J"
	userPar12Up        = "\x1b[A"
	userPar12Down      = "\x1b[B"
	userPar12Right     = "\x1b[C"
	userPar12Escape    = "\x1b"
	userPar12Enter     = "\r"
	userPar12Detach    = "\x04"
	userPar12PasteFrom = "\x1b[200~"
	userPar12PasteTo   = "\x1b[201~"
	userPar12Rows      = 40
	userPar12Columns   = 132
	// the bound on one thing the screen owes, well past a loaded machine's
	userPar12ScreenWait = time.Minute
)

var (
	userPar12Color = regexp.MustCompile("\x1b\\[[0-9;]*m")
	userPar12Cell  = regexp.MustCompile("\x1b\\[([0-9]+);([0-9]+)H([^\x1b]*)")
	userPar12Focus = regexp.MustCompile(`<([A-Za-z ]+?)(?: [0-9]+)?>`)
)

// One painted frame: its rows by number and the row the
// cursor is on.
type userPar12Screen struct {
	rows   map[int]string
	cursor int
}

// The rows a terminal shows after a frame, and the row its cursor is on.
func parseUserPar12Screen(frame string) *userPar12Screen {
	screen := &userPar12Screen{rows: map[int]string{}}
	for _, cell := range userPar12Cell.FindAllStringSubmatch(userPar12Color.ReplaceAllString(frame, ""), -1) {
		row, _ := strconv.Atoi(cell[1])
		if cell[3] == "" {
			screen.cursor = row
			continue
		}
		screen.rows[row] = cell[3]
	}
	return screen
}

// Whether the whole frame has arrived. Each row is painted once and the cursor
// placed after them all, on a painted row or, past a full one, below it. A row
// still on its way looks like a cursor on a row nothing painted.
func (self *userPar12Screen) painted() bool {
	return self.cursor != 0 && (self.rows[userPar12Rows] != "" || self.rows[self.cursor] != "")
}

// The row being typed on.
func (self *userPar12Screen) prompt() string { return self.rows[self.cursor] }

// Whether a row shows text.
func (self *userPar12Screen) holds(text string) bool {
	for _, row := range self.rows {
		if strings.Contains(row, text) {
			return true
		}
	}
	return false
}

// The pill the cursor is on, or "" while the prompt or a takeover's row has it.
func (self *userPar12Screen) focused() string {
	if match := userPar12Focus.FindStringSubmatch(self.prompt()); match != nil && strings.Contains(self.prompt(), "[") {
		return match[1]
	}
	return ""
}

// The screen as text, for a failure's words.
func (self *userPar12Screen) String() string {
	var text strings.Builder
	for _, row := range slices.Sorted(maps.Keys(self.rows)) {
		text.WriteString(strconv.Itoa(row) + "\t" + self.rows[row] + "\n")
	}
	return text.String() + "cursor on row " + strconv.Itoa(self.cursor)
}

// One terminal window with a session of `ur harness` in it.
type userPar12Console struct {
	agent    string
	terminal *os.File
	command  *exec.Cmd
	// closed once the window has nothing more to paint
	drained chan struct{}

	stateLock sync.Mutex
	frame     string
	// all that the window was ever sent, which a terminal's own history may keep
	output strings.Builder
	// how many frames the window painted
	frameCount int
	changed    chan struct{}
}

// Opens a window on the agent's session, a new one where the laptop has none of
// that name.
func (self *userParStack) openConsole(ctx context.Context, t testing.TB, agent string) *userPar12Console {
	t.Helper()
	return openUserPar12Console(ctx, t, agent, self.terminal.command(ctx, self.terminal.executable, "harness", "--agent", agent, "--model", computetest.ScriptedModelDefaultName))
}

// Opens a window that runs command, which is ur harness on that agent.
func openUserPar12Console(ctx context.Context, t testing.TB, agent string, command *exec.Cmd) *userPar12Console {
	t.Helper()
	console := startUserPar12Console(t, command, agent)
	console.await(ctx, t, "an empty prompt", func(screen *userPar12Screen) bool {
		return screen.prompt() == "> " && screen.holds("[Session]")
	})
	return console
}

// Runs a full-screen ur in a window of its own. The agent's name is for what a
// failure says, and for the row Stop shows.
func startUserPar12Console(t testing.TB, command *exec.Cmd, agent string) *userPar12Console {
	t.Helper()
	command.Env = append(slices.Clone(command.Env), "TERM=xterm-256color")
	terminal, err := pty.StartWithSize(command, &pty.Winsize{Rows: userPar12Rows, Cols: userPar12Columns})
	if err != nil {
		t.Fatalf("open a terminal on %s: %v", agent, err)
	}
	console := &userPar12Console{agent: agent, terminal: terminal, command: command, drained: make(chan struct{}), changed: make(chan struct{})}
	go func() {
		defer close(console.drained)
		buffer := make([]byte, 32*1024)
		for {
			count, err := terminal.Read(buffer)
			console.paint(string(buffer[:count]))
			if err != nil {
				return
			}
		}
	}()
	return console
}

// Keeps what was painted since the screen was last cleared.
func (self *userPar12Console) paint(output string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.output.WriteString(output)
	before := strings.Count(self.frame, userPar12Clear)
	self.frame += output
	self.frameCount += strings.Count(self.frame, userPar12Clear) - before
	if last := strings.LastIndex(self.frame, userPar12Clear); 0 < last {
		self.frame = self.frame[last:]
	}
	close(self.changed)
	self.changed = make(chan struct{})
}

// The last frame.
func (self *userPar12Console) painted() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.frame
}

// Everything the window was sent since it opened.
func (self *userPar12Console) sentWhole() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.output.String()
}

// Waits until the screen shows what holds asks for.
func (self *userPar12Console) await(ctx context.Context, t testing.TB, what string, holds func(*userPar12Screen) bool) *userPar12Screen {
	t.Helper()
	return self.awaitFrame(ctx, t, what, func(screen *userPar12Screen) bool { return screen.painted() && holds(screen) })
}

// The same for a frame with nothing on its last row, as the model picker's is.
func (self *userPar12Console) awaitFrame(ctx context.Context, t testing.TB, what string, holds func(*userPar12Screen) bool) *userPar12Screen {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userPar12ScreenWait)
	defer cancel()
	for {
		self.stateLock.Lock()
		screen, changed := parseUserPar12Screen(self.frame), self.changed
		self.stateLock.Unlock()
		if holds(screen) {
			return screen
		}
		select {
		case <-changed:
		case <-self.drained:
			t.Fatalf("%s's window closed before it showed %s:\n%s\nlast painted %q", self.agent, what, screen, self.painted())
		case <-ctx.Done():
			t.Fatalf("%s's window never showed %s: %v\n%s", self.agent, what, ctx.Err(), screen)
		}
	}
}

// Types keys.
func (self *userPar12Console) press(t testing.TB, keys string) {
	t.Helper()
	if _, err := self.terminal.WriteString(keys); err != nil {
		t.Fatalf("press %q in %s's window: %v", keys, self.agent, err)
	}
}

// Presses Escape and waits until the console has taken it. It holds a lone
// Escape a moment, since another key may begin with one: it paints once as the
// byte comes in and again as it acts on it.
func (self *userPar12Console) escape(ctx context.Context, t testing.TB) {
	t.Helper()
	count := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.frameCount
	}
	before := count()
	self.press(t, userPar12Escape)
	self.awaitFrame(ctx, t, "the Escape taken", func(*userPar12Screen) bool { return before+2 <= count() })
}

// Types text into the empty prompt, waiting for the screen to echo each key
// before the next.
func (self *userPar12Console) write(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	self.await(ctx, t, "an empty prompt", func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
	typed := "> "
	for _, key := range text {
		self.press(t, string(key))
		typed += string(key)
		self.await(ctx, t, "the key "+strconv.QuoteRune(key), func(screen *userPar12Screen) bool { return screen.prompt() == typed })
	}
}

// Types text into the empty prompt and enters it.
func (self *userPar12Console) enter(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	self.write(ctx, t, text)
	self.press(t, userPar12Enter)
	self.await(ctx, t, "the prompt taken", func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
}

// Pastes a text too long to type and enters it.
func (self *userPar12Console) paste(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	self.await(ctx, t, "an empty prompt", func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
	self.press(t, userPar12PasteFrom+text+userPar12PasteTo+userPar12Enter)
}

// Moves from the prompt down to the pill of that name and opens it.
func (self *userPar12Console) open(ctx context.Context, t testing.TB, pill string) {
	t.Helper()
	self.press(t, userPar12Down)
	focused := self.await(ctx, t, "a pill in focus", func(screen *userPar12Screen) bool { return screen.focused() != "" }).focused()
	for passed := []string{}; focused != pill; {
		if slices.Contains(passed, focused) {
			t.Fatalf("%s's window has no %s among its pills %v", self.agent, pill, passed)
		}
		passed = append(passed, focused)
		self.press(t, userPar12Right)
		focused = self.await(ctx, t, "the pill after "+focused, func(screen *userPar12Screen) bool {
			return screen.focused() != "" && screen.focused() != focused
		}).focused()
	}
	self.press(t, userPar12Enter)
}

// Down, Stop and Enter.
func (self *userPar12Console) stop(ctx context.Context, t testing.TB) {
	t.Helper()
	self.open(ctx, t, "Stop")
	self.await(ctx, t, "what Stop ends", func(screen *userPar12Screen) bool {
		return screen.holds("› Stop the turn and its agents · " + self.agent)
	})
	self.press(t, userPar12Enter)
}

// Leaves the window; the session's run is not its own to end.
func (self *userPar12Console) leave(ctx context.Context, t testing.TB) {
	t.Helper()
	self.press(t, userPar12Detach)
	select {
	case <-self.drained:
	case <-ctx.Done():
		t.Fatalf("%s's window did not close: %v", self.agent, ctx.Err())
	}
	self.terminal.Close()
	if err := self.command.Wait(); err != nil {
		t.Fatalf("leave %s's window: %v", self.agent, err)
	}
}

// What a Harness told its views, in order.
type userPar12Events struct {
	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
	changed   chan struct{}
}

// A log of events that has heard none yet.
func newUserPar12Events() *userPar12Events {
	return &userPar12Events{changed: make(chan struct{})}
}

// Keeps an event, and wakes who waits for one.
func (self *userPar12Events) take(event *sidecar.HarnessEvent) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events = append(self.events, event)
	close(self.changed)
	self.changed = make(chan struct{})
}

// The same from an app's listener, which hears each event as its JSON.
func (self *userPar12Events) takeLine(line string) {
	event := &sidecar.HarnessEvent{}
	if json.Unmarshal([]byte(line), event) == nil {
		self.take(event)
	}
}

// Where the next event will stand.
func (self *userPar12Events) mark() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.events)
}

// The agent's first event since mark that holds, waiting for it.
func (self *userPar12Events) await(ctx context.Context, t testing.TB, what string, mark int, agentId string, holds func(*sidecar.HarnessEvent) bool) *sidecar.HarnessEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userPar12ScreenWait)
	defer cancel()
	for {
		self.stateLock.Lock()
		events, changed := self.events[mark:], self.changed
		self.stateLock.Unlock()
		for _, event := range events {
			if event.Agent == agentId && holds(event) {
				return event
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			seen := []string{}
			for _, event := range events {
				if event.Agent == agentId {
					seen = append(seen, string(event.Type))
				}
			}
			t.Fatalf("no event for %s: %v; seen %v", what, ctx.Err(), seen)
		}
	}
}

// Waits for the agent's run to settle, and answers whether it was aborted.
func (self *userPar12Events) settled(ctx context.Context, t testing.TB, mark int, agentId string) bool {
	t.Helper()
	event := self.await(ctx, t, "the run's end", mark, agentId, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventAgentSettled
	})
	aborted := false
	event.Decode("aborted", &aborted)
	return aborted
}

// Waits for the queue the agent shows to hold text among its steers, or among
// its follow-ups.
func (self *userPar12Events) queued(ctx context.Context, t testing.TB, mark int, agentId, queue, text string) {
	t.Helper()
	self.await(ctx, t, text+" queued", mark, agentId, func(event *sidecar.HarnessEvent) bool {
		texts := []string{}
		return event.Type == sidecar.HarnessEventQueueUpdate && event.Decode(queue, &texts) && slices.Contains(texts, text)
	})
}

// The agent's requests answered so far, in order.
func (self *userParModel) requestsOf(agentId string) []*sidecar.InferRequest {
	requests := []*sidecar.InferRequest{}
	for _, call := range self.answered() {
		if call.Request.AgentId != nil && call.Request.AgentId.String() == agentId {
			requests = append(requests, call.Request)
		}
	}
	return requests
}

// How many of a request's messages from the person hold text.
func userPar12Says(request *sidecar.InferRequest, text string) int {
	count := 0
	for _, message := range request.Messages {
		if message != nil && message.Role == sidecar.InferRoleUser && strings.Contains(message.Text(), text) {
			count++
		}
	}
	return count
}

// The model is asked with text for the first time in the agent's request at
// place at, and once in it.
func (self *userParStack) awaitAsked(ctx context.Context, t testing.TB, agentId string, before, at int, text string) {
	t.Helper()
	var requests []*sidecar.InferRequest
	awaitPassiveVaultT3(t, ctx, "the request that carries "+strconv.Quote(text), func(context.Context) (bool, error) {
		requests = self.model.requestsOf(agentId)
		return at < len(requests), nil
	})
	for i := before; i <= at; i++ {
		want := 0
		if i == at {
			want = 1
		}
		if count := userPar12Says(requests[i], text); count != want {
			t.Fatalf("request %d of the agent holds %q %d times, want %d", i-before, text, count, want)
		}
	}
}

// A run held in one state.
type userPar12Hold struct {
	// waits until the state holds the run
	held func()
	// ends the state as what holds it would
	release func()
	// the requests the held turn still makes once released, before the next turn's
	sameTurn int
}

// One thing a run can be busy with or wait for while Sam goes on.
type userPar12State struct {
	name string
	// what Sam puts before the prompt
	command string
	// text enough before the prompt for a compaction to have something to replace
	history bool
	hold    func(console *userPar12Console, prompt string) *userPar12Hold
}

// The states PAR-12 holds a run in: an answer streaming, a tool running, an
// approval waiting, a compaction and a job running.
func (self *userParStack) heldStates(ctx context.Context, t testing.TB, link *userPar11Link, events *userPar12Events) []*userPar12State {
	t.Helper()
	agentOf := func(console *userPar12Console) string { return self.consoleAgent(ctx, t, console.agent).Id().String() }
	// a guide the laptop doesn't hold, read while the store can't answer for the shared repo; a new session's claim is
	// written to Sam's vault, which it still answers for (QD-2094)
	read := func(prompt string, background bool) (*computetest.ScriptedToolCall, func()) {
		callId := "read-" + sidecar.NewId().String()
		path := "guides/" + callId + ".md"
		self.writeFromPhone(ctx, t, path, "Write short sentences.\n")
		arguments := map[string]any{"repo": self.shared.RepoId().String(), "path": path}
		if background {
			arguments["background"] = true
		}
		return &computetest.ScriptedToolCall{Id: callId, Name: sidecar.HarnessToolEvsRead, Arguments: string(userProgramJson(t, arguments))}, func() {
			link.set(false, 0)
			self.clock.Advance(self.harness.Settings().StoreRetryInterval)
		}
	}
	return []*userPar12State{
		{name: "streaming", hold: func(console *userPar12Console, prompt string) *userPar12Hold {
			// the console writes an answer a line at a time, so its first line ends before the rest is held
			const begun = "The first section is ready."
			stall := computetest.NewScriptedStall(1)
			self.model.onText(prompt, &computetest.ScriptedTurn{Text: []string{begun + "\n", "So is the rest."}, Stall: stall,
				Usage: &sidecar.InferUsage{InputTokens: 11, OutputTokens: 5}})
			return &userPar12Hold{sameTurn: 1, release: stall.Release, held: func() {
				waitUserBot5Stall(ctx, t, stall, "the streaming answer")
				console.await(ctx, t, "the answer so far", func(screen *userPar12Screen) bool { return screen.holds(begun) })
			}}
		}},
		{name: "tool", hold: func(console *userPar12Console, prompt string) *userPar12Hold {
			call, release := read(prompt, false)
			link.refuse(self.shared.RepoId())
			self.model.onText(prompt, userParCalls("", call))
			return &userPar12Hold{release: release, held: func() { self.waits.start(ctx, t, "K-28", call.Id) }}
		}},
		{name: "approval", command: "/plan ", hold: func(console *userPar12Console, prompt string) *userPar12Hold {
			mark := events.mark()
			self.model.onText(prompt, userPar12Plan(t, prompt))
			return &userPar12Hold{held: func() {
				events.await(ctx, t, "the plan's review", mark, agentOf(console), func(event *sidecar.HarnessEvent) bool {
					return event.Type == sidecar.HarnessEventUiRequest && event.UiRequest().Method == sidecar.HarnessUiSelect
				})
				// the review takes the screen; Sam leaves it unanswered and it waits under Needs you
				console.await(ctx, t, "the plan's review", func(screen *userPar12Screen) bool { return screen.holds("› Go") })
				console.press(t, userPar12Escape)
				console.await(ctx, t, "the unanswered review under Needs you", func(screen *userPar12Screen) bool {
					return screen.prompt() == "> " && screen.holds("[Needs you 1]")
				})
			}, release: func() {
				console.open(ctx, t, "Needs you")
				console.await(ctx, t, "the plan's review again", func(screen *userPar12Screen) bool { return screen.holds("› Go") })
				console.press(t, userPar12Enter)
			}}
		}},
		{name: "compaction", history: true, hold: func(console *userPar12Console, prompt string) *userPar12Hold {
			mark := events.mark()
			stall := computetest.NewScriptedStall(1)
			summary := userParText("The log holds nothing that failed.")
			summary.Stall = stall
			self.model.onText(prompt, &computetest.ScriptedTurn{Fail: &sidecar.InferError{Code: sidecar.InferErrorContextLength, Message: "too long"}})
			self.model.onText(bot4Summarize, summary)
			self.model.onText(prompt, userParText("Nothing failed."))
			// the summary and the refused request made again belong to the held turn
			return &userPar12Hold{sameTurn: 2, release: stall.Release, held: func() {
				events.await(ctx, t, "the compaction", mark, agentOf(console), func(event *sidecar.HarnessEvent) bool {
					return event.Type == sidecar.HarnessEventCompactionStart
				})
				waitUserBot5Stall(ctx, t, stall, "the compaction's summary")
			}}
		}},
		{name: "job", hold: func(console *userPar12Console, prompt string) *userPar12Hold {
			call, release := read(prompt, true)
			link.refuse(self.shared.RepoId())
			waitId := "await-" + call.Id
			self.model.onText(prompt, userParCalls("", call))
			self.model.onResult(call.Id, func(result string) *computetest.ScriptedTurn {
				var job struct {
					Id string `json:"job"`
				}
				if err := json.Unmarshal([]byte(result), &job); err != nil || job.Id == "" {
					return userParText("The read did not become a job: " + result)
				}
				arguments, _ := json.Marshal(map[string]any{"ids": []string{job.Id}, "mode": "all", "timeout_ms": 300000})
				return userParCalls("", &computetest.ScriptedToolCall{Id: waitId, Name: sidecar.HarnessToolJobWait, Arguments: string(arguments)})
			})
			return &userPar12Hold{release: release, held: func() { self.waits.start(ctx, t, "K-24", waitId) }}
		}},
	}
}

// The agent a window's session runs.
func (self *userParStack) consoleAgent(ctx context.Context, t testing.TB, name string) sidecar.HarnessAgent {
	t.Helper()
	var found sidecar.HarnessAgent
	awaitPassiveVaultT3(t, ctx, "the session of "+name, func(context.Context) (bool, error) {
		for _, agent := range self.harness.Agents() {
			if agent.Name() == name {
				found = agent
			}
		}
		return found != nil, nil
	})
	return found
}

// Holds two runs of one session in state. In the first Sam types a steer; in the
// second he opens another session, which answers him, and comes back to stop the
// held one.
func (self *userParStack) holdConsole(ctx context.Context, t testing.TB, link *userPar11Link, events *userPar12Events, state *userPar12State) {
	t.Helper()
	name := "par12-" + state.name
	steer := "Also name the " + state.name + " step."
	console := self.openConsole(ctx, t, name)
	agent := self.consoleAgent(ctx, t, name)
	agentId := agent.Id().String()
	// the last run is over for the agent and for the window, so a prompt starts another
	idle := func() {
		t.Helper()
		userProgramIdle(ctx, t, agent)
		console.await(ctx, t, "nothing left to stop", func(screen *userPar12Screen) bool { return !screen.holds("[Stop]") })
	}
	begin := func(prompt string) (*userPar12Hold, int) {
		t.Helper()
		idle()
		if state.history {
			mark := events.mark()
			// more than a compaction keeps of the model's window, and little enough that two of them, the first of which
			// its summary repeats as Sam's words, start no summary ahead of need
			console.paste(ctx, t, strings.Repeat("The nightly log shows one more passing check. ", 756))
			if events.settled(ctx, t, mark, agentId) {
				t.Fatal("reading the pasted log was aborted")
			}
			idle()
		}
		hold := state.hold(console, prompt)
		mark := events.mark()
		console.enter(ctx, t, state.command+prompt)
		events.await(ctx, t, "the run's start", mark, agentId, func(event *sidecar.HarnessEvent) bool {
			return event.Type == sidecar.HarnessEventAgentStart
		})
		hold.held()
		return hold, len(self.model.requestsOf(agentId))
	}
	// the state still holds the run: it asked the model nothing more and has not settled
	checkHeld := func(before int) {
		t.Helper()
		if !agent.Running() || len(self.model.requestsOf(agentId)) != before {
			t.Fatalf("%s let the run go on before it ended", state.name)
		}
	}

	mark := events.mark()
	hold, before := begin("Write the " + state.name + " report.")
	console.enter(ctx, t, steer)
	console.await(ctx, t, "the steer queued", func(screen *userPar12Screen) bool { return screen.holds("Steer queued") })
	events.queued(ctx, t, mark, agentId, "steering", steer)
	checkHeld(before)
	mark = events.mark()
	hold.release()
	self.awaitAsked(ctx, t, agentId, before, before+hold.sameTurn, steer)
	if events.settled(ctx, t, mark, agentId) {
		t.Fatalf("the run held by %s ended aborted after a steer", state.name)
	}

	_, before = begin("Write the " + state.name + " summary.")
	mark = events.mark()
	other := self.openConsole(ctx, t, name+"-beside")
	const answer = "Seven files changed."
	question := "How many files changed beside " + state.name + "?"
	self.model.onText(question, userParText(answer))
	other.enter(ctx, t, question)
	otherId := self.consoleAgent(ctx, t, name+"-beside").Id().String()
	events.await(ctx, t, "the new session's start", mark, otherId, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventAgentStart
	})
	other.await(ctx, t, "its answer", func(screen *userPar12Screen) bool { return screen.holds(answer) })
	if events.settled(ctx, t, mark, otherId) {
		t.Fatal("the new session's run ended aborted")
	}
	checkHeld(before)
	console.stop(ctx, t)
	if !events.settled(ctx, t, mark, agentId) {
		t.Fatalf("Stop did not end the run held by %s as aborted", state.name)
	}
	link.set(false, 0)
	other.leave(ctx, t)
	console.leave(ctx, t)
	userProgramIdle(ctx, t, agent)
	self.checkSaid(ctx, t, agent.Run().Id(), "Write the "+state.name+" report.", steer, "Write the "+state.name+" summary.")
	// nothing the stopped run asked for is left
	self.consoleAgent(ctx, t, name+"-beside").Close()
	agent.Close()
}

// The run's record, read on the phone, holds each thing Sam typed in one
// message. A compaction hangs the messages it keeps on a new branch as copies,
// the same but for their ids: a message counts once with its copies, and no
// branch holds it twice.
func (self *userParStack) checkSaid(ctx context.Context, t testing.TB, runId sidecar.Id, texts ...string) {
	t.Helper()
	said := map[string]map[string]bool{}
	twice := map[string]bool{}
	awaitPassiveVaultT3(t, ctx, "what Sam typed in the run's record", func(ctx context.Context) (bool, error) {
		if err := flushCaseRecord(ctx, self.writer); err != nil {
			return false, err
		}
		if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
			return false, err
		}
		view, err := self.phoneRecord.SessionReader().Open(ctx, self.vaultId, runId)
		if err != nil {
			return false, err
		}
		clear(said)
		clear(twice)
		for _, node := range view.Nodes {
			message, held := userPar12Typed(node)
			if !held {
				continue
			}
			for _, text := range texts {
				if !strings.Contains(message, text) {
					continue
				}
				if said[text] == nil {
					said[text] = map[string]bool{}
				}
				said[text][message] = true
				for parent := node; ; {
					next, held := view.Node(userPar12Parent(parent))
					if !held {
						break
					}
					parent = next
					if earlier, held := userPar12Typed(parent); held && strings.Contains(earlier, text) {
						twice[text] = true
					}
				}
			}
		}
		return len(said) == len(texts), nil
	})
	for _, text := range texts {
		if len(said[text]) != 1 || twice[text] {
			t.Errorf("the run's record holds %q as %d messages, twice on one branch: %t", text, len(said[text]), twice[text])
		}
	}
}

// A person's message as a node holds it, without the ids that
// tell a copy from its original.
func userPar12Typed(node *sidecar.SessionReadNode) (string, bool) {
	entry := &sidecar.HarnessPiEntry{}
	if node.Body == nil || json.Unmarshal(node.Body.GetItem(), entry) != nil {
		return "", false
	}
	if message := entry.Message(); message == nil || message.Role() != sidecar.HarnessPiRoleUser {
		return "", false
	}
	fields := map[string]json.RawMessage{}
	if json.Unmarshal(node.Body.GetItem(), &fields) != nil {
		return "", false
	}
	delete(fields, "id")
	delete(fields, "parentId")
	typed, err := json.Marshal(fields)
	return string(typed), err == nil
}

// The node a node hangs from, no node's id at a root.
func userPar12Parent(node *sidecar.SessionReadNode) sidecar.Id {
	if node.Body == nil {
		return sidecar.Id{}
	}
	parentId, _ := sidecar.IdFromBytes(node.Body.GetParentNodeId())
	return parentId
}

// Sam's app with one agent held at its plan's review while he works with
// another: he starts a run on it, steers it, leaves it a follow-up and stops the
// next, and only then answers the review.
func (self *userParStack) actBeside(ctx context.Context, t testing.TB, view *sdk.SidecarHarness, name string) {
	t.Helper()
	events := newUserPar12Events()
	defer view.AddListener(userModelHarnessListener(events.takeLine)).Close()
	view.SetForeground(true)
	open := func(name string) string {
		t.Helper()
		agentId, err := view.NewAgent(string(userProgramJson(t, map[string]any{"name": name, "model": computetest.ScriptedModelDefaultName})))
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		return agentId
	}
	closeAgent := func(agentId string) {
		t.Helper()
		if err := view.Close(agentId); err != nil {
			t.Errorf("close an agent of %s: %v", name, err)
		}
	}
	prompt := func(agentId, text string) int {
		t.Helper()
		mark := events.mark()
		if err := view.Prompt(agentId, text); err != nil {
			t.Fatalf("prompt %q: %v", text, err)
		}
		return mark
	}
	held := open(name + "-review")
	defer closeAgent(held)
	plan := "Plan the move from " + name + "."
	self.model.onText(plan, userPar12Plan(t, plan))
	heldMark := prompt(held, "/plan "+plan)
	review := events.await(ctx, t, "the plan's review", heldMark, held, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventUiRequest && event.UiRequest().Method == sidecar.HarnessUiSelect
	}).UiRequest()
	heldRequests := len(self.model.requestsOf(held))

	other := open(name + "-notes")
	defer closeAgent(other)
	notes, steer, followUp := "Draft the notes from "+name+".", "Keep the notes short.", "Then list who to tell."
	stall := computetest.NewScriptedStall(1)
	defer stall.Release()
	draft := userParText("The notes are drafted.")
	draft.Stall = stall
	self.model.onText(notes, draft)
	mark := prompt(other, notes)
	waitUserBot5Stall(ctx, t, stall, "the notes")
	if err := errors.Join(view.Steer(other, steer), view.FollowUp(other, followUp)); err != nil {
		t.Fatalf("steer and follow up: %v", err)
	}
	events.queued(ctx, t, mark, other, "steering", steer)
	events.queued(ctx, t, mark, other, "followUp", followUp)
	stall.Release()
	self.awaitAsked(ctx, t, other, 0, 1, steer)
	self.awaitAsked(ctx, t, other, 0, 2, followUp)
	if events.settled(ctx, t, mark, other) {
		t.Fatal("the steered run ended aborted")
	}

	again := "Draft them again from " + name + "."
	endless := computetest.NewScriptedStall(1)
	defer endless.Release()
	second := userParText("The second draft.")
	second.Stall = endless
	self.model.onText(again, second)
	awaitPassiveVaultT3(t, ctx, "the notes' agent idle", func(context.Context) (bool, error) {
		mark = events.mark()
		err := view.Prompt(other, again)
		if err != nil && strings.Contains(err.Error(), sidecar.ErrHarnessAgentRunning.Error()) {
			return false, nil
		}
		return err == nil, err
	})
	waitUserBot5Stall(ctx, t, endless, "the second draft")
	view.Abort(other)
	if !events.settled(ctx, t, mark, other) {
		t.Fatal("Stop did not end the second draft as aborted")
	}

	// nothing Sam did elsewhere answered, moved or ended the held run
	if count := len(self.model.requestsOf(held)); count != heldRequests {
		t.Fatalf("the held run asked the model %d more times", count-heldRequests)
	}
	mark = events.mark()
	if err := view.RespondUi(review.Id, `{"value":"Go"}`); err != nil {
		t.Fatalf("answer the review after all: %v", err)
	}
	self.awaitAsked(ctx, t, held, heldRequests, heldRequests, "The person selected Go.")
	if events.settled(ctx, t, mark, held) {
		t.Fatal("the held run ended aborted once answered")
	}
}

// The turn that asks for a plan's review. One session reports several, each a
// call of its own: a report made again under one id is answered as the first was.
func userPar12Plan(t testing.TB, title string) *computetest.ScriptedTurn {
	t.Helper()
	return userParCalls("", &computetest.ScriptedToolCall{Id: "plan-" + sidecar.NewId().String(), Name: sidecar.AgentToolWorkPlan, Arguments: string(userProgramJson(t, map[string]any{
		"goal": title, "done": "Report saved", "deadline": "in an hour", "first_pass": []string{"files"},
		"steps": []map[string]any{{"id": "files", "title": title, "state": "doing"}},
	}))})
}
