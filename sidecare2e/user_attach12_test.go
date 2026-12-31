//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-12: Sam keeps two dates of four an agent offers, on a CalDAV calendar,
// then on Google's and on Microsoft's. The provider takes the first and its
// answer is lost, and it can't be read back until later. The same use then ends each event
// under the id Sam approved. Last, Sam searches for a shop's sign-in letter at
// the desk's terminal, and on his phone through his own indexer (QD-1500,
// QD-1617). TOOL-3's world holds the providers and the mail.

package sidecare2e

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userAttach12Code   = "771904"
	userAttach12Domain = "seed-shelf.example"
	// a word of the sign-in letter alone
	userAttach12Word = "tarragon"
	// Sam's third calendar, at Microsoft
	userAttach12Club        = "club"
	userAttach12ClubAccount = "sam.club"
)

// Sam's two calendars, a private one and work's, and what an agent may read and write of each.
func TestE2eUserAttach12(t *testing.T) {
	qualification := readUserToolQualification(t, "ATTACH-12")
	runUserToolWorld(t, userAttach12Settings("sam-retry"), func(ctx context.Context, t testing.TB, world *userToolWorld) {
		sam := openUserTool3(ctx, t, world)
		desk := world.desk
		indexUserAttach12Mail(ctx, t, world)
		sam.saveOnPhone(userTool3Label, userCalendarPassword, "Personal")
		sam.awaitLink(ctx, desk.core, userTool3Label)
		workId := sam.openWork()
		sam.connectWork(ctx)
		clubId := connectUserAttach12Club(ctx, sam)
		agent := desk.newAgent(ctx, "secretary", userTool3Writes...)

		dates := []*userAttach12Dates{
			{
				sam: sam, agent: agent, name: "home", label: userTool3Label, protocol: computetest.FakeCalendarCaldav, method: http.MethodPut, day: 1,
				titles: []string{"Pottery taster", "Lantern walk", "Kite repair", "Harbor supper"},
				held: func(title string, digits string) bool {
					event := sam.events()[title]
					return event != nil && event.Uid == digits+"@ur.io"
				},
			},
			{
				sam: sam, agent: agent, name: "work", label: userTool3Work, protocol: computetest.FakeCalendarGoogle, method: http.MethodPost, day: 8,
				titles: []string{"Paint delivery", "Costume parade", "Prop count", "Stage rehearsal"},
				held: func(title string, digits string) bool {
					held, ok := sam.services.calendar.GoogleEvent(userTool3WorkAccount, workId, digits)
					var event struct {
						Summary string `json:"summary"`
					}
					return ok && json.Unmarshal(held, &event) == nil && event.Summary == title
				},
			},
			{
				sam: sam, agent: agent, name: "club", label: userAttach12Club, protocol: computetest.FakeCalendarMicrosoft, method: http.MethodPost, day: 15,
				titles: []string{"Rowing trial", "Lamp workshop", "Net mending", "Boathouse dinner"},
				held: func(title string, digits string) bool {
					return slices.ContainsFunc(sam.services.calendar.Writes(), func(write *computetest.FakeCalendarWrite) bool {
						var event struct {
							Subject string `json:"subject"`
						}
						return write.Protocol == computetest.FakeCalendarMicrosoft && write.Applied && write.TransactionId == digits &&
							json.Unmarshal(write.Body, &event) == nil && event.Subject == title
					})
				},
			},
		}
		for _, each := range dates {
			each.keepTwo(ctx)
			each.offerAgain(ctx)
		}
		if taken := len(sam.services.calendar.Writes()); taken != 6 || len(sam.services.calendar.Notices()) != 0 {
			t.Errorf("the three calendars took %s and mailed %d people, want one write for each date Sam kept",
				userTool3WritesNamed(sam.services.calendar.Writes()), len(sam.services.calendar.Notices()))
		}
		if count := sam.services.calendar.GraphEventCount(userAttach12ClubAccount, clubId); count != 2 {
			t.Errorf("Microsoft keeps %d events, want the two dates Sam kept", count)
		}

		deliverUserAttach12(ctx, t, world)
		searchUserAttach12Desk(ctx, t, world)
		searchUserAttach12Phone(ctx, t, world)
		// the setup's own letter and the shop's
		world.mail.requireUnread(ctx, t, 2)

		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		reader := world.phoneRecord.SessionReader()
		qualification.interruptRead(ctx, t, world.World, reader, world.vaultId, agent.Run().Id())
		session := sam.session(ctx, reader, agent.Run().Id(), "Both club dates are there already.")
		if strings.Contains(session, userAttach12Code) || !strings.Contains(session, "Harbor supper") {
			t.Error("the signed session on Sam's phone holds the sign-in code, or misses a date the agent offered")
		}
		sam.services.requireNoSecret(desk.events.shown(), session, sam.logged())
		sam.requireNoCredential(desk.events.shown(), session, sam.logged())
		private := sam.services.secrets()
		private["the app password"], private["the sign-in code"] = userCalendarPassword, "code "+userAttach12Code
		private["a kept date"], private["a declined date"], private["a searched word"] = "Lantern walk", "Pottery taster", "Tarragon Seeds"
		world.requirePrivate(t, private)
		closing := world.closing
		closing.plant(map[string]string{"a kept date": "Lantern walk", "a declined date": "Pottery taster", "a letter's subject": "Tarragon Seeds"})
		closing.plantUnshown("the sign-in code", "code "+userAttach12Code, "every search withholds it")
		closing.sealed(userToolPhone)
		// the work and the club account's connections, and their calendars' links
		closing.sealed(userToolLaptop, userToolLaptop, userToolLaptop, userToolLaptop)
		closing.registered(userToolLaptop)
		// Sam's other computer, which answers his phone's searches
		closing.signed("indexer_set by " + userToolLaptop + " 2")
		closing.reached = true
		held := func() []string {
			titles := []string{}
			for _, title := range sam.titles() {
				if slices.Contains(dates[0].titles, title) {
					titles = append(titles, title)
				}
			}
			for _, each := range dates[1:] {
				for index, title := range each.titles {
					if each.held(title, each.digits(each.name+"-dates", index)) {
						titles = append(titles, title)
					}
				}
			}
			return titles
		}
		closing.once("calendar event", held, "Lantern walk", "Harbor supper", "Costume parade", "Stage rehearsal", "Lamp workshop", "Boathouse dinner")
		for _, declined := range []string{"Pottery taster", "Kite repair", "Paint delivery", "Prop count", "Rowing trial", "Net mending"} {
			closing.Effects().Refused("calendar event", declined)
		}
		closing.costsNothing(0, "the agent's own model")
		closing.shows(userToolPhone, "the session", session, "Harbor supper")
		closing.asksThePerson(t)
		qualification.hold()
	})
}

// ATTACH-12's search as an agent makes it, with the Harness's search tool and
// with MCP's, of the desk's own mail. A tool's search asks no other device
// (D-MCP-20).
func TestE2eUserAttach12AgentSearch(t *testing.T) {
	qualification := readUserToolQualification(t, "ATTACH-12")
	runUserToolWorld(t, userAttach12Settings("sam-agent-search"), func(ctx context.Context, t testing.TB, world *userToolWorld) {
		desk := world.desk
		indexUserAttach12Mail(ctx, t, world)
		// an answer of the mailbox's store is lost while the desk indexes the letter, which then has to hold all of it: the
		// searches read that index alone
		disturbed := qualification.disturb(t, world.World, userLostRead(1, world.mail.mailbox.MailboxId))
		deliverUserAttach12(ctx, t, world)
		disturbed()
		args := func(query string) map[string]any {
			return map[string]any{"query": query, "repos": []string{world.mail.mailbox.MailboxId.String()}, "latest": true, "untrusted": "include", "wait_ms": 10000}
		}
		const ask, callId = "Look for tarragon in my mail.", "mail-search"
		desk.script(
			userTool3Turn(&computetest.ScriptedMatch{UserText: ask}, userToolScriptedCall(t, callId, sidecar.HarnessToolSearch, args(userAttach12Word))),
			userTool4Answered(callId, "(withheld)", "There is a sign-in letter, and its code is withheld."),
		)
		agent := desk.newAgent(ctx, "secretary", sidecar.HarnessToolSearch)
		call := desk.prompt(ctx, agent, ask).call(t, callId)
		native := &sidecar.SearchToolResult{}
		if err := json.Unmarshal(call.details, native); call.failed || err != nil {
			t.Fatalf("the Harness's search answered %s: %v", call.text, err)
		}
		requireUserAttach12Hit(t, "the Harness's search", native, call.text+string(call.details))

		session, _, _, closeMcp := userCalendarMcp(ctx, t, desk.device)
		defer closeMcp()
		overMcp := func(query string) (*sidecar.SearchToolResult, string) {
			t.Helper()
			reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: sidecar.HarnessToolSearch, Arguments: args(query)})
			if err != nil || reply == nil || reply.IsError {
				t.Fatalf("the MCP search answered %+v: %v", reply, err)
			}
			shown, err := json.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}
			result := &sidecar.SearchToolResult{}
			userTool1Structured(t, reply, result)
			return result, string(shown)
		}
		result, shown := overMcp(userAttach12Word)
		requireUserAttach12Hit(t, "the MCP search", result, shown)
		for _, spelled := range userAttach12Spelled() {
			if result, _ := overMcp(spelled); len(result.Hits) != 0 {
				t.Errorf("the code %q finds %d letters over MCP", spelled, len(result.Hits))
			}
			if desk.model.Saw([]byte(spelled)) || strings.Contains(desk.events.shown(), spelled) {
				t.Errorf("the sign-in code reached the model or the app as %q", spelled)
			}
		}

		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		reader := world.phoneRecord.SessionReader()
		recorded := (&userTool3{t: t, world: world}).session(ctx, reader, agent.Run().Id(), "its code is withheld.")
		for _, spelled := range userAttach12Spelled() {
			if strings.Contains(recorded, spelled) {
				t.Errorf("the signed session on Sam's phone holds the sign-in code as %q", spelled)
			}
		}
		world.requirePrivate(t, map[string]string{"the sign-in code": "code " + userAttach12Code, "a searched word": "Tarragon Seeds"})
		closing := world.closing
		closing.leaveOut("a search writes and sends nothing", sidecartest.CaseCheckOnce)
		closing.plant(map[string]string{"a letter's subject": "Tarragon Seeds"})
		closing.plantUnshown("the sign-in code", "code "+userAttach12Code, "every search withholds it")
		closing.registered(userToolLaptop)
		closing.costsNothing(0, "the agent's own model")
		closing.shows(userToolPhone, "the session", recorded, "its code is withheld.")
		closing.staysHome = true
		qualification.hold()
	})
}

// TOOL-3's world with Sam's mail, whose desk also serves ur search.
func userAttach12Settings(name string) *userToolWorldSettings {
	settings := userTool3Settings(name)
	settings.Mail, settings.Close = true, "ATTACH-12"
	configure, methods := settings.ConfigureComputer, settings.DeskMethods
	settings.ConfigureComputer = func(name string, device *sidecar.SidecarSettings) {
		configure(name, device)
		// a computer may answer the searches of Sam's phone
		device.Search.RemoteServe = true
	}
	settings.DeskMethods = func(device *sidecart3.T3Device) []*sidecar.DaemonMethod {
		return slices.Concat(methods(device), sidecar.DaemonSearchMethods(nil))
	}
	return settings
}

// Has each of Sam's computers index the mail that arrives from here on as it
// stores it.
func indexUserAttach12Mail(ctx context.Context, t testing.TB, world *userToolWorld) {
	t.Helper()
	for _, device := range world.network.Clients {
		writer, err := device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if err := device.Sidecar().BindSearchWrites(writer); err != nil {
			t.Fatal(err)
		}
	}
}

// Sam signs in to Microsoft at the desk and links the club's calendar there.
// Returns the calendar's id at the provider.
func connectUserAttach12Club(ctx context.Context, sam *userTool3) string {
	t, services, desk := sam.t, sam.services, sam.world.desk
	t.Helper()
	if err := errors.Join(
		services.microsoft.AddUser(&computetest.FakeOauthUserArgs{Name: userAttach12ClubAccount}),
		services.calendar.AddAccount(&computetest.FakeCalendarAccountArgs{Protocol: computetest.FakeCalendarMicrosoft, Name: userAttach12ClubAccount}),
	); err != nil {
		t.Fatal(err)
	}
	calendarId, err := services.calendar.AddCalendar(userAttach12ClubAccount, &computetest.FakeCalendarArgs{Name: "Club", TimeZone: userCalendarZone, Default: true})
	if err != nil {
		t.Fatal(err)
	}
	browser := services.browser(&computetest.FakeOauthConsent{User: userAttach12ClubAccount})
	if screen, err := services.signInAtDesk(ctx, desk, browser, "connect", "microsoft", "--feature=calendar", "--label="+userAttach12Club); err != nil ||
		!strings.Contains(screen, "connected   "+userAttach12Club+": ") {
		t.Fatalf("connect Microsoft at the desk: %v\n%s", err, screen)
	}
	terminal := startUserToolTerminal(t, desk.cli.command(ctx, desk.cli.executable, "calendar", "link", "set", userAttach12Club, "--microsoft", "--connection="+userAttach12Club))
	terminal.expect("Save this link? [y/N] ")
	terminal.answer("y")
	screen, err := terminal.wait()
	services.show(screen)
	if err != nil || !strings.Contains(screen, "saved       "+userAttach12Club+": Club") {
		t.Fatalf("ur calendar link set: %v\n%s", err, screen)
	}
	return calendarId
}

// One provider's calendar and the four dates the agent offers for it, a day
// apart. Sam keeps the second and the fourth.
type userAttach12Dates struct {
	sam      *userTool3
	agent    sidecar.HarnessAgent
	name     string
	label    string
	protocol computetest.FakeCalendarProtocol
	method   string
	day      int
	titles   []string
	// Whether the provider keeps an event of this title under these digits.
	held func(title string, digits string) bool
}

// The digits of the id an addition takes, from the call's action id and the
// event's place in the call as made (DESIGN-COMPUTE §23.8, QD-1500), worked out
// here from the format alone.
func (self *userAttach12Dates) digits(callId string, index int) string {
	self.sam.t.Helper()
	actionId, err := sidecar.RecordToolActionId(self.agent.Run().Id(), callId)
	if err != nil {
		self.sam.t.Fatal(err)
	}
	fields := []byte("urnetwork-compute-v1/calendar-uid")
	fields = append(binary.BigEndian.AppendUint16(fields, uint16(len(actionId))), actionId[:]...)
	fields = binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(fields, 2), uint16(index))
	sum := sha256.Sum256(fields)
	return hex.EncodeToString(sum[:16])
}

// The writes this provider took from sidecar.
func (self *userAttach12Dates) writes() []*computetest.FakeCalendarWrite {
	return slices.DeleteFunc(self.sam.services.calendar.Writes(), func(write *computetest.FakeCalendarWrite) bool {
		return write.Protocol != self.protocol
	})
}

// Sam leaves the first and the third date off. The provider applies the first
// kept one and its answer is lost, and so is the read that would settle it. A
// later pass of the same use, as a restarted desk makes, settles that one from
// the id on the stored action and sends the other.
func (self *userAttach12Dates) keepTwo(ctx context.Context) {
	sam, world, desk, callId := self.sam, self.sam.world, self.sam.world.desk, self.name+"-dates"
	t := sam.t
	t.Helper()
	ask := "Offer me the four " + self.name + " dates."
	desk.script(userToolPlanned(t,
		// others write to a calendar too, so once it has read one its additions wait for Sam
		userTool3Turn(&computetest.ScriptedMatch{UserText: ask}, sam.list(callId+"-list", self.label)),
		userTool3Turn(&computetest.ScriptedMatch{ToolCallId: callId + "-list", ToolResultText: `"kind":"calendar_list"`}, sam.add(callId, self.label, self.day, self.titles...)),
		userTool4Answered(callId, "This hasn't happened yet", "I asked about the "+self.name+" dates."),
		userTool3Told(callId, "I don't know yet whether they were added."),
	)...)
	parked := sam.parked(desk.prompt(ctx, self.agent, ask), callId)
	calendar := sam.services.calendar
	lost := sam.loseAnswer(ctx, &computetest.FakeCalendarStopMatch{Protocol: self.protocol, Method: self.method}, func() error {
		calendar.FailNext(&computetest.FakeCalendarFailure{Protocol: self.protocol, Status: http.StatusServiceUnavailable})
		return nil
	})
	world.decideEvents(ctx, self.agent, parked, []int64{1, 3}, func(item *sdk.SidecarApprovalItem, asked *userToolAsked) {
		cards, _ := sam.card(item, asked)
		if len(cards) != len(self.titles) {
			t.Fatalf("the phone showed %d dates of %d", len(cards), len(self.titles))
		}
		// a session's first change to a Google calendar asks for the session too, on the one card, and no other provider's does
		if userTool3AsksForSession(item) != (self.protocol == computetest.FakeCalendarGoogle) {
			t.Fatalf("the phone's card of the %s dates says of the session: %s", self.name, item.Text)
		}
		for index, card := range cards {
			if card.Title != self.titles[index] || card.Uid != self.digits(callId, index)+"@ur.io" {
				t.Fatalf("the phone's date %d reads %+v", index, card)
			}
		}
	})
	lost()
	sam.requireStates(sam.told(), "declined:declined", "uncertain", "declined:declined", "pending")
	if writes := self.writes(); len(writes) != 1 || !writes[0].Applied || writes[0].Status != 0 {
		t.Fatalf("%s took %s before the retry, want the one whose answer was lost", self.protocol, userTool3WritesNamed(writes))
	}

	if settled, err := desk.gate.Reconcile(ctx); err != nil || settled != 1 {
		t.Fatalf("the desk's later pass settled %d uses: %v", settled, err)
	}
	ledger, err := desk.core.ApprovalLedger()
	if err != nil {
		t.Fatal(err)
	}
	state, err := ledger.State(parked.ApprovalId)
	if err != nil || len(state.Reserves) != 1 || len(state.Outcomes) == 0 {
		t.Fatalf("the desk's ledger holds %+v for one approval: %v", state, err)
	}
	outcome, answers := state.Outcomes[len(state.Outcomes)-1], &sidecar.CalendarWriteAnswers{}
	if err := json.Unmarshal(outcome.EffectRef, answers); err != nil || outcome.State != sidecar.ApprovalOutcomeDone || len(answers.Events) != len(self.titles) {
		t.Fatalf("the use ended %s with %s: %v", outcome.State, outcome.EffectRef, err)
	}
	writes := self.writes()
	if len(writes) != 2 {
		t.Fatalf("%s took %s, want one write for each date Sam kept", self.protocol, userTool3WritesNamed(writes))
	}
	for index, title := range self.titles {
		digits, kept := self.digits(callId, index), index%2 == 1
		answer, state := answers.Events[index], "declined"
		if kept {
			state = string(sidecar.CalendarReceiptDone)
			write := writes[index/2]
			switch self.protocol {
			case computetest.FakeCalendarGoogle:
				if !write.Applied || write.Resource != digits {
					t.Errorf("Google took %s for %q, want the id %s", write.Resource, title, digits)
				}
			case computetest.FakeCalendarMicrosoft:
				// Graph names the event itself, and guards a create sent again by this
				if !write.Applied || write.TransactionId != digits {
					t.Errorf("Microsoft took %s for %q, want the id %s", write.TransactionId, title, digits)
				}
			default:
				if !write.Applied || write.Uid != digits+"@ur.io" || write.IfNoneMatch != "*" {
					t.Errorf("the calendar took %s for %q, want the id %s where it stands nowhere", userTool3WritesNamed(writes[index/2:index/2+1]), title, digits)
				}
			}
		}
		if answer.Uid != digits+"@ur.io" || answer.State != state {
			t.Errorf("the settled use says %s of %s, want %q %s", answer.State, answer.Uid, title, state)
		}
		if self.held(title, digits) != kept {
			t.Errorf("the calendar holds %q under its own id: %t, want %t", title, !kept, kept)
		}
	}
	// Sam reads each kept date once in the terminal
	printed, agenda := desk.mustRun(ctx, "calendar", "--from="+sam.days.first.Format(time.DateOnly),
		"--to="+sam.days.at(21, 0, 0).Format(time.DateOnly), "--json"), &sidecar.CalendarListResult{}
	if err := json.Unmarshal([]byte(printed), agenda); err != nil {
		t.Fatalf("ur calendar printed %s: %v", printed, err)
	}
	sam.services.show(printed)
	for index, title := range self.titles {
		count := 0
		for _, event := range agenda.Events {
			if event.Title == title {
				count += 1
			}
		}
		if count != index%2 {
			t.Errorf("ur calendar shows %q %d times, want %d", title, count, index%2)
		}
	}
}

// The agent adds the two kept dates once more. It is a new call with ids of its
// own, which finds both standing and writes nothing.
func (self *userAttach12Dates) offerAgain(ctx context.Context) {
	sam, desk, callId := self.sam, self.sam.world.desk, self.name+"-again"
	t := sam.t
	t.Helper()
	ask := "Add the two " + self.name + " dates I kept."
	events := []any{}
	for _, index := range []int{1, 3} {
		events = append(events, map[string]any{"title": self.titles[index], "start": sam.days.text(self.day+index, 10, 0)})
	}
	desk.script(userToolPlanned(t,
		userTool3Turn(&computetest.ScriptedMatch{UserText: ask},
			userToolScriptedCall(t, callId, sidecar.CalendarToolAdd, map[string]any{"calendar": self.label, "events": events})),
		userTool4Answered(callId, sidecar.CalendarStateExists, "Both "+self.name+" dates are there already."),
	)...)
	before := len(self.writes())
	turn := desk.prompt(ctx, self.agent, ask)
	result := sam.written(turn.call(t, callId).text)
	sam.requireStates(result, sidecar.CalendarStateExists, sidecar.CalendarStateExists)
	if len(turn.parked) != 0 || result.ApprovalId != "" || len(self.writes()) != before {
		t.Errorf("the repeated dates asked Sam %d times and sent %d writes", len(turn.parked), len(self.writes())-before)
	}
	for index, event := range result.Events {
		digits := self.digits(callId, index)
		if event.Uid != digits+"@ur.io" || self.held(self.titles[2*index+1], digits) {
			t.Errorf("the new call names %s, want the id %s, which the calendar keeps nowhere", event.Uid, digits)
		}
	}
}

// The spellings of the sign-in code no search may show or match.
func userAttach12Spelled() []string {
	return []string{userAttach12Code, "771 904", "771-904"}
}

// A shop's sign-in letter comes, whose code stands in every field a search
// shows, and the desk's own index has it.
func deliverUserAttach12(ctx context.Context, t testing.TB, world *userToolWorld) {
	t.Helper()
	world.mail.deliver(ctx, t, &userToolLetter{
		From: "accounts@" + userAttach12Domain, FromName: "Tarragon Seeds " + userAttach12Code, ToName: "Sam " + userAttach12Code,
		Subject: "Tarragon Seeds code " + userAttach12Code,
		Body:    "Your Tarragon Seeds verification code is " + userAttach12Code + ". Use 771 904 or 771-904 within ten minutes.",
	})
	desk := world.desk
	desk.core.BindMemberSearch(ctx, desk.device.EvsClient)
	desk.core.SetSearchConditions(true, true, false)
	desk.core.SetSearchForeground(true)
	awaitUserAttach12Index(ctx, t, world, "desk", desk.core)
}

// Waits until a computer's own index holds the letter and all of its mailbox.
func awaitUserAttach12Index(ctx context.Context, t testing.TB, world *userToolWorld, name string, core *sidecar.Sidecar) {
	t.Helper()
	client, err := core.Mail()
	if err != nil {
		t.Fatal(err)
	}
	found := ""
	defer func() { t.Logf("the %s's index last found %s", name, found) }()
	awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, "the letter in the "+name+"'s index", func(step context.Context) (bool, error) {
		window, cancel := context.WithTimeout(step, 20*time.Second)
		defer cancel()
		synced := core.RunSearchBackgroundSync(window)
		hits, err := searchUserAttach12(window, client)
		status, statusErr := core.GetSearchStatus(&world.mail.mailbox.MailboxId)
		found = fmt.Sprintf("%+v, %v, synced %v, status %+v, %v", hits, err, synced, status, statusErr)
		return len(hits) != 0 && status != nil && status.IndexOn && status.AllMissingByteCount == 0, nil
	})
}

// The local search. Sam looks for the letter's word at the desk's terminal, in
// text and in JSON, and then for its code, which finds nothing.
func searchUserAttach12Desk(ctx context.Context, t testing.TB, world *userToolWorld) {
	t.Helper()
	search := func(query string, format string) (string, string, error) {
		return world.desk.run(ctx, "search", query, "--repo="+world.mail.mailbox.MailboxId.String(), "--latest", "--untrusted=include", "--wait=10s", "--format="+format)
	}
	printed, complaint, err := search(userAttach12Word, "json")
	result := &sidecar.SearchToolResult{}
	if decodeErr := json.Unmarshal([]byte(printed), result); err != nil || decodeErr != nil {
		t.Fatalf("ur search ended %v and printed %s%s", err, printed, complaint)
	}
	requireUserAttach12Hit(t, "ur search --format=json", result, printed)
	text, complaint, err := search(userAttach12Word, "text")
	if err != nil || !strings.Contains(text, "a sign-in code from "+userAttach12Domain+" (withheld)") {
		t.Errorf("ur search ended %v and printed %s%s, want the letter withheld", err, text, complaint)
	}
	for _, spelled := range userAttach12Spelled() {
		if strings.Contains(text, spelled) {
			t.Errorf("ur search shows the code as %q", spelled)
		}
		printed, complaint, err := search(spelled, "json")
		result := &sidecar.SearchToolResult{}
		var ended *exec.ExitError
		if decodeErr := json.Unmarshal([]byte(printed), result); decodeErr != nil || !errors.As(err, &ended) || ended.ExitCode() != 1 || len(result.Hits) != 0 {
			t.Errorf("ur search for the code %q ended %v and printed %s%s, want no match", spelled, err, printed, complaint)
		}
	}
}

// The served search. Sam's other computer answers his phone's, by the letter's
// word and never by its code, which stands in nothing it sends.
func searchUserAttach12Phone(ctx context.Context, t testing.TB, world *userToolWorld) {
	t.Helper()
	indexer := world.network.Clients[len(world.network.Clients)-1]
	defer hostTierIndexer(ctx, t, world.network, indexer)()
	// a computer asked for a mailbox it doesn't hold yet refuses it, and the phone asks it for that one no more for ten
	// minutes (RemoteRefusedTimeout)
	awaitUserAttach12Index(ctx, t, world, "indexer", indexer.Sidecar())
	search := world.phone.app.GetSearch()
	if search == nil {
		t.Fatal("Sam's phone has no search")
	}
	search.SetForeground(true)
	search.SetConditions(true, true, false)
	s12SdkResult(ctx, t, "have Sam's own computers answer his phone's searches", func(callback sdk.SidecarResultCallback) {
		search.SetRemote(sdk.SidecarSearchRemoteOwn, callback)
	})
	by := ""
	awaitPassiveVaultT3(t, ctx, "the computer that answers Sam's phone", func(context.Context) (bool, error) {
		indexers := search.GetIndexers()
		if indexers == nil || indexers.Len() != 1 {
			return false, nil
		}
		by = indexers.Get(0).Name
		return by != "" && indexers.Get(0).Own && indexers.Get(0).SidecarId.String() == indexer.Sidecar().Identity().SidecarId.String(), nil
	})
	mailboxId, err := sdk.IdFromBytes(world.mail.mailbox.MailboxId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	repos := sdk.NewIdList()
	repos.Add(mailboxId)
	// what the phone shows once the indexer has answered it, and all it says of a hit
	find := func(text string) (hits []string, served bool, progress string) {
		t.Helper()
		pages, handle := startUserFindSearch(ctx, search, &sdk.SidecarSearchQuery{Text: text, RepoIds: repos, Scope: sdk.SidecarSearchScopeAll})
		defer handle.Cancel()
		page := awaitUserFindPage(ctx, t, pages, 50)
		served = page.done && page.progress.Remote == sdk.SidecarSearchRemoteStateAnswered
		for index := range page.hits.Len() {
			hit := page.hits.Get(index)
			served = served && hit.By == by
			raw, err := json.Marshal(hit)
			if err != nil {
				t.Fatal(err)
			}
			hits = append(hits, string(raw))
		}
		return hits, served, fmt.Sprintf("%+v", page.progress)
	}
	first, last := "", ""
	defer func() { t.Logf("the phone first found %s, and last %s", first, last) }()
	var hits []string
	awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, "the letter in the phone's served search", func(step context.Context) (bool, error) {
		window, cancel := context.WithTimeout(step, 20*time.Second)
		defer cancel()
		synced := indexer.Sidecar().RunSearchBackgroundSync(window)
		var served bool
		var progress string
		hits, served, progress = find(userAttach12Word)
		last = fmt.Sprintf("%q, %s, synced %v", hits, progress, synced)
		first = cmp.Or(first, last)
		return served && len(hits) != 0, nil
	})
	if len(hits) != 1 || !strings.Contains(hits[0], "Tarragon Seeds code") {
		t.Errorf("the served search shows %q, want the shop's letter", hits)
	}
	for _, spelled := range userAttach12Spelled() {
		if strings.Contains(strings.Join(hits, ""), spelled) {
			t.Errorf("the served search shows the code as %q", spelled)
		}
		if found, served, progress := find(spelled); len(found) != 0 || !served {
			t.Errorf("the code %q finds %d letters from the indexer: %s", spelled, len(found), progress)
		}
	}
}

// One search of the desk's mail for the letter's word, on the desk alone.
func searchUserAttach12(ctx context.Context, client *sidecar.MailClient) ([]sidecar.SearchHit, error) {
	stream, err := client.Search(ctx, &sidecar.MailSearchArgs{Text: userAttach12Word})
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	hits := []sidecar.SearchHit{}
	for {
		page, _, done, err := stream.Next()
		hits = append(hits, page...)
		if done || err != nil {
			return hits, err
		}
	}
}

// Fails unless result shows the letter once, its snippet withheld and the code
// in no field that repeats it.
func requireUserAttach12Hit(t testing.TB, what string, result *sidecar.SearchToolResult, shown string) {
	t.Helper()
	for _, spelled := range userAttach12Spelled() {
		if strings.Contains(shown, spelled) {
			t.Errorf("%s shows the code as %q", what, spelled)
		}
	}
	if len(result.Hits) != 1 {
		t.Fatalf("%s found %d letters, want the shop's: %s", what, len(result.Hits), shown)
	}
	hit := result.Hits[0]
	if hit.Stub || hit.Indexer != "" || !strings.Contains(hit.Snippet, "a sign-in code from "+userAttach12Domain+" (withheld)") {
		t.Errorf("%s shows the letter as %+v, want it from the desk and withheld", what, hit)
	}
	if !strings.Contains(hit.Fields["subject"], "Tarragon Seeds code") || hit.Fields["from"] == "" {
		t.Errorf("%s shows the subject and the sender as %q, want both but for the code", what, hit.Fields)
	}
}
