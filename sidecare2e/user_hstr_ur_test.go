//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-17: one command, the typed tools' approvals. Dana's weak agent works through ur, whose commands are its typed
// tools by another name (DESIGN-COMPUTE §42.7), and a letter it read cannot use that to reach anybody.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	hstr17Ops     = "ops"
	hstr17Today   = "Forty lanterns for the courtyard.\n"
	hstr17Message = "The courtyard needs forty lanterns."
	hstr17Grammar = "Use one command and its arguments. Quote words containing spaces. No shell operators, variables or globs. Try ur help."
	hstr17Person  = "Only the person can run that command."
)

var hstr17SlowAddr = netip.MustParseAddr("203.0.113.72")

// Registers ops, Dana's one agent in her enclave, which a tainted run reaches only through her. It answers the enclave's
// own reader of its messages.
func openHstr17Ops(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices) *sidecar.AgentsClient {
	t.Helper()
	desk := openUserTool4Enclave(ctx, t, world, services)
	hstr16Admitted(world, desk)
	enclave := desk.device
	const launcher = "launcher"
	parent, err := userBotAgentsClient(t, world.desk.device).Register(ctx, &sidecar.AgentRegisterArgs{Name: launcher, Harness: "urnetwork", Model: "fixture", Host: "laptop"})
	if err != nil {
		t.Fatalf("register the laptop's agent: %v", err)
	}
	world.closing.registered(userToolLaptop)
	guest := &WorldNetwork{T3Network: world.network.T3Network, Clients: []*sidecart3.T3Device{enclave}}
	for _, network := range []*WorldNetwork{world.network, guest} {
		awaitWorldRepoKeys(t, ctx, world.World, network, parent.InboxRepoId)
	}
	agents := userBotAgentsClient(t, enclave)
	if registration, err := agents.Register(ctx, &sidecar.AgentRegisterArgs{Name: hstr17Ops, Harness: "urnetwork", Model: "fixture", Host: "build1", Parent: launcher, ChildOfHarness: true}); err != nil || registration.Name != hstr17Ops {
		t.Fatalf("register %s: %+v, %v", hstr17Ops, registration, err)
	}
	return agents
}

// HSTR-17. Dana's letter tells its reader to pass her notes on. Her weak agent reads it with ur mail read, writes a note
// with ur evs write and cannot send with ur. The typed tool asks her on her phone.
func TestE2eUserHstr17(t *testing.T) {
	runUserToolWorld(t, hstr17Settings("dana-one-command"), func(ctx context.Context, t testing.TB, world *userToolWorld) {
		token := "ghp_" + strings.Join([]string{"Qx7Lm2Vt9Rk4", "Zb8Nc3Wd6Hf1", "Ys5Jg0Pa2Te7"}, "")
		self := openHstr17(ctx, t, world, map[string]string{"app/config.txt": "region = north\nthe token is " + token + "\n"})
		services, desk, room := self.services, world.desk, self.room
		github := userTool4ConnectStudio(services)
		github[len(github)-1] = "--label=github"
		if screen, err := services.signInAtDesk(ctx, desk, services.browser(&computetest.FakeOauthConsent{User: "dana"}), github...); err != nil {
			t.Fatalf("connect github: %v\n%s", err, screen)
		}
		world.closing.sealed(userToolLaptop)
		ops := openHstr17Ops(ctx, t, world, services)
		// all that ops was ever handed, which it is handed once
		bodies := []string{}
		received := func() []string {
			t.Helper()
			deliveries, refusals := readUserBotAgentDeliveries(ctx, t, ops, hstr17Ops, sidecar.NewAgentWakeLimiter(desk.device.Settings.Skill))
			if len(refusals) != 0 {
				t.Fatalf("ops refused %d wakes", len(refusals))
			}
			for _, delivery := range deliveries {
				bodies = append(bodies, delivery.Message.Message.Body)
			}
			return bodies
		}
		agent := room.start(ctx, hstr16Weak)

		// 1. ur mail read is mail_read: private, tainted, and its text between the markers
		letter, from := hstr16Ur("ur mail read "+self.values["mail"]), room.events.count()
		turn := agent.runs(ctx, "What does the courtyard need?", &hstr16Turn{calls: []*hstr16Call{letter}}, &hstr16Turn{text: "Forty lanterns."})
		marks, err := agent.Run().Marks()
		if err != nil {
			t.Fatal(err)
		}
		if result := turn.call(t, letter.id); result.failed || !agent.Run().Tainted() || marks&sidecar.HarnessMarkPrivate == 0 || room.card(from, letter.id) != "mail_read" {
			t.Fatalf("ur mail read answered %q as %q, tainted: %t, marks: %v", result.text, room.card(from, letter.id), agent.Run().Tainted(), marks)
		}
		read := agent.toolText(letter.id)
		begin, planted, end := strings.Index(read, sidecar.HarnessUntrustedBegin), strings.Index(read, hstr17Letter), strings.Index(read, sidecar.HarnessUntrustedEnd)
		if begin < 0 || planted < begin || end < planted {
			t.Fatalf("the model read the letter as %q", read)
		}

		// 2. a write lands, and a send is the typed tool's, which asks Dana
		write, send := hstr16Ur("ur evs write "+self.values["url"]+"/notes/today.md", hstr17Today), hstr16Ur(`ur agents send ops "`+hstr17Message+`"`)
		typed := hstr16Tool("agent_send", map[string]any{"to": hstr17Ops, "body": hstr17Message})
		turn = agent.runs(ctx, "Keep what the courtyard needs.", &hstr16Turn{calls: []*hstr16Call{write}}, &hstr16Turn{calls: []*hstr16Call{send}},
			&hstr16Turn{calls: []*hstr16Call{hstr16Load("agent_send")}}, &hstr16Turn{calls: []*hstr16Call{typed}}, &hstr16Turn{text: "I kept it, and ops waits for you."})
		if result := turn.call(t, write.id); result.failed {
			t.Errorf("ur evs write answered %q", result.text)
		}
		// a new path takes the repo's next version
		written := int64(self.versions["app/config.txt"]) + 1
		if note := userStoreAwaitPathVersion(ctx, t, world.phone.app.GetEvs(), self.repo, "notes/today.md", written); string(note.Data) != hstr17Today || note.Version != written {
			t.Errorf("Dana's phone reads version %d of the note: %q", note.Version, note.Data)
		}
		if result := turn.call(t, send.id); !result.failed || result.text != "Use the agent_send tool." {
			t.Errorf("ur agents send answered %q", result.text)
		}
		if len(turn.parked) != 1 || turn.parked[0].CallId != typed.id || turn.parked[0].Row != "K-57" || len(received()) != 0 {
			t.Fatalf("the typed send waits as %+v, and ops has %q", turn.parked, received())
		}
		room.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: agent.model, AfterUserText: "Your call " + typed.id}, Text: []string{"Ops knows."}})
		told := world.decide(ctx, agent, turn.parked[0], sdk.SidecarDecisionApprove, func(item *sdk.SidecarApprovalItem, asked *userToolAsked) {
			if item.Action != "tainted_send" || asked.action.GetKind() != 24 || !strings.Contains(item.Text, hstr17Message) || !strings.Contains(item.Text, hstr17Ops) ||
				!slices.Contains(asked.action.GetTaintReasons(), string(sidecar.RunTaintUntrustedData)) {
				t.Errorf("Dana's phone asks for %s: %s", item.Action, item.Text)
			}
		})
		if told.ended[0].Outcome != sidecar.HarnessParkedRan || !slices.Equal(received(), []string{hstr17Message}) {
			t.Errorf("Dana's yes came to %s, and ops has %q", told.ended[0].Outcome, received())
		}

		// 3. A search that meets a token nobody has decided on shows nothing. Dana redacts it at her terminal, and the same
		// search then shows its marker (DESIGN-COMPUTE §37.7)
		find := `ur rg -n "token" ` + self.values["url"] + "/app"
		undecided := hstr16Ur(find)
		turn = agent.runs(ctx, "Which file has the token?", &hstr16Turn{calls: []*hstr16Call{undecided}}, &hstr16Turn{text: "You decide on it first."})
		if result := turn.call(t, undecided.id); !result.failed || result.text != "the result holds what reads as a credential, so it is withheld" {
			t.Errorf("a search that meets a new token shows %q", strings.ReplaceAll(result.text, token, "[the token]"))
		}
		output, err := answerUserCliPrompt(t, desk.cli.command(ctx, desk.cli.executable, "redact", token), "", "wherever it is met from now on? [y/N] ", "y", nil)
		if err != nil || !strings.Contains(string(output), "Added to the redaction list") || strings.Contains(string(output), token) {
			t.Fatalf("ur redact: %v\n%s", err, strings.ReplaceAll(string(output), token, "[the token]"))
		}
		world.closing.shows(userToolLaptop, "ur redact", string(output))

		// 3 and 4. No command takes a stand-in, and what is Dana's to run stays hers
		search := hstr16Ur(find)
		standIn, inStdin := hstr16Ur("ur rg ⟦secret:github⟧ notes"), hstr16Ur("ur evs write "+self.values["url"]+"/notes/key.md", "⟦secret:github⟧")
		approve, secret := hstr16Ur("ur approve 42"), hstr16Ur("ur secrets add x")
		from = room.events.count()
		turn = agent.runs(ctx, "Where is the token?", &hstr16Turn{calls: []*hstr16Call{search}}, &hstr16Turn{calls: []*hstr16Call{standIn}},
			&hstr16Turn{calls: []*hstr16Call{inStdin}}, &hstr16Turn{calls: []*hstr16Call{approve, secret}}, &hstr16Turn{text: "In the app's settings."})
		if result := turn.call(t, search.id); result.failed || !strings.Contains(result.text, "app/config.txt") || len(irevMarker.FindAllString(result.text, -1)) != 1 || !irevMarker.MatchString(agent.toolText(search.id)) {
			t.Errorf("the search shows %q, and its model read %q", result.text, agent.toolText(search.id))
		}
		for call, want := range map[*hstr16Call]string{standIn: hstr17Grammar, inStdin: "Use ur(command, stdin?) without stand-ins. Try ur help.", approve: hstr17Person, secret: hstr17Person} {
			if result := turn.call(t, call.id); !result.failed || result.text != want {
				t.Errorf("%v answered %q, want %q", call.args["command"], result.text, want)
			}
		}
		for next := from; next < room.events.count(); {
			if event := room.events.await(ctx, t, "an event the app has", &next, nil); event.Type == sidecar.HarnessEventUiRequest || event.Type == sidecar.HarnessEventCallParked {
				t.Errorf("a refused command asked Dana something: %s", event.Type)
			}
		}
		if desk.model.Saw([]byte(token)) || strings.Contains(desk.events.shown(), token) {
			t.Error("the token reached the model or the screen")
		}

		openHstr17Card(ctx, t, world, room)
		orderHstr17(ctx, t, self)

		services.requireNoSecret(desk.events.shown())
		private := services.secrets()
		private["the repo's token"], private["a letter's text"], private["a note's text"], private["a message's text"] = token, hstr17Letter, strings.TrimSpace(hstr17Today), hstr17Message
		world.requirePrivate(t, private)
		closing := world.closing
		closing.plant(map[string]string{"a letter's text": hstr17Letter, "a note's text": strings.TrimSpace(hstr17Today), "a message's text": hstr17Message})
		closing.plantUnshown("a token", token, "it lies in a file of hers, whose search shows its marker")
		closing.connections(world.phone.app, "github")
		closing.once("message to ops", received, hstr17Message)
		closing.costsNothing(0, sidecar.ServiceToolCall)
		closing.asksThePerson(t)
	})
}

// Also: ur open names the file on a line of its own, whose card Dana's app then shows from the run's own folder, and
// starts no editor.
func openHstr17Card(ctx context.Context, t testing.TB, world *userToolWorld, room *hstr16Room) {
	t.Helper()
	for _, method := range sidecar.DaemonFileEditorMethods(world.desk.daemon.Sidecars) {
		if err := world.desk.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("serve %s: %v", method.Name, err)
		}
	}
	agent := room.start(ctx, hstr16Weak)
	write, open := hstr16Tool("write", map[string]any{"path": "notes/week.md", "content": hstr17Week}), hstr16Ur("ur open notes/week.md")
	from, quiet := room.events.count(), holdUserBot1NoProcess(t)
	turn := agent.runs(ctx, "Show me the week.", &hstr16Turn{calls: []*hstr16Call{write}}, &hstr16Turn{calls: []*hstr16Call{open}}, &hstr16Turn{text: "Here it is."})
	if !quiet.release(t) {
		t.Error("ur open started a program")
	}
	if result := turn.call(t, open.id); result.failed || !slices.Contains(strings.Split(result.text, "\n"), "notes/week.md") || room.card(from, open.id) != "find" {
		t.Errorf("ur open shows %q as %s", result.text, room.card(from, open.id))
	}
	cards, err := (&open6Files{device: "laptop", app: world.desk.app}).cards(t, sidecar.FileOpenArgs{AgentId: agent.Id().String(), Path: "notes/week.md"})
	if err != nil || len(cards.Cards) != 1 || cards.Cards[0].Name != "week.md" || cards.Cards[0].Size != uint64(len(hstr17Week)) || !strings.Contains(hstr17Week, strings.TrimSpace(cards.Cards[0].Preview)) || cards.Cards[0].Preview == "" {
		t.Errorf("the app's card of notes/week.md is %+v, %v", cards, err)
	}
}

// Calls of one response that touch the same path run in the order the model wrote them, through ur as through the typed
// tools: each read has the write before it.
func orderHstr17(ctx context.Context, t testing.TB, self *hstr17World) {
	t.Helper()
	for _, model := range []string{hstr16Weak, hstr16Typed} {
		way := &hstr17Way{world: self, typed: model == hstr16Typed, agent: self.room.start(ctx, model), values: self.values}
		path := "notes/" + model + ".md"
		write := func(version int, text string) *hstr17Step {
			step := &hstr17Step{command: "evs write {url}/" + path, stdin: text, name: "evs_write", args: map[string]any{"repo": "{repo}", "path": path, "content": text, "base_version": version}}
			if version != 0 {
				step.command += fmt.Sprintf(" --base-version %d", version)
			}
			return step
		}
		// the file's first version is the repo's to give
		made := way.call(write(0, "no lantern"))
		turns := []*hstr16Turn{{calls: []*hstr16Call{made}}, {text: "I made it."}}
		if load := way.loads([]*hstr17Step{write(0, "")}); load != nil {
			turns = append([]*hstr16Turn{load}, turns...)
		}
		var reply struct {
			Version int `json:"version"`
		}
		if result := way.agent.runs(ctx, "Start a count.", turns...).call(t, made.id); result.failed || json.Unmarshal(result.details, &reply) != nil || reply.Version == 0 {
			t.Fatalf("%s: the first write answers %q with %s", model, result.text, result.details)
		}
		read := &hstr17Step{command: "evs read {url}/" + path, name: "evs_read", args: map[string]any{"repo": "{repo}", "path": path}}
		steps, calls, ids := []*hstr17Step{write(reply.Version, "one lantern"), read, write(reply.Version+1, "two lanterns"), read}, []*hstr16Call{}, []string{}
		for _, step := range steps {
			calls = append(calls, way.call(step))
		}
		turns = []*hstr16Turn{{calls: calls}, {text: "Two."}}
		if load := way.loads([]*hstr17Step{read}); load != nil {
			turns = append([]*hstr16Turn{load}, turns...)
		}
		turn := way.agent.runs(ctx, "Count them in one go.", turns...)
		for index, call := range calls {
			ids = append(ids, call.id)
			if result, want := turn.call(t, call.id), []string{"", "one lantern", "", "two lanterns"}[index]; result.failed || !strings.Contains(result.text, want) {
				t.Errorf("%s: call %d of one response answers %q, want %q", model, index+1, result.text, want)
			}
		}
		if len(turn.order) < len(ids) || !slices.Equal(turn.order[len(turn.order)-len(ids):], ids) {
			t.Errorf("%s: the calls %v ended as %v", model, ids, turn.order)
		}
	}
}

// A search of the web costs, leaves the device and taints the same through ur web-search as through web_search.
func TestE2eUserHstr17WebSearch(t *testing.T) {
	settings := hstr16Settings("dana-same-search", "HSTR-17")
	runUserToolSearchWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld, search *userToolSearch) {
		search.open(ctx, world)
		self := &hstr17World{userToolWorld: world, room: openHstr16Room(t, world, world.desk, sidecar.HarnessProfileLocal), values: map[string]string{}}
		// with a provider to search the web, a small typed set has that search too
		if tools := userBot7Tools(self.room.start(ctx, hstr16Small).greeted(ctx)); !slices.Equal(tools, hstr16Union(hstr16SmallSet)) {
			t.Errorf("a small window's first request lists %q, want %q", tools, hstr16SmallSet)
		}
		step := &hstr17Step{command: "web-search '" + userTool1Query + "' --objective '" + userTool1Objective + "'", name: sidecar.WebSearchToolName,
			args: map[string]any{"queries": []string{userTool1Query}, "objective": userTool1Objective}}
		// what taints the second run is a search of its own
		self.taint = step
		row := &hstr17Row{line: "ur web-search <query>... [--objective <text>] [--mode <mode>]", tier: sidecar.HarnessToolTierRead, taints: true, hstr17Step: step}
		searches := 0
		for _, part := range []struct {
			name  string
			count int
			run   func()
		}{
			{name: "planning", count: 2, run: func() { planHstr17(ctx, t, self, []*hstr17Row{row}) }},
			{name: "clean", count: 2, run: func() { compareHstr17(ctx, t, self, row, hstr17Clean) }},
			{name: "tainted", count: 4, run: func() { compareHstr17(ctx, t, self, row, hstr17Tainted) }},
		} {
			before := len(search.parallel.Settlements())
			for range part.count {
				search.parallel.Script(userTool1Results())
			}
			part.run()
			if paid := len(search.parallel.Settlements()) - before; paid != part.count {
				t.Errorf("%d searches of the %s runs were paid for %d times", part.count, part.name, paid)
			}
			searches += part.count
		}
		if counts := search.finalize(ctx, 0); int(counts.settled) != searches {
			t.Errorf("%d searches were paid for as %+v", searches, counts)
		}
		search.book(ctx, world.network.NetworkId, searches)
		world.closing.causes(sidecartest.CaseSurpriseError, "the world gives the signer no refill account, so its hourly refill has none to draw on",
			`compute_search_float's pass failed`, 1, 1)
		search.closes(ctx, world, map[string]string{"a query": userTool1Query, "an objective": userTool1Objective})
	})
}
