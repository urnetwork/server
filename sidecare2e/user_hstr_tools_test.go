//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-16: primitives and boundaries. A weak agent of Dana's is given a few general tools and loads a typed one where a
// call crosses a boundary; a strong one is given its profile's typed tools (DESIGN-COMPUTE §42.7).
package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	hstr16PageHost = "orders.lantern.example"
	hstr16PageUrl  = "https://" + hstr16PageHost + "/spring"
	hstr16NextUrl  = "https://" + hstr16PageHost + "/summer"
	hstr16PageText = "The spring order is forty paper lanterns."
	hstr16Comment  = "The spring order came."
)

var (
	// the Harness's own protocol and the two acts it keeps typed up front
	hstr16Protocol = []string{"agent_launch", "ask_person", "context_edit", "report_problem", "thread_file", "tools_load", "work_plan"}
	hstr16Files    = []string{"edit", "read", "write"}
	// every tool where a call leaves Dana's devices, reaches somebody, fills a secret, spends money or waits on her,
	// with the command of ur that must name it, none where ur has no such words
	hstr16Boundaries = map[string]string{
		"agent_send": `ur agents send ops "The order is in."`, "agent_broadcast": `ur agents broadcast "The order is in."`, "agent_prompt": `ur agents prompt ops "Go on."`,
		"agent_launch": `ur agents launch ops`, "harness_run": "ur harness run codex", "harness_run_steer": "", "harness_continue": "ur harness continue run-1",
		"calendar_add": "ur calendar add Lunch", "calendar_update": "ur calendar update lunch", "calendar_delete": "ur calendar delete lunch",
		"service_call": "ur service call studio", "web_fetch": "ur fetch " + hstr16PageUrl, "support_send": `ur support send "Help."`, "ssh_exec": "ur ssh build1 id",
		"enclave_create": "ur enclave create build2", "enclave_start": "ur enclave start build1", "enclave_stop": "ur enclave stop build1", "enclave_delete": "ur enclave delete build1",
		"compute_budget_raise": "", "ask_person": "", "connection_request": "",
	}
	// the typed set of a model with a small window
	hstr16SmallSet = []string{"read", "write", "edit", "ls", "find", "rg", "grep", "git", "evs_read", "evs_list", "web_search", "web_fetch", "agent_register", "agent_summary",
		"agent_send", "agent_inbox", "work_plan", "ask_person", "result_read", "skill_read", "thread_file", "job_read", "job_wait", "job_stop", "report_problem"}
)

// What a strong agent is given in either profile, with no provider to search the web, and what each profile adds: the
// enclave its shell, and the laptop ur_bash, whose scripts start no program (DESIGN-COMPUTE §61.7), git, its own searches
// of files, Dana's enclaves and what only her device may do.
var (
	hstr16StrongSet = []string{"agent_broadcast", "agent_close", "agent_find", "agent_inbox", "agent_launch", "agent_list", "agent_prompt", "agent_register",
		"agent_send", "agent_stop", "agent_summary", "agent_wait", "ask_person", "calendar_add", "calendar_delete", "calendar_list", "calendar_update",
		"compute_balance", "compute_budget_raise", "connections_list", "edit", "evs_delete", "evs_history", "evs_list", "evs_read", "evs_repos", "evs_write",
		"find", "harness_models", "harness_run", "harness_run_steer", "harness_run_stop", "harness_run_wait", "harness_runs", "job_read", "job_stop", "job_wait",
		"listeners_list", "ls", "mail_list", "mail_read", "models_list", "read", "record_append", "record_query", "report_problem", "result_read", "search",
		"service_call", "skill_read", "ssh_exec", "thread_file", "threads_list", "web_fetch", "work_items", "work_plan", "write"}
	hstr16LaptopSet = hstr16Union(hstr16StrongSet, []string{"compute_spend", "connection_request", "enclave_create", "enclave_delete", "enclave_list", "enclave_start",
		"enclave_stop", "git", "grep", "harness_continue", "harness_list", "memory_note", "rg", sidecar.HarnessToolUrBash})
	hstr16EnclaveSet = hstr16Union(hstr16StrongSet, []string{"bash"})
	// the small set where nobody searches the web
	hstr16LocalSet = hstr16Without(hstr16SmallSet, []string{sidecar.WebSearchToolName})
)

// The tokens a request spends on its tools, by the Harness's own count of four bytes to one.
func hstr16Tokens(t testing.TB, request *sidecar.InferRequest) int {
	t.Helper()
	bytes := 0
	for _, tool := range request.Tools {
		encoded, err := json.Marshal(tool)
		if err != nil {
			t.Fatal(err)
		}
		bytes += len(encoded)
	}
	return bytes / 4
}

// The first request of an agent that is only greeted.
func (self *hstr16Agent) greeted(ctx context.Context) *sidecar.InferRequest {
	self.room.t.Helper()
	self.runs(ctx, "Say hello.", &hstr16Turn{text: "Hello."})
	return self.lastRequest()
}

// HSTR-16. Four agents show what each harness is given. A weak one loads what a boundary needs, each tool with its
// approvals and taint, and the record says what every run had.
func TestE2eUserHstr16(t *testing.T) {
	runUserToolWorld(t, hstr16Settings("dana-primitives", "HSTR-16"), func(ctx context.Context, t testing.TB, world *userToolWorld) {
		services := openUserTool4(ctx, t, world)
		world.public.addSite(hstr16PageHost, netip.MustParseAddr("203.0.113.71"), map[string]*computetest.FakeWebPage{
			"/spring": userTool2Page("<!doctype html><title>Spring</title><p>" + hstr16PageText + "</p>"), "/summer": userTool2Page("<!doctype html><title>Summer</title><p>None.</p>")})
		if screen, err := services.signInAtDesk(ctx, world.desk, services.browser(&computetest.FakeOauthConsent{User: "dana"}), userTool4ConnectStudio(services)...); err != nil {
			t.Fatalf("connect the studio: %v\n%s", err, screen)
		}
		world.closing.sealed(userToolLaptop)
		build1 := openHstr16Enclave(ctx, t, world, services)
		laptop := openHstr16Room(t, world, world.desk, sidecar.HarnessProfileLocal)

		// 1, 2 and 4. What each first request lists
		weak, strong := laptop.start(ctx, hstr16Weak), laptop.start(ctx, hstr16Strong)
		small, typed := laptop.start(ctx, hstr16Small), laptop.start(ctx, hstr16Typed)
		boxed, boxedStrong := build1.start(ctx, hstr16Weak), build1.start(ctx, hstr16Strong)
		laptopWeak, laptopStrong := hstr16Union(hstr16Protocol, hstr16Files, []string{"ur"}), hstr16LaptopSet
		firsts := map[*hstr16Agent][]string{
			weak: laptopWeak, strong: laptopStrong, small: hstr16LocalSet,
			typed: hstr16Union(laptopWeak, hstr16LocalSet), boxed: hstr16Union(hstr16Protocol, []string{"bash", "ur"}), boxedStrong: hstr16EnclaveSet,
		}
		requests := map[*hstr16Agent]*sidecar.InferRequest{}
		for agent, want := range firsts {
			request := agent.greeted(ctx)
			requests[agent] = request
			if tools := userBot7Tools(request); !slices.Equal(tools, hstr16Union(want)) {
				t.Errorf("%s's first request lists %q, want %q", agent.Name(), tools, hstr16Union(want))
			}
			window := 200_000
			if agent == small {
				window = hstr16SmallWindow
			}
			if tokens := hstr16Tokens(t, request); tokens == 0 || window/4 < tokens {
				t.Errorf("%s's tools take %d tokens of a window of %d", agent.Name(), tokens, window)
			}
		}
		if t.Failed() {
			t.FailNow()
		}
		all := hstr16Declared(requests[strong])

		loadHstr16Boundaries(ctx, t, laptop, all)
		loadHstr16ByPolicy(ctx, t, world, laptop, all)
		commentHstr16(ctx, t, world, services, laptop, all)
		helpHstr16(ctx, t, laptop, all)

		// the record keeps what each run was given
		for agent, room := range map[*hstr16Agent]*hstr16Room{weak: laptop, strong: laptop, boxed: build1} {
			if kept := readHstr16Kept(ctx, t, world, room, agent, "Hello."); !slices.Equal(kept.first, userBot7Tools(requests[agent])) || len(kept.loaded) != 0 {
				t.Errorf("the record gives %s %q and then %q", agent.Name(), kept.first, kept.loaded)
			}
		}
		build1.model.check(t)
		services.requireNoSecret(laptop.events.shown())
		private := services.secrets()
		private["a page's text"], private["a comment"] = hstr16PageText, hstr16Comment
		world.requirePrivate(t, private)

		closing := world.closing
		closing.plant(map[string]string{"a page's text": hstr16PageText, "a comment": hstr16Comment})
		closing.connections(world.phone.app, userTool4Studio)
		closing.once("comment posted", func() []string { return userTool4Written(services.employerNotes) }, "/v1/notes 1", "/v1/notes 2")
		closing.shows(hstr16Enclave, userToolAppShown, build1.events.shown(), "Hello.")
		closing.costsNothing(0, sidecar.ServiceToolCall)
		closing.asksThePerson(t)
	})
}

// Every boundary tool the profile serves loads by its name, declared as a strong agent's is, and no command stands in for
// it. A typed tool that crosses no boundary stays behind ur.
func loadHstr16Boundaries(ctx context.Context, t testing.TB, laptop *hstr16Room, all map[string]*sidecar.InferTool) {
	t.Helper()
	agent := laptop.start(ctx, hstr16Weak)
	loads, commands, others := &hstr16Turn{}, &hstr16Turn{}, &hstr16Turn{}
	loaded := map[*hstr16Call]string{}
	refused := map[*hstr16Call]string{}
	for name, command := range hstr16Boundaries {
		load := hstr16Load(name)
		loaded[load] = name
		loads.calls = append(loads.calls, load)
		if command != "" {
			call := hstr16Ur(command)
			refused[call] = name
			commands.calls = append(commands.calls, call)
		}
	}
	behind := map[*hstr16Call]string{}
	for name := range all {
		if _, boundary := hstr16Boundaries[name]; !boundary && !slices.Contains(hstr16Protocol, name) && !slices.Contains(hstr16Files, name) {
			load := hstr16Load(name)
			behind[load] = name
			others.calls = append(others.calls, load)
		}
	}
	turn := agent.runs(ctx, "Load what you may need.", loads, commands, others, &hstr16Turn{text: "I have what I need."})
	want := []string{}
	for call, name := range loaded {
		result := turn.call(t, call.id)
		_, served := all[name]
		if result.failed == served {
			t.Errorf("loading %s, which the profile serves: %t, answers %q", name, served, result.text)
		}
		if served && !slices.Contains(hstr16Protocol, name) {
			want = append(want, name)
		}
	}
	request := agent.lastRequest()
	if tools, first := userBot7Tools(request), hstr16Union(hstr16Protocol, hstr16Files, []string{"ur"}); !slices.Equal(tools, hstr16Union(first, want)) {
		t.Errorf("after its loads the agent has %q, want %q beside its first ones", tools, want)
	}
	declared := hstr16Declared(request)
	for _, name := range want {
		if !hstr16Same(t, declared[name], all[name]) {
			t.Errorf("a weak agent's %s is declared %+v, a strong one's %+v", name, declared[name], all[name])
		}
	}
	for call, name := range refused {
		if result := turn.call(t, call.id); !result.failed || result.text != "Use the "+name+" tool." {
			t.Errorf("%v answers %q, not the boundary %s", call.args, result.text, name)
		}
	}
	for call, name := range behind {
		result := turn.call(t, call.id)
		// one of the commands that stand for the tool, or none where ur has no words for it
		hints := []string{}
		for _, command := range hstr17Commands {
			if command.tool == name {
				hints = append(hints, "Use "+command.line+".")
			}
		}
		if len(hints) == 0 {
			hints = []string{"Only a typed boundary tool can load here. Try ur help."}
		}
		if !result.failed || !slices.ContainsFunc(hints, func(hint string) bool { return strings.Contains(result.text, hint) }) {
			t.Errorf("loading %s answers %q, want one of %q", name, result.text, hints)
		}
	}
	if len(turn.parked) != 0 || agent.Run().Tainted() {
		t.Errorf("loading tools asked Dana %d questions, or tainted the run: %t", len(turn.parked), agent.Run().Tainted())
	}
}

// Where the model's signed settings turn the typed tools on, a weak agent begins with the small set beside its own and may
// load each other tool of the profile. The record keeps the list and the change.
func loadHstr16ByPolicy(ctx context.Context, t testing.TB, world *userToolWorld, laptop *hstr16Room, all map[string]*sidecar.InferTool) {
	t.Helper()
	agent := laptop.start(ctx, hstr16Typed)
	first := hstr16Union(hstr16Protocol, hstr16Files, []string{"ur"}, hstr16LocalSet)
	rest := []string{}
	for name := range all {
		if !slices.Contains(first, name) {
			rest = append(rest, name)
		}
	}
	slices.Sort(rest)
	const answer = "Every typed tool is here."
	load := hstr16Load(rest...)
	turn := agent.runs(ctx, "Load the rest.", &hstr16Turn{calls: []*hstr16Call{load}}, &hstr16Turn{text: answer})
	if result := turn.call(t, load.id); result.failed {
		t.Fatalf("the policy turned the typed tools on, and loading them answers %q", result.text)
	}
	request := agent.lastRequest()
	if tools := userBot7Tools(request); !slices.Equal(tools, hstr16Union(first, rest)) {
		t.Errorf("with typed tools on the agent has %q, want %q", tools, hstr16Union(first, rest))
	}
	for name, declaration := range hstr16Declared(request) {
		if typed := all[name]; typed != nil && !hstr16Same(t, declaration, typed) {
			t.Errorf("the policy's %s is declared %+v, a strong agent's %+v", name, declaration, typed)
		}
	}
	kept := readHstr16Kept(ctx, t, world, laptop, agent, answer)
	if !slices.Equal(kept.first, first) || len(kept.loaded) != 1 || !slices.Equal(kept.loaded[0], rest) {
		t.Errorf("the record keeps %q and then %q, want %q and %q", kept.first, kept.loaded, first, rest)
	}
}

// 3. One weak agent loads service_call and comments at once, since its run read nothing foreign. Another loads web_fetch
// first, whose page taints it, and then its comment and an address of its own wait for Dana on her phone.
func commentHstr16(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices, laptop *hstr16Room, all map[string]*sidecar.InferTool) {
	t.Helper()
	comment := func() *hstr16Call {
		return hstr16Tool(sidecar.ServiceToolCall, map[string]any{"connection": userTool4Studio, "method": http.MethodPost, "path": "/v1/notes",
			"body": map[string]any{"title": "Lanterns", "text": hstr16Comment}})
	}
	fetch := func(url string) *hstr16Call {
		return hstr16Tool(sidecar.WebFetchToolName, map[string]any{"url": url, "parts": []string{sidecar.WebFetchPartText}})
	}
	clean, loadCall, posted := laptop.start(ctx, hstr16Weak), hstr16Load(sidecar.ServiceToolCall), comment()
	turn := clean.runs(ctx, "Comment that the spring order came.", &hstr16Turn{calls: []*hstr16Call{loadCall}}, &hstr16Turn{calls: []*hstr16Call{posted}}, &hstr16Turn{text: "I commented."})
	userTool4Details(t, turn, posted.id, http.StatusCreated)
	if len(turn.parked) != 0 || len(services.employerNotes.takenBy(http.MethodPost)) != 1 {
		t.Fatalf("a clean run's comment asked %d questions and was posted %d times", len(turn.parked), len(services.employerNotes.takenBy(http.MethodPost)))
	}

	reader, both := laptop.start(ctx, hstr16Weak), hstr16Load(sidecar.WebFetchToolName, sidecar.ServiceToolCall)
	page, held, next := fetch(hstr16PageUrl), comment(), fetch(hstr16NextUrl)
	prompt := "Read " + hstr16PageUrl + " and comment on the order."
	const answer = "The comment waits for you."
	turn = reader.runs(ctx, prompt, &hstr16Turn{calls: []*hstr16Call{both}}, &hstr16Turn{calls: []*hstr16Call{page}}, &hstr16Turn{calls: []*hstr16Call{held, next}}, &hstr16Turn{text: answer})
	if read := turn.call(t, page.id); read.failed || !strings.Contains(read.text, hstr16PageText) || !reader.Run().Tainted() {
		t.Fatalf("the page read %q, and the run is tainted: %t", read.text, reader.Run().Tainted())
	}
	if !strings.Contains(reader.toolText(page.id), sidecar.HarnessUntrustedBegin) {
		t.Errorf("the model read the page as its own words: %q", reader.toolText(page.id))
	}
	parked := map[string]*sidecar.HarnessParkedCall{}
	for _, call := range turn.parked {
		parked[call.CallId] = call
	}
	if len(parked) != 2 || parked[held.id] == nil || parked[next.id] == nil || len(services.employerNotes.takenBy(http.MethodPost)) != 1 ||
		slices.ContainsFunc(userTool2Requests(world.public, hstr16PageHost), func(request *computetest.FakeWebRequest) bool { return request.Path == "/summer" }) {
		t.Fatalf("a tainted run asked for %v, with %d comments posted", turn.parked, len(services.employerNotes.takenBy(http.MethodPost)))
	}
	for _, decided := range []struct {
		call         *hstr16Call
		verdict      string
		outcome      sidecar.HarnessParkedOutcome
		action, text string
	}{
		{call: next, verdict: sdk.SidecarDecisionDeny, outcome: sidecar.HarnessParkedDenied, action: "fetch_unlisted_url", text: hstr16NextUrl},
		{call: held, verdict: sdk.SidecarDecisionApprove, outcome: sidecar.HarnessParkedRan, action: "service_write", text: hstr16Comment},
	} {
		words := "Dana chose " + decided.verdict + "."
		laptop.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: reader.model, AfterUserText: "Your call " + decided.call.id}, Text: []string{words}})
		told := world.decide(ctx, reader, parked[decided.call.id], decided.verdict, func(item *sdk.SidecarApprovalItem, asked *userToolAsked) {
			if item.Action != decided.action || !strings.Contains(item.Text, decided.text) || !slices.Contains(asked.action.GetTaintReasons(), string(sidecar.RunTaintUntrustedData)) {
				t.Errorf("Dana is asked for %s, want %s: %s", item.Action, decided.action, item.Text)
			}
		})
		if told.ended[0].Outcome != decided.outcome || told.answer != words {
			t.Errorf("Dana's %s came to %s, and the agent said %q", decided.verdict, told.ended[0].Outcome, told.answer)
		}
	}
	if posts := services.employerNotes.takenBy(http.MethodPost); len(posts) != 2 || posts[1].Account != "dana" {
		t.Errorf("one approval left %d comments", len(posts))
	}
	if kept := readHstr16Kept(ctx, t, world, laptop, reader, answer); len(kept.loaded) != 1 || !slices.Equal(kept.loaded[0], hstr16Union([]string{sidecar.ServiceToolCall, sidecar.WebFetchToolName})) {
		t.Errorf("the record keeps the loads %q", kept.loaded)
	}
	for _, name := range []string{sidecar.ServiceToolCall, sidecar.WebFetchToolName} {
		if !hstr16Same(t, hstr16Declared(reader.lastRequest())[name], all[name]) {
			t.Errorf("a weak agent's %s is not the typed tool", name)
		}
	}
}

// What the agent's model read as the result of a call.
func (self *hstr16Agent) toolText(id string) string {
	self.room.t.Helper()
	for _, message := range self.lastRequest().Messages {
		if message.Role == sidecar.InferRoleTool && message.ToolCallId == id {
			return message.Text()
		}
	}
	self.room.t.Fatalf("%s's model read no result of %s", self.Name(), id)
	return ""
}

// ur help lists each command whose typed tool the run could have, a line each, and nothing a narrower run may not use.
func helpHstr16(ctx context.Context, t testing.TB, laptop *hstr16Room, all map[string]*sidecar.InferTool) {
	t.Helper()
	whole := []string{}
	for _, command := range hstr17Commands {
		if all[command.tool] != nil {
			whole = append(whole, command.line)
		}
	}
	for _, run := range []struct {
		tools  []string
		want   []string
		usage  string
		listed string
		denied string
	}{
		{want: whole, usage: "ur help rg", listed: "ur rg [options] <pattern> [path]"},
		{tools: []string{"ur", "rg", "read", "evs_read"}, want: []string{"ur rg [options] <pattern> [path]", "ur evs read <path>"}, usage: "ur help evs read", listed: "ur evs read <path>", denied: "ur ls"},
	} {
		agent := laptop.start(ctx, hstr16Weak, run.tools...)
		help, usage := hstr16Ur("ur help"), hstr16Ur(run.usage)
		calls := []*hstr16Call{help, usage}
		var denied *hstr16Call
		if run.denied != "" {
			denied = hstr16Ur(run.denied)
			calls = append(calls, denied)
		}
		turn := agent.runs(ctx, "What can you run?", &hstr16Turn{calls: calls}, &hstr16Turn{text: "These."})
		if lines := strings.Split(turn.call(t, help.id).text, "\n"); !slices.Equal(lines, run.want) {
			t.Errorf("ur help lists %q, want %q", lines, run.want)
		}
		if text := turn.call(t, usage.id).text; text != run.listed {
			t.Errorf("%s answers %q", run.usage, text)
		}
		if denied != nil {
			if result := turn.call(t, denied.id); !result.failed || !strings.HasPrefix(result.text, "No such command in this run.") {
				t.Errorf("%s, which the run may not use, answers %q", run.denied, result.text)
			}
		}
	}
}
