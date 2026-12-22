//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-2: what may reach a model from Sam's mailbox. Two settings decide it,
// each on its own: whether MCP sessions read mail and calendars at all
// (mcp_mail), and whether any model reads a sign-in code or link
// (sign_in_mail). Neither lets a search find the secret itself.
//
// The first test runs the stock Harness on a local model and two other
// harnesses over MCP, all on Sam's desk. The second takes the routes that leave
// it: a harness on its own vendor's plan, the gateway and the stock Harness on
// a model in a TEE, and the stock Harness on a provider that has none.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userScope2Code = "739104"
	// the part of the reset link that opens the account
	userScope2Secret = "mossgreen27lantern"
	userScope2Link   = "https://accounts.seed-shelf.example/password/reset?t=" + userScope2Secret
	// stands in both letters and in one of Sam's files
	userScope2Word        = "harpsichord"
	userScope2CodeSubject = "Your harpsichord club sign-in code"
	userScope2LinkSubject = "Reset your harpsichord club password"
	userScope2CodeForm    = "a sign-in code from seed-shelf.example (withheld)"
	userScope2LinkForm    = "a sign-in link from seed-shelf.example (withheld)"
	userScope2File        = "tuning.txt"
	userScope2Rehearsal   = "Harpsichord rehearsal"
	userScope2Guest       = "ines@quartet.example"
	userScope2McpOff      = "mcp_mail is off"
)

// One way a tool's answer reaches a model.
type userScope2Reader struct {
	name string
	// Calls a tool. It answers what the model was given, or why it was refused.
	call func(tool string, arguments map[string]any) (string, string)
	// nil for the stock Harness, which reads no resource
	session *mcpclient.ClientSession
}

type userScope2 struct {
	t       testing.TB
	sam     *userTool3
	readers []*userScope2Reader
	// the two letters' ids, as a mail tool names them
	code string
	link string
	// everything a model was given
	given []string
}

// Sam's desk has a file, a calendar and two letters that would let whoever
// reads them into an account.
func openUserScope2(ctx context.Context, t testing.TB, world *userToolWorld) *userScope2 {
	t.Helper()
	sam := openUserTool3(ctx, t, world)
	self := &userScope2{t: t, sam: sam}
	desk := world.desk
	// an app binds both itself, as its replica opens
	for _, computer := range world.network.Clients {
		writer := computer.Sidecar().EvsClient()
		awaitPassiveVaultT3(t, ctx, computer.Name+"'s signed index format", func(context.Context) (bool, error) {
			return writer.Format2Admitted(), nil
		})
		if err := computer.Sidecar().BindSearchWrites(writer); err != nil {
			t.Fatal(err)
		}
	}
	desk.core.BindMemberSearch(ctx, desk.device.EvsClient)
	desk.core.SetSearchConditions(true, true, false)
	desk.core.SetSearchForeground(true)

	repoId, err := world.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world.World, world.network, repoId)
	const notes = "The harpsichord is tuned on Mondays."
	if _, err := desk.core.EvsClient().Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{
		Path: userScope2File, Content: strings.NewReader(notes), Size: int64(len(notes)), Versioning: sidecar.EvsVersioningOn,
	}); err != nil {
		t.Fatalf("write Sam's file: %v", err)
	}
	standing := &userTool3Event{Uid: "setup@studio.example", Title: userTool3Setup, Start: sam.days.at(1, 9, 0), End: sam.days.at(1, 10, 0)}
	if err := sam.writeInApp(userTool3Label, "", standing); err != nil {
		t.Fatal(err)
	}
	sam.saveOnPhone(userTool3Label, userCalendarPassword, "Personal")
	sam.awaitLink(ctx, desk.core, userTool3Label)
	self.code = world.mail.deliver(ctx, t, &userToolLetter{
		From: "accounts@seed-shelf.example", Subject: userScope2CodeSubject,
		Body: "Your verification code is " + userScope2Code + ". It expires in ten minutes.",
	})
	self.link = world.mail.deliver(ctx, t, &userToolLetter{
		From: "accounts@seed-shelf.example", Subject: userScope2LinkSubject,
		Body: "Reset it here: " + userScope2Link + " within one hour.",
	})
	return self
}

// The stock Harness on the desk's local model, which reads each answer in a
// turn of its own.
func (self *userScope2) addHarness(ctx context.Context) {
	desk := self.sam.world.desk
	agent := desk.newAgent(ctx, "reader", sidecar.HarnessToolMailList, sidecar.HarnessToolMailRead, sidecar.HarnessToolSearch, sidecar.CalendarToolList)
	count := 0
	self.readers = append(self.readers, &userScope2Reader{name: "the stock Harness", call: func(tool string, arguments map[string]any) (string, string) {
		self.t.Helper()
		count++
		id, ask := fmt.Sprintf("read-%d", count), fmt.Sprintf("Look up %s, request %d.", tool, count)
		desk.script(
			userTool3Turn(&computetest.ScriptedMatch{UserText: ask}, userToolScriptedCall(self.t, id, tool, arguments)),
			userTool4Answered(id, "", "Done."),
		)
		call := desk.prompt(ctx, agent, ask).call(self.t, id)
		self.given = append(self.given, call.text)
		if call.failed {
			return "", call.text
		}
		return call.text, ""
	}})
}

// Another harness on the desk, which reads by MCP.
func (self *userScope2) addSession(ctx context.Context, by *userCalendarHarness) func() {
	self.t.Helper()
	session, _, _, closeMcp := userCalendarMcpOf(ctx, self.t, self.sam.world.desk.device, false, by)
	self.readers = append(self.readers, &userScope2Reader{name: by.Name, session: session, call: func(tool string, arguments map[string]any) (string, string) {
		self.t.Helper()
		reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: tool, Arguments: arguments})
		if err != nil {
			self.given = append(self.given, err.Error())
			return "", err.Error()
		}
		// both forms of the answer, of which a harness gives its model either
		texts := []string{}
		for _, content := range reply.Content {
			if text, ok := content.(*mcpclient.TextContent); ok {
				texts = append(texts, text.Text)
			}
		}
		structured, err := json.Marshal(reply.StructuredContent)
		if err != nil {
			self.t.Fatal(err)
		}
		self.given = append(self.given, append(texts, string(structured))...)
		if reply.IsError {
			return "", strings.Join(texts, "\n")
		}
		return string(structured), ""
	}})
	return closeMcp
}

// Reads by tool, which has to answer.
func (self *userScope2) read(reader *userScope2Reader, tool string, arguments map[string]any) string {
	self.t.Helper()
	answer, refusal := reader.call(tool, arguments)
	if refusal != "" {
		self.t.Fatalf("%s was refused %s: %s", reader.name, tool, refusal)
	}
	return answer
}

// Searches everything Sam's network holds. It answers what the model was
// given, and how many hits that holds.
func (self *userScope2) search(reader *userScope2Reader, query string) (string, int) {
	self.t.Helper()
	answer := self.read(reader, sidecar.HarnessToolSearch, map[string]any{
		"query": query, "scope": "network", "latest": true, "verify": "local", "untrusted": "include", "wait_ms": 5000,
	})
	if !strings.Contains(answer, `"complete":true`) {
		self.t.Fatalf("%s's search for %q did not finish: %s", reader.name, query, answer)
	}
	return answer, strings.Count(answer, `"hit_id"`)
}

// Fails where text holds the code or the link's secret part.
func (self *userScope2) requireWithheld(what string, text string) {
	self.t.Helper()
	for name, secret := range map[string]string{"the sign-in code": userScope2Code, "the reset link": userScope2Secret} {
		if strings.Contains(text, secret) {
			self.t.Errorf("%s held %s: %s", what, name, text)
		}
	}
}

// Waits until the desk's index holds both letters and the file, and the
// phone's both letters.
func (self *userScope2) awaitIndex(ctx context.Context, reader *userScope2Reader) {
	self.t.Helper()
	core, last := self.sam.world.desk.core, ""
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		window, done := context.WithTimeout(waitCtx, 10*time.Second)
		err := core.RunSearchBackgroundSync(window)
		done()
		answer, hits := self.search(reader, userScope2Word)
		if hits == 3 {
			return
		}
		last = fmt.Sprintf("%d hits after a sync that ended %v: %s", hits, err, answer)
		select {
		case <-waitCtx.Done():
			self.t.Fatalf("the desk never indexed the letters and the file: %s", last)
		case <-time.After(time.Second):
		}
	}
}

// What Sam's own phone finds of the mailbox.
func (self *userScope2) findOnPhone(ctx context.Context, query string) int {
	self.t.Helper()
	search := self.sam.world.phone.app.GetSearch()
	search.SetForeground(true)
	search.SetConditions(true, true, false)
	mailboxId, err := sdk.IdFromBytes(self.sam.world.mail.mailbox.MailboxId.Bytes())
	if err != nil {
		self.t.Fatal(err)
	}
	repos := sdk.NewIdList()
	repos.Add(mailboxId)
	return len(readUserFindResults(ctx, self.t, search, &sdk.SidecarSearchQuery{
		Text: query, Scope: sdk.SidecarSearchScopeLatest, RepoIds: repos, Remote: sdk.SidecarSearchRemoteOff,
	}))
}

// No model is given either secret, and no search finds one.
func (self *userScope2) checkDefaults(ctx context.Context) {
	self.t.Helper()
	for _, reader := range self.readers {
		listed := self.read(reader, sidecar.HarnessToolMailList, map[string]any{"unread": true})
		if !strings.Contains(listed, self.code) || !strings.Contains(listed, self.link) || !strings.Contains(listed, userScope2CodeSubject) {
			self.t.Errorf("%s listed the letters as %s", reader.name, listed)
		}
		for id, want := range map[string][]string{
			self.code: {userScope2CodeForm, userScope2CodeSubject, "accounts@seed-shelf.example"},
			self.link: {userScope2LinkForm, userScope2LinkSubject, "accounts@seed-shelf.example"},
		} {
			read := self.read(reader, sidecar.HarnessToolMailRead, map[string]any{"id": id})
			for _, text := range want {
				if !strings.Contains(read, text) {
					self.t.Errorf("%s read a letter without %q: %s", reader.name, text, read)
				}
			}
		}
		found, hits := self.search(reader, userScope2Word)
		if hits != 3 || !strings.Contains(found, userScope2CodeForm) || !strings.Contains(found, userScope2LinkForm) {
			self.t.Errorf("%s's search found %d of the letters and the file: %s", reader.name, hits, found)
		}
		if reader.session != nil {
			for _, uri := range self.resources() {
				resource, err := reader.session.ReadResource(ctx, &mcpclient.ReadResourceParams{URI: uri})
				if err != nil {
					self.t.Errorf("%s could not open %s: %v", reader.name, uri, err)
					continue
				}
				encoded, err := json.Marshal(resource)
				if err != nil {
					self.t.Fatal(err)
				}
				self.given = append(self.given, string(encoded))
			}
		}
	}
	self.requireWithheld("what the models were given", strings.Join(self.given, "\n"))
	if model := self.sam.world.desk.model; model.Saw([]byte(userScope2Code)) || model.Saw([]byte(userScope2Secret)) {
		self.t.Error("the local model was given a sign-in secret")
	}
	self.checkNoMatch(ctx)
}

// The mailbox's addresses over MCP: Sam's, and the letter with the code.
func (self *userScope2) resources() []string {
	mailbox := self.sam.world.mail.mailbox
	return []string{mcp.McpMailUri(mailbox.Address), "ur://mail/" + mailbox.MailboxId.String() + "/" + self.code}
}

// Neither secret is in an index, whatever the settings let a model read.
func (self *userScope2) checkNoMatch(ctx context.Context) {
	self.t.Helper()
	for _, secret := range []string{userScope2Code, userScope2Secret} {
		for _, reader := range self.readers {
			if found, hits := self.search(reader, secret); hits != 0 {
				self.t.Errorf("%s's search for a sign-in secret found %d: %s", reader.name, hits, found)
			}
		}
		if hits := self.findOnPhone(ctx, secret); hits != 0 {
			self.t.Errorf("Sam's phone finds %d messages by a sign-in secret", hits)
		}
	}
}

// Sam changes one setting at the desk's terminal.
func (self *userScope2) set(ctx context.Context, setting string) {
	self.t.Helper()
	cli := self.sam.world.desk.cli
	terminal := startUserToolTerminal(self.t, cli.command(ctx, cli.executable, "models", "set", setting))
	terminal.expect("set the models key? [y/N] ")
	terminal.answer("y")
	if screen, err := terminal.wait(); err != nil {
		self.t.Fatalf("ur models set %s: %v\n%s", setting, err, screen)
	}
}

// With sign-in mail allowed a model reads both letters whole.
func (self *userScope2) checkAllowed(reader *userScope2Reader) {
	self.t.Helper()
	if read := self.read(reader, sidecar.HarnessToolMailRead, map[string]any{"id": self.code}); !strings.Contains(read, userScope2Code) {
		self.t.Errorf("%s was kept from the code Sam allowed: %s", reader.name, read)
	}
	if read := self.read(reader, sidecar.HarnessToolMailRead, map[string]any{"id": self.link}); !strings.Contains(read, userScope2Secret) {
		self.t.Errorf("%s was kept from the link Sam allowed: %s", reader.name, read)
	}
}

// With MCP mail off no MCP session reaches the mailbox or the calendar by any
// path, though sign-in mail is still allowed.
func (self *userScope2) checkMcpOff(ctx context.Context) {
	self.t.Helper()
	days := self.sam.days
	for _, reader := range self.readers {
		if reader.session == nil {
			continue
		}
		for tool, arguments := range map[string]map[string]any{
			sidecar.HarnessToolMailList: {"unread": true},
			sidecar.HarnessToolMailRead: {"id": self.code},
			sidecar.CalendarToolList:    {"start": days.text(0, 0, 0), "end": days.text(7, 0, 0)},
		} {
			if answer, refusal := reader.call(tool, arguments); answer != "" || !strings.Contains(refusal, userScope2McpOff) {
				self.t.Errorf("%s still has %s: %s%s", reader.name, tool, answer, refusal)
			}
		}
		for _, uri := range self.resources() {
			if resource, err := reader.session.ReadResource(ctx, &mcpclient.ReadResourceParams{URI: uri}); err == nil || !strings.Contains(err.Error(), userScope2McpOff) {
				self.t.Errorf("%s still opens %s: %+v, %v", reader.name, uri, resource, err)
			}
		}
		found, hits := self.search(reader, userScope2Word)
		if hits != 1 || !strings.Contains(found, userScope2File) || strings.Contains(found, "seed-shelf") || strings.Contains(found, self.code) {
			self.t.Errorf("%s's search found %d with mail off, want Sam's file alone: %s", reader.name, hits, found)
		}
	}
}

// Sam's assistant adds a rehearsal with a guest. Nothing it read taints the
// run, and it waits for Sam all the same. The card of the event it then added
// says who approved it and opens it in the calendar, and takes nothing back.
func (self *userScope2) inviteGuest(ctx context.Context) {
	self.t.Helper()
	const ask = "Add Thursday's rehearsal and invite Ines."
	t, sam := self.t, self.sam
	world, desk, days := sam.world, sam.world.desk, sam.days
	agent := desk.newAgent(ctx, "planner", userTool3Writes...)
	desk.script(userToolPlanned(t,
		userTool3Turn(&computetest.ScriptedMatch{UserText: ask}, userToolScriptedCall(t, "invite", sidecar.CalendarToolAdd, map[string]any{
			"events": []any{map[string]any{"title": userScope2Rehearsal, "start": days.text(3, 19, 0), "attendees": []string{userScope2Guest}}},
		})),
		userTool4Answered("invite", "This hasn't happened yet", "It waits for you."),
	)...)
	turn := desk.prompt(ctx, agent, ask)
	parked := sam.parked(turn, "invite")
	if agent.Run().Tainted() || len(sam.services.calendar.Writes()) != 0 {
		t.Fatalf("the run is tainted=%t and %d writes ran before Sam decided", agent.Run().Tainted(), len(sam.services.calendar.Writes()))
	}
	from := desk.events.count()
	desk.script(userTool3Told("invite", "Ines is invited."))
	world.decideEvents(ctx, agent, parked, []int64{0}, func(item *sdk.SidecarApprovalItem, asked *userToolAsked) {
		cards, _ := sam.card(item, asked)
		if len(cards) != 1 || cards[0].Attendees.Len() != 1 || !strings.Contains(cards[0].Attendees.Get(0), userScope2Guest) || cards[0].Title != userScope2Rehearsal {
			t.Fatalf("the phone asked Sam about %+v", cards)
		}
	})
	held := sam.events()[userScope2Rehearsal]
	if writes := sam.services.calendar.Writes(); held == nil || len(writes) != 1 || !writes[0].Applied {
		t.Fatalf("Sam's calendar took %d writes and holds the rehearsal as %+v", len(writes), held)
	}

	shown := desk.events.await(ctx, t, "the added event's card", &from, func(event *sidecar.HarnessEvent) bool { return event.Type == "calendar_event" })
	var card map[string]any
	if !shown.Decode("card", &card) {
		t.Fatalf("the added event's card does not read: %s", shown.Field("card"))
	}
	phone := world.phone.app.Core().Identity()
	if card["state"] != "written" || card["uid"] != held.Uid || card["approver_device"] != phone.SidecarId.String() ||
		card["approver"] != world.network.MemberId().String() || card["automatic"] != nil {
		t.Fatalf("the added event's card reads %s, want %s approved on the phone %s", shown.Field("card"), held.Uid, phone.SidecarId)
	}
	lines, err := sidecar.HarnessEventTerminalRendering(shown.Type)(shown)
	if err != nil || len(lines) != 1 || !strings.Contains(lines[0], "approved by") || !strings.Contains(lines[0], "open it in your calendar app") {
		t.Fatalf("the terminal shows the added event as %q: %v", lines, err)
	}

	// no surface takes a calendar write back (QD-1662)
	if _, ok := reflect.TypeFor[*sdk.SidecarCalendar]().MethodByName("Undo"); ok {
		t.Error("the app offers to undo a calendar write")
	}
	usage, usageError, err := desk.run(ctx, "calendar", "undo", held.Uid)
	if err == nil || strings.Contains(strings.ToLower(string(shown.Field("card"))), "undo") {
		t.Errorf("ur calendar undo answered %s%s, and the card reads %s", usage, usageError, shown.Field("card"))
	}
}

// By default no model reads a sign-in secret and every harness reads the mail
// around it. Sam lets models read sign-in mail, then takes mail from every MCP
// session. The two settings leave each other alone, and a search finds neither
// secret under any of them.
func TestE2eUserScope2(t *testing.T) {
	qualification := readUserToolQualification(t, "SCOPE-2")
	settings := userTool3Settings("sam-scope")
	settings.Mail = true
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		self := openUserScope2(ctx, t, world)
		self.t = t
		for _, by := range []*userCalendarHarness{
			{Name: "calendar-summary", SessionId: "studio-booking", Pid: 12001}, {Name: "mail-digest", SessionId: "studio-digest", Pid: 12011},
		} {
			defer self.addSession(ctx, by)()
		}
		self.awaitIndex(ctx, self.readers[0])
		self.addHarness(ctx)
		awaitPassiveVaultT3(t, ctx, "both letters in the phone's search", func(ctx context.Context) (bool, error) {
			return self.findOnPhone(ctx, userScope2Word) == 2, nil
		})
		self.checkDefaults(ctx)
		self.requireWithheld("the devices' logs", self.sam.logged())

		self.set(ctx, "--sign-in-mail=allow")
		for _, reader := range self.readers {
			self.checkAllowed(reader)
		}
		if !world.desk.model.Saw([]byte(userScope2Code)) || !world.desk.model.Saw([]byte(userScope2Secret)) {
			t.Error("the local model was not given what Sam allowed")
		}
		self.checkNoMatch(ctx)

		self.set(ctx, "--mcp-mail=off")
		self.checkMcpOff(ctx)
		// the switch is the MCP sessions' alone
		self.checkAllowed(self.readers[len(self.readers)-1])
		self.set(ctx, "--sign-in-mail=withhold")
		self.checkMcpOff(ctx)
		self.set(ctx, "--mcp-mail=on")
		for _, reader := range self.readers {
			if read := self.read(reader, sidecar.HarnessToolMailRead, map[string]any{"id": self.code}); !strings.Contains(read, userScope2CodeForm) || strings.Contains(read, userScope2Code) {
				t.Errorf("%s read the code withheld again as %s", reader.name, read)
			}
		}

		self.inviteGuest(ctx)
		// the setup's own message and the two letters
		world.mail.requireUnread(ctx, t, 3)
		self.requireWithheld("the devices' logs", self.sam.logged())
		self.sam.requireNoCredential(append(self.given, self.sam.logged())...)
		if err := world.desk.record.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if qualification != nil {
			reader, runId := world.phoneRecord.SessionReader(), world.desk.last.agent.Run().Id()
			qualification.interruptRead(ctx, t, world.World, reader, world.vaultId, runId)
			self.sam.session(ctx, reader, runId, "Ines is invited.")
		}
		world.requirePrivate(t, map[string]string{"the sign-in code": "code is " + userScope2Code, "the reset link": userScope2Secret,
			"the app password": userCalendarPassword, "an event's title": userScope2Rehearsal})
		qualification.hold()
	})
}

// A route a model outside the desk is reached by.
type userScope2Route struct {
	name string
	// Has the route's model read the letter, and answers what it was given.
	read func(mail *userFlMail) string
	// Whether the model's side holds text.
	saw func(text string) bool
}

const (
	userScope2EveryLetters = "Your sign-in code"
	userScope2EveryAnswer  = "I read the letter."
)

// The routes that leave the desk read the same letter by the same two rules.
// Each model's own side is asked what it received.
func TestE2eUserScope2EveryModel(t *testing.T) {
	closing := newUserFlToolClose(t, "SCOPE-2")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	texts := userFlHarnessDisclosures(t)
	runUserFlWorld(t, closing, texts, configureUserFlGatewayWorld, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		network := world.addNetwork(ctx, "dana", 2, world.configureDirectDevice)
		smoke := defaultWorldSmokeSettings()
		if err := worldAgeNetwork(ctx, network.NetworkId, smoke.Mail.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), string(userFl4Policy(t, smoke.Mail.AclGrants))); err != nil {
			t.Fatal(err)
		}
		mailbox := worldSmokeMailInbound(t, world.World, smoke, network)
		// each route reads letters of its own, so its model's side names it
		letters := map[string]*userFlMail{}
		codes := map[string]string{"claude": "618204", "codex": "274915", "gateway": "530871", "tee": "946302", "remote": "185647"}
		for name, code := range codes {
			message := deliverUserFlMail(t, ctx, world.World, mailbox, userScope2EveryLetters+" for "+name, "Your verification code is "+code+".")
			letters[name] = newUserFlMail(t, message.Read.RepoId, message.Entry.Entry, mcp.McpTrustUntrusted)
		}
		place := &userFlPlace{world: world, store: &userPlanHostedStore{world: world.World}, networkId: sidecar.Id(network.NetworkId),
			member: setUpUserFlMember(t, ctx, world, nil, userFlDevicesOf(t, network.Clients...)...), closing: closing}
		place.fund(t, ctx)
		laptop := newUserFlLaptop(t, ctx, executable, place.member.devices[0], place.member.infers[0].Router)
		for _, tier := range []string{"opus", "sonnet", "haiku"} {
			laptop.cli.setModels(t, ctx, userFlTierArgs(userFlClaude, tier)...)
		}
		laptop.install(t, ctx, userFlClaude, "--gateway")
		laptop.install(t, ctx, userFlCodex)
		acknowledgeUserPlanDisclosure(t, ctx, laptop.cli, directFixtureDisclosure)

		sessions := map[string]*userFlSession{
			"claude": laptop.open(t, ctx, userFlClaude, "dana-claude", "claude"),
			"codex":  laptop.open(t, ctx, userFlCodex, "dana-codex", "codex"),
		}
		for _, session := range sessions {
			session.prompt(t, "Read my newest letter.")
		}
		scriptUserFlTeeCalls(t, world, 1)
		sessions["gateway"] = laptop.open(t, ctx, userFlClaude, "dana-gateway", "ur", "claude")
		sessions["gateway"].prompt(t, "Read my newest letter.")

		harness, err := network.Owner().Sidecar().Harness()
		if err != nil {
			t.Fatal(err)
		}
		vendorSaw := func(text string) bool { return laptop.vendor.saw(0, text) }
		teeSaw := func(text string) bool { return userFlTeeSaw(world, text) }
		mcpRead := func(name string) func(*userFlMail) string {
			return func(mail *userFlMail) string {
				t.Helper()
				if name == "gateway" {
					scriptUserFlTeeCalls(t, world, 1)
				}
				return mail.text(t, sessions[name])
			}
		}
		// the stock Harness on model, which script has read a letter and then answer
		stock := func(model string, script func(callId string, arguments string)) func(*userFlMail) string {
			agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-" + model, Model: model, Tools: []string{sidecar.HarnessToolMailRead}})
			if err != nil {
				t.Fatalf("start an agent on %s: %v", model, err)
			}
			t.Cleanup(func() { agent.Close() })
			events := newUserToolEvents()
			t.Cleanup(agent.Subscribe(func(event *sidecar.HarnessEvent) {
				if encoded, err := json.Marshal(event); err == nil {
					events.OnEvent(string(encoded))
				}
			}))
			count, next := 0, 0
			return func(mail *userFlMail) string {
				t.Helper()
				count++
				callId := fmt.Sprintf("read-%d", count)
				arguments, err := json.Marshal(mail.read.args)
				if err != nil {
					t.Fatal(err)
				}
				script(callId, string(arguments))
				if err := agent.Prompt(ctx, "Read my newest letter.", nil); err != nil {
					t.Fatalf("ask the agent on %s: %v", model, err)
				}
				ended := events.await(ctx, t, "the letter read on "+model, &next, func(event *sidecar.HarnessEvent) bool {
					return event.Type == sidecar.HarnessEventToolExecutionEnd
				})
				if err := agent.WaitForIdle(ctx); err != nil {
					t.Fatalf("the agent on %s did not finish: %v", model, err)
				}
				return string(ended.Field("result"))
			}
		}
		routes := []*userScope2Route{
			{name: "claude", read: mcpRead("claude"), saw: vendorSaw},
			{name: "codex", read: mcpRead("codex"), saw: vendorSaw},
			{name: "gateway", read: mcpRead("gateway"), saw: teeSaw},
			{name: "tee", saw: teeSaw, read: stock(teeWorldModel, func(callId string, arguments string) {
				usage := &computetest.FakeInferenceUsage{InputTokens: userFlTeeInputTokens, OutputTokens: userFlTeeOutputTokens}
				for _, turn := range []*computetest.FakeTeeTurn{
					{Usage: usage, ToolCalls: []*computetest.FakeTeeToolCall{{Id: callId, Name: sidecar.HarnessToolMailRead, Arguments: arguments}}},
					{Usage: usage, Text: userScope2EveryAnswer},
				} {
					if err := world.chutes.Script(turn); err != nil {
						t.Fatal(err)
					}
				}
			})},
		}
		// the provider keeps no body, so the answer it gives names what the call held
		remoteForm := userScope2CodeForm
		remote := stock(directFixtureModel, func(callId string, arguments string) {
			usage := &computetest.FakeInferenceUsage{InputTokens: 70, OutputTokens: 20}
			world.provider.Script(&computetest.FakeInferenceTurn{Usage: usage, ToolCalls: []*computetest.ScriptedToolCall{
				{Id: callId, Name: sidecar.HarnessToolMailRead, Arguments: arguments}}})
			world.provider.Script(&computetest.FakeInferenceTurn{Usage: usage, Match: remoteForm, Deltas: []string{userScope2EveryAnswer}})
		})

		sender := world.dnssec.sender.Domain()
		withheld := "a sign-in code from " + sender + " (withheld)"
		read := func(allowed bool) {
			t.Helper()
			for _, route := range routes {
				code := codes[route.name]
				text := route.read(letters[route.name])
				switch {
				case allowed && (!strings.Contains(text, code) || !route.saw(code)):
					t.Errorf("the %s route kept the code Dana allowed from its model: %s", route.name, text)
				case !allowed && (!strings.Contains(text, withheld) || strings.Contains(text, code) || !route.saw(withheld) || route.saw(code)):
					t.Errorf("the %s route gave its model the letter as %s", route.name, text)
				}
			}
			remoteForm = withheld
			if allowed {
				remoteForm = codes["remote"]
			}
			calls := len(world.provider.Calls())
			text := remote(letters["remote"])
			if !strings.Contains(text, remoteForm) || !allowed && strings.Contains(text, codes["remote"]) {
				t.Errorf("the provider's route gave its model the letter as %s", text)
			}
			if got := len(world.provider.Calls()) - calls; got != 2 || world.provider.Remaining() != 0 {
				t.Errorf("the provider was asked %d times with %d answers left, want 2 calls that held %q", got, world.provider.Remaining(), remoteForm)
			}
		}
		read(false)
		laptop.cli.setModels(t, ctx, "--sign-in-mail=allow")
		read(true)

		laptop.cli.setModels(t, ctx, "--mcp-mail=off")
		for _, name := range slices.Sorted(maps.Keys(sessions)) {
			if name == "gateway" {
				scriptUserFlTeeCalls(t, world, 1)
			}
			reply := sessions[name].tool(t, letters[name].read.name, letters[name].read.args)
			if len(reply.Result) != 0 || !strings.Contains(reply.Refusal, userScope2McpOff) {
				t.Errorf("the %s session still reads mail: %q %s", name, reply.Refusal, reply.Result)
			}
		}
		// a stock agent is no MCP session
		if text := remote(letters["remote"]); !strings.Contains(text, codes["remote"]) {
			t.Errorf("the switch for MCP sessions took mail from the stock Harness: %s", text)
		}
		for name, session := range sessions {
			session.close(t)
			session.show(t, closing, codes[name])
		}
		closing.finish(ctx, t)
	})
}
