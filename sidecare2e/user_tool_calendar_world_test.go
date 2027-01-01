//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the TOOL-3 cases stand on: Sam's CalDAV and Google calendars beyond the
// exits, the mail senders outside deliver to Sam's network, the phone that
// saves the calendar's link and decides what an agent may write, and the
// calendar app Sam edits in, which reaches the provider and never sidecar.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTool3Account = "sam"
	userTool3Label   = "personal"
	userTool3Crew    = "crew"
	// where the provider keeps Sam's calendars, which no agent is told
	userTool3Path = "/dav/" + userTool3Account + "/"
	userTool3Rule = "FREQ=WEEKLY;COUNT=3"
)

// TOOL-3's world, whose computer reads a write back once its answer was lost.
func userTool3Settings(name string) *userToolWorldSettings {
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Timeout = name, 12*time.Minute
	settings.ConfigureComputer = func(_ string, device *sidecar.SidecarSettings) {
		// a write whose answer was lost is read back this soon
		device.Calendar.SendingReceiptReadAfter = time.Second
	}
	settings.DeskMethods = func(*sidecart3.T3Device) []*sidecar.DaemonMethod {
		return slices.Concat(sidecar.DaemonConnectionMethods(), sidecar.DaemonCalendarMethods(), sidecar.DaemonCalendarListMethods(nil),
			sidecar.DaemonCalendarReconcileMethods(), sidecar.DaemonInferMethods(nil))
	}
	return settings
}

// The days the mail and the calendars speak of, a week on, in Sam's zone.
type userTool3Days struct {
	first time.Time
}

// Days that begin a week from today, in Sam's own zone.
func newUserTool3Days(t testing.TB) *userTool3Days {
	t.Helper()
	zone, err := time.LoadLocation(userCalendarZone)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(zone)
	return &userTool3Days{first: time.Date(now.Year(), now.Month(), now.Day()+7, 0, 0, 0, 0, zone)}
}

// A time on one of the days.
func (self *userTool3Days) at(day int, hour int, minute int) time.Time {
	return time.Date(self.first.Year(), self.first.Month(), self.first.Day()+day, hour, minute, 0, 0, self.first.Location())
}

// As a tool takes a time and a card shows it.
func (self *userTool3Days) text(day int, hour int, minute int) string {
	return self.at(day, hour, minute).Format(time.RFC3339)
}

// One event as a sender's invitation or Sam's calendar app writes it.
type userTool3Event struct {
	Uid        string
	Title      string
	Start      time.Time
	End        time.Time
	Recurrence string
}

// The events as an iCalendar text.
func userTool3Ics(method string, events ...*userTool3Event) string {
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Studio Example//Booking//EN"}
	if method != "" {
		lines = append(lines, "METHOD:"+method)
	}
	for _, event := range events {
		const local = "20060102T150405"
		lines = append(lines, "BEGIN:VEVENT", "UID:"+event.Uid, "DTSTAMP:"+time.Now().UTC().Format(local)+"Z",
			"DTSTART;TZID="+userCalendarZone+":"+event.Start.Format(local), "DTEND;TZID="+userCalendarZone+":"+event.End.Format(local),
			"SUMMARY:"+event.Title)
		if event.Recurrence != "" {
			lines = append(lines, "RRULE:"+event.Recurrence)
		}
		lines = append(lines, "END:VEVENT")
	}
	return strings.Join(append(lines, "END:VCALENDAR", ""), "\r\n")
}

// TOOL-3 with its calendars, and all that must stay out of an agent's sight.
type userTool3 struct {
	t        testing.TB
	world    *userToolWorld
	services *userToolServices
	days     *userTool3Days
	// what no agent, approval or log may show, by what it is
	kept map[string]string
}

// Opens the providers to a world. Sam keeps a CalDAV calendar there, and reads
// the crew's, which only the studio writes.
func openUserTool3(ctx context.Context, t testing.TB, world *userToolWorld) *userTool3 {
	t.Helper()
	services := startUserToolServices(t, world.public)
	for _, core := range []*sidecar.Sidecar{world.desk.core, world.phone.app.Core()} {
		services.install(ctx, core)
	}
	return keepUserTool3(ctx, t, world, services)
}

// As openUserTool3 over services that stand, leaving each device the policy it has.
func keepUserTool3(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices) *userTool3 {
	t.Helper()
	self := &userTool3{
		t: t, world: world, services: services, days: newUserTool3Days(t),
		kept: map[string]string{"the app password": userCalendarPassword, "the calendar's address": userTool3Path},
	}
	calendar := self.services.calendar
	if err := calendar.AddAccount(&computetest.FakeCalendarAccountArgs{
		Protocol: computetest.FakeCalendarCaldav, Name: userTool3Account, Password: userCalendarPassword,
	}); err != nil {
		t.Fatal(err)
	}
	for _, kept := range []*computetest.FakeCalendarArgs{
		{Id: userTool3Label, Name: "Personal", TimeZone: userCalendarZone},
		{Id: userTool3Crew, Name: "Crew rota", TimeZone: userCalendarZone, ReadOnly: true},
	} {
		if _, err := calendar.AddCalendar(userTool3Account, kept); err != nil {
			t.Fatal(err)
		}
	}
	return self
}

// Fills the app's calendar settings on Sam's phone: the password is checked,
// the calendar named name is picked from those it opens, and the link is saved
// as label.
func (self *userTool3) saveOnPhone(label string, password string, name string) {
	self.t.Helper()
	if desk := self.world.desk; desk != nil {
		// the password is sealed to each device whose own key gkm holds, and gkm takes the desk's some two seconds after it
		// enrolled: a desk with none yet lists the link, opens it only once it asked and the phone answered, minutes later
		awaitPassiveVaultT3(self.t, self.t.Context(), "gkm to take the desk's ReaderKey", func(context.Context) (bool, error) { return desk.device.HoldsReaderKey(), nil })
	}
	calendars := self.world.phone.app.Calendar()
	request := map[string]any{
		"label": label, "form": sidecar.CalendarLinkFormCaldav, "address": computetest.FakeCalendarCaldavHost,
		"username": userTool3Account, "secret": password, "egress": sidecar.AclComputeEgressAuto, "default": true,
	}
	encode := func() string {
		encoded, err := json.Marshal(request)
		if err != nil {
			self.t.Fatal(err)
		}
		return string(encoded)
	}
	shown, err := calendars.CheckLink(encode())
	check := &sidecar.CalendarLinkCheck{}
	if err != nil || json.Unmarshal([]byte(shown), check) != nil || check.Chosen != nil || check.Ready || len(check.Calendars) != 2 {
		self.t.Fatalf("the phone's calendar settings showed %s: %v", shown, err)
	}
	if strings.Contains(shown, password) {
		self.t.Fatal("the phone's calendar settings showed the app password")
	}
	index := slices.IndexFunc(check.Calendars, func(calendar *sidecar.CalendarLinkCheckCalendar) bool { return calendar.Name == name })
	if index < 0 {
		self.t.Fatalf("the phone offered no calendar %q: %s", name, shown)
	}
	request["calendar"] = check.Calendars[index].Url
	if err := calendars.SetLink(encode()); err != nil {
		self.t.Fatalf("save the calendar's link on the phone: %v", err)
	}
}

// Opens Sam's work calendar, which Google keeps, and answers its id there.
func (self *userTool3) openWork() string {
	self.t.Helper()
	services := self.services
	if err := services.google.AddUser(&computetest.FakeOauthUserArgs{Name: userTool3WorkAccount}); err != nil {
		self.t.Fatal(err)
	}
	if err := services.calendar.AddAccount(&computetest.FakeCalendarAccountArgs{Protocol: computetest.FakeCalendarGoogle, Name: userTool3WorkAccount}); err != nil {
		self.t.Fatal(err)
	}
	calendarId, err := services.calendar.AddCalendar(userTool3WorkAccount, &computetest.FakeCalendarArgs{Name: "Work", TimeZone: userCalendarZone, Default: true})
	if err != nil {
		self.t.Fatal(err)
	}
	return calendarId
}

// Signs in to Google at the desk and links the work calendar there, which the
// phone follows.
func (self *userTool3) connectWork(ctx context.Context) {
	self.t.Helper()
	services, desk, phone := self.services, self.world.desk, self.world.phone.app.Core()
	browser := services.browser(&computetest.FakeOauthConsent{User: userTool3WorkAccount})
	if screen, err := services.signInAtDesk(ctx, desk, browser, "connect", "google", "--feature=calendar", "--label="+userTool3Work); err != nil ||
		!strings.Contains(screen, "connected   "+userTool3Work+": ") {
		self.t.Fatalf("connect Google at the desk: %v\n%s", err, screen)
	}
	terminal := startUserToolTerminal(self.t, desk.cli.command(ctx, desk.cli.executable, "calendar", "link", "set", userTool3Work, "--google", "--connection="+userTool3Work))
	terminal.expect("Save this link? [y/N] ")
	terminal.answer("y")
	screen, err := terminal.wait()
	services.show(screen)
	if err != nil || !strings.Contains(screen, "saved       "+userTool3Work+": Work") {
		self.t.Fatalf("ur calendar link set: %v\n%s", err, screen)
	}
	services.awaitConnection(ctx, phone, userTool3Work, nil)
	if link := self.awaitLink(ctx, phone, userTool3Work); link.Form != sidecar.CalendarLinkFormGoogle || !link.Writable || link.Default {
		self.t.Fatalf("the phone reads the work calendar as %+v", link)
	}
}

// Waits until a device's own copy of Sam's links names label.
func (self *userTool3) awaitLink(ctx context.Context, core *sidecar.Sidecar, label string) *sidecar.CalendarLinkView {
	self.t.Helper()
	var view *sidecar.CalendarLinkView
	awaitPassiveVaultT3(self.t, ctx, "the calendar "+label+" on another device", func(step context.Context) (bool, error) {
		views, err := core.CalendarLinks(step)
		if err != nil {
			if errors.Is(err, sidecar.ErrGkmKeyMissing) || errors.Is(err, sidecar.ErrEvsKeyMissing) || churnLoadTransient(err) != "" {
				return false, nil
			}
			return false, err
		}
		index := slices.IndexFunc(views, func(view *sidecar.CalendarLinkView) bool { return view.Label == label })
		if index < 0 {
			return false, nil
		}
		view = views[index]
		return true, nil
	})
	return view
}

// Loses the answer of the first write that matches, once the provider applied
// it. meanwhile runs before the connection drops. The answer waits for that.
func (self *userTool3) loseAnswer(ctx context.Context, match *computetest.FakeCalendarStopMatch, meanwhile func() error) func() {
	stop := self.services.calendar.StopAfterApplying(match)
	lost := make(chan error, 1)
	go func() {
		select {
		case <-stop.Reached():
		case <-ctx.Done():
			lost <- fmt.Errorf("no write came: %w", ctx.Err())
			return
		}
		var err error
		if meanwhile != nil {
			err = meanwhile()
		}
		stop.Drop()
		lost <- err
	}()
	return func() {
		self.t.Helper()
		if err := <-lost; err != nil {
			self.t.Fatalf("lose a write's answer: %v", err)
		}
	}
}

// Sam's CalDAV calendar as its provider holds it, by title.
func (self *userTool3) events() map[string]*sidecar.CalendarEvent {
	self.t.Helper()
	objects, err := self.services.calendar.CaldavObjects(userTool3Account, userTool3Label)
	if err != nil {
		self.t.Fatal(err)
	}
	events := map[string]*sidecar.CalendarEvent{}
	for _, object := range objects {
		read, err := sidecar.CalendarParseIcs([]byte(object.Ics), &sidecar.CalendarParseArgs{Caps: self.caps(), Zone: self.days.first.Location()})
		if err != nil || len(read.Events) != 1 {
			self.t.Fatalf("the provider holds %d events in %s: %v", len(read.Events), object.Name, err)
		}
		event := read.Events[0]
		if events[event.Title] != nil {
			self.t.Fatalf("the provider holds %q twice", event.Title)
		}
		event.Ref, event.Revision = object.Name, object.Etag
		events[event.Title] = event
	}
	return events
}

// The titles of every event Sam's CalDAV calendar holds, for the shared close.
func (self *userTool3) titles() []string {
	titles := []string{}
	objects, err := self.services.calendar.CaldavObjects(userTool3Account, userTool3Label)
	if err != nil {
		return []string{"the provider answered " + err.Error()}
	}
	for _, object := range objects {
		read, err := sidecar.CalendarParseIcs([]byte(object.Ics), &sidecar.CalendarParseArgs{Caps: self.caps(), Zone: self.days.first.Location()})
		if err != nil {
			return []string{"an object read " + err.Error()}
		}
		for _, event := range read.Events {
			titles = append(titles, event.Title)
		}
	}
	return titles
}

// The product's own limits for an invitation.
func (self *userTool3) caps() *sidecar.CalendarIcsCaps {
	settings := sidecar.DefaultCalendarSettings()
	return sidecar.NewCalendarIcsCaps(settings, settings.InvitationMaxByteCount, settings.InvitationEventMaxCount)
}

// Sam writes one event of the calendar id in the calendar app: the object named
// name, or a new one.
func (self *userTool3) writeInApp(id string, name string, event *userTool3Event) error {
	if name == "" {
		name = event.Uid + ".ics"
	}
	_, err := self.services.calendar.PutCaldavObject(userTool3Account, id, name, userTool3Ics("", event))
	return err
}

// One turn of the model that makes calls.
func userTool3Turn(match *computetest.ScriptedMatch, calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: match, ToolCalls: calls}
}

// What the desk's agent was last told its decided write came to.
func (self *userTool3) told() *sidecar.CalendarWriteResult {
	self.t.Helper()
	return self.written(self.world.desk.lastRead())
}

// The write result in text.
func (self *userTool3) written(text string) *sidecar.CalendarWriteResult {
	self.t.Helper()
	result := &sidecar.CalendarWriteResult{}
	at := strings.Index(text, `{"kind":"calendar_write"`)
	if at < 0 {
		self.t.Fatalf("no calendar write's result in %q", text)
	}
	if err := json.NewDecoder(strings.NewReader(text[at:])).Decode(result); err != nil {
		self.t.Fatalf("read a calendar write's result: %v", err)
	}
	return result
}

// Fails unless result answers each event as states says, in order, each with
// its code after a colon where it has one.
func (self *userTool3) requireStates(result *sidecar.CalendarWriteResult, states ...string) {
	self.t.Helper()
	got := []string{}
	for _, event := range result.Events {
		state := event.State
		if event.Code != "" {
			state += ":" + string(event.Code)
		}
		got = append(got, state)
	}
	if !slices.Equal(got, states) {
		self.t.Fatalf("the agent was told %v of its write, want %v", got, states)
	}
}

// The events of an approved write that count as record's device reads them in the vault: what the desk, which asked, filed
// there of its one use of the approval. Each event it wrote is done, and each that the answer it took left out is declined.
func (self *userTool3) counted(ctx context.Context, record *sidecar.SidecarRecord, approvalId sidecar.Id) []uint32 {
	self.t.Helper()
	if err := record.Reader().Sync(ctx, self.world.vaultId); err != nil {
		self.t.Fatalf("read the vault: %v", err)
	}
	entries, _ := record.Reader().EntriesOfKinds(self.world.vaultId, 0, sidecar.RecordKindApprovalUse)
	counted, useCount := []uint32{}, 0
	for _, entry := range entries {
		use := &protocol.ApprovalUseBody{}
		if err := proto.Unmarshal(entry.Body, use); err != nil {
			self.t.Fatalf("read a use of an approval: %v", err)
		}
		if !bytes.Equal(use.GetApprovalId(), approvalId.Bytes()) {
			continue
		}
		useCount++
		answers := &sidecar.CalendarWriteAnswers{}
		if err := json.Unmarshal(use.GetEffectRef(), answers); err != nil {
			self.t.Fatalf("the use in state %d says %q of its events: %v", use.GetState(), use.GetEffectRef(), err)
		}
		for _, event := range answers.Events {
			switch event.State {
			case string(sidecar.CalendarReceiptDone):
				counted = append(counted, event.Index)
			case sidecar.CalendarStateDeclined:
			default:
				self.t.Fatalf("the use says event %d is %s", event.Index, event.State)
			}
		}
	}
	if useCount != 1 {
		self.t.Fatalf("the vault holds %d uses of one approval", useCount)
	}
	return counted
}

// The one call a turn left waiting for Sam: a calendar write's.
func (self *userTool3) parked(turn *userToolTurn, callId string) *sidecar.HarnessParkedCall {
	self.t.Helper()
	if len(turn.parked) != 1 || turn.parked[0].Row != "K-58" || turn.parked[0].CallId != callId {
		self.t.Fatalf("the write %s did not wait for Sam: %+v", callId, turn.parked)
	}
	return turn.parked[0]
}

// Reads a waiting write on the phone, and keeps what it showed for the scan.
func (self *userTool3) card(item *sdk.SidecarApprovalItem, asked *userToolAsked) ([]*sdk.SidecarCalendarApprovalCard, []*protocol.CalendarEventAction) {
	self.t.Helper()
	self.approver(item.Text)
	self.services.show(asked.action.String())
	events := asked.action.GetCalendarEvents()
	if item.Action != "calendar_write" || item.Calendar == nil {
		self.t.Fatalf("the phone showed %s: %s", item.Action, item.Text)
	}
	if item.Calendar.Changed != "" || item.Calendar.Events.Len() != len(events) || !slices.Contains(self.decisions(item), sdk.SidecarDecisionApprove) {
		self.t.Fatalf("the phone may not approve %d of %d events: %q, %v", item.Calendar.Events.Len(), len(events), item.Calendar.Changed, self.decisions(item))
	}
	cards := []*sdk.SidecarCalendarApprovalCard{}
	for index := range item.Calendar.Events.Len() {
		card := item.Calendar.Events.Get(index)
		if card.Index != int64(index) || !card.On || card.Uid != events[index].GetUid() || card.Title != events[index].GetTitle() ||
			card.Source != events[index].GetSource() || card.Occurrence != events[index].GetOccurrence() {
			self.t.Fatalf("the phone's card %d reads %+v, and Sam would sign %+v", index, card, events[index])
		}
		cards = append(cards, card)
	}
	return cards, events
}

// Keeps what an approving device of Sam's showed. It names the link's account
// from its own copy of the link (DESIGN-COMPUTE §23.9), a CalDAV calendar's by
// its address, which nothing else shown may hold.
func (self *userTool3) approver(text string) {
	self.t.Helper()
	if strings.Contains(text, "https://"+computetest.FakeCalendarCaldavHost) {
		account := "calendar.account: https://" + computetest.FakeCalendarCaldavHost + userTool3Path + ", as this device's own copy of the link names it"
		if !strings.Contains(text, account) {
			self.t.Fatalf("the approving device names the calendar's account otherwise:\n%s", text)
		}
		text = strings.Replace(text, account, "", 1)
	}
	self.services.show(text)
}

// What the card offers to decide.
func (self *userTool3) decisions(item *sdk.SidecarApprovalItem) []string {
	decisions := []string{}
	for index := range item.Decisions.Len() {
		decisions = append(decisions, item.Decisions.Get(index))
	}
	return decisions
}

// Fails where a credential or an address of Sam's calendars stands in texts or
// in anything shown to Sam or a model.
func (self *userTool3) requireNoCredential(texts ...string) {
	self.t.Helper()
	services := self.services
	shown := func() []string {
		services.stateLock.Lock()
		defer services.stateLock.Unlock()
		return slices.Concat(services.shown, texts)
	}()
	for name, value := range self.kept {
		for _, text := range shown {
			if at := strings.Index(text, value); 0 <= at {
				self.t.Errorf("%s was shown after %q", name, text[max(0, at-120):at])
			}
		}
	}
}

// What each device of Sam's computers logged.
func (self *userTool3) logged() string {
	lines := []string{}
	for _, device := range self.world.network.Clients {
		lines = append(lines, self.world.SidecarLogLines(device.Name)...)
	}
	return strings.Join(lines, "\n")
}

// Approves on the phone the events a calendar write left on, and returns the
// turn the agent took once told the write ran.
func (self *userToolWorld) decideEvents(ctx context.Context, agent sidecar.HarnessAgent, parked *sidecar.HarnessParkedCall, events []int64,
	check func(*sdk.SidecarApprovalItem, *userToolAsked)) *userToolTurn {
	self.t.Helper()
	return self.decideEventsTo(ctx, agent, parked, events, sidecar.HarnessParkedRan, check)
}

// As decideEvents, for an approval that brings the write to outcome.
func (self *userToolWorld) decideEventsTo(ctx context.Context, agent sidecar.HarnessAgent, parked *sidecar.HarnessParkedCall, events []int64,
	outcome sidecar.HarnessParkedOutcome, check func(*sdk.SidecarApprovalItem, *userToolAsked)) *userToolTurn {
	t, desk := self.t, self.desk
	t.Helper()
	item, request := desk.openOnPhone(ctx, self.phone.app, self.phoneRecord, parked.ApprovalId, parked.RunId)
	check(item, &userToolAsked{request: request.Request, action: request.Action.Action})
	from := desk.events.count()
	self.approveEvents(ctx, item, request, events)
	turn := desk.awaitTurn(ctx, agent, from)
	if len(turn.ended) != 1 || turn.ended[0].Id != parked.Id || turn.ended[0].Outcome != outcome {
		ended := []string{}
		for _, call := range turn.ended {
			ended = append(ended, call.CallId+" "+string(call.Outcome))
		}
		t.Fatalf("the approved write %s ended as %q, want it once and %s; the agent read %q", parked.CallId, ended, outcome, desk.lastRead())
	}
	return turn
}

// Signs on the phone the events of a calendar write that stay on, and brings
// the decision to the desk.
func (self *userToolWorld) approveEvents(ctx context.Context, item *sdk.SidecarApprovalItem, request *sidecar.StoredApprovalRequest, events []int64) {
	t, app := self.t, self.phone.app
	t.Helper()
	selected := sdk.NewInt64List()
	for _, index := range events {
		selected.Add(index)
	}
	s12SdkResult(ctx, t, "approve the events left on", func(callback sdk.SidecarResultCallback) {
		app.GetApprovals().DecideRequest(item.ApprovalId, item.RequestSha256, sdk.SidecarDecisionApprove, selected, callback)
	})
	if err := flushCaseRecord(ctx, self.phoneRecord); err != nil {
		t.Fatal(err)
	}
	var decision *sidecar.StoredApprovalDecision
	awaitPassiveVaultT3(t, ctx, "the phone's decision at the desk", func(step context.Context) (bool, error) {
		var err error
		if decision, err = self.desk.record.Approvals().Decision(step, request.ApprovalId()); errors.Is(err, sidecar.ErrRecordApprovalPending) {
			return false, nil
		}
		return err == nil, err
	})
	signed := []int64{}
	for _, index := range decision.Decision.GetSelected() {
		signed = append(signed, int64(index))
	}
	if !decision.Binds(request) || !bytes.Equal(decision.Signed.GetSignerId(), app.Core().Identity().SidecarId.Bytes()) ||
		protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE || !slices.Equal(signed, events) {
		t.Fatalf("the phone signed events %v, want %v", signed, events)
	}
	if self.desk.decided != nil {
		self.desk.decided(request.ApprovalId())
	}
	if err := self.desk.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// A network's mail: the address senders outside write to, what they read of it
// in DNS, and the mailbox the desk reads.
type userToolMail struct {
	world    *World
	mailbox  *worldSmokeMailbox
	route    *WorldMailDns
	settings *WorldMailSettings
	phone    *sdk.Sidecar
}

// Turns on the mail of a network whose last computer receives it. The first
// message stands in the mailbox already. The network's policy is mail's and grants.
func openUserToolMail(ctx context.Context, t testing.TB, world *computeLedgerWorld, network *WorldNetwork, grants ...string) *userToolMail {
	t.Helper()
	smoke := defaultWorldSmokeSettings()
	smoke.Mail.Alias = "inbox"
	if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), worldAclPolicy(slices.Concat(smoke.Mail.AclGrants, grants)...)); err != nil {
		t.Fatal(err)
	}
	world.awaitApiProjection(ctx, network.Owner())
	self := &userToolMail{world: world.World, mailbox: worldSmokeMailInbound(t, world.World, smoke, network), settings: smoke.Mail.Mail}
	_, domain, _ := strings.Cut(self.mailbox.Address, "@")
	spki, err := worldTlsKeySpkiSha256(network.Clients[len(network.Clients)-1])
	if err != nil {
		t.Fatal(err)
	}
	if self.route, err = world.AwaitMailDns(ctx, domain, [][]byte{spki}, nil); err != nil {
		t.Fatal(err)
	}
	return self
}

// One message from outside, with an invitation's calendar where it has one.
type userToolLetter struct {
	From       string
	Subject    string
	Body       string
	Invitation string
	// The names beside the two addresses; none where empty.
	FromName string
	ToName   string
}

// The letter as its sender puts it on the wire.
func (self *userToolLetter) message(to string, id string) []byte {
	named := func(name string, address string) string {
		if name == "" {
			return address
		}
		return fmt.Sprintf("%q <%s>", name, address)
	}
	lines := []string{
		"From: " + named(self.FromName, self.From), "To: " + named(self.ToName, to), "Subject: " + self.Subject, "Date: " + time.Now().UTC().Format(time.RFC1123Z),
		"Message-ID: <" + id + ">", "MIME-Version: 1.0",
	}
	if self.Invitation == "" {
		lines = append(lines, "Content-Type: text/plain; charset=utf-8", "", self.Body, "")
	} else {
		const boundary = "synthetic-letter"
		lines = append(lines, `Content-Type: multipart/mixed; boundary="`+boundary+`"`, "",
			"--"+boundary, "Content-Type: text/plain; charset=utf-8", "", self.Body,
			"--"+boundary, "Content-Type: text/calendar; method=REQUEST; charset=utf-8", `Content-Disposition: attachment; filename="invite.ics"`, "",
			strings.TrimSpace(self.Invitation), "--"+boundary+"--", "")
	}
	return []byte(strings.Join(lines, "\r\n"))
}

// Delivers letter over the network's MX and answers its id, as a mail tool
// names it, once the desk and the phone hold it.
func (self *userToolMail) deliver(ctx context.Context, t testing.TB, letter *userToolLetter) string {
	t.Helper()
	_, senderDomain, _ := strings.Cut(letter.From, "@")
	messageId := strings.ReplaceAll(strings.ToLower(letter.Subject), " ", "-") + "@" + senderDomain
	if err := self.world.AwaitMailDelivery(ctx, &WorldMailDelivery{
		Dns: self.route, From: letter.From, To: []string{self.mailbox.Address}, Message: letter.message(self.mailbox.Address, messageId),
	}, self.settings); err != nil {
		self.world.FailProgress(t, "a letter's delivery", err, nil)
	}
	read, err := self.world.AwaitMailMessage(ctx, self.mailbox.Reader, self.mailbox.Mail, letter.Subject, nil, self.settings)
	if err != nil {
		self.world.FailProgress(t, "a letter in the mailbox", err, nil)
	}
	messageUid, err := sidecar.IdFromBytes(read.Entry.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	id := sidecar.MailYearMonthOf(read.Entry.Entry.GetTime()).String() + "/" + messageUid.String()
	awaitPassiveVaultT3(t, ctx, "the letter on the phone", func(context.Context) (bool, error) {
		return slices.ContainsFunc(self.onPhone(t), func(message *sidecar.MailInboxMessage) bool { return message.Id == id }), nil
	})
	return id
}

// The inbox as the phone's app lists it.
func (self *userToolMail) onPhone(t testing.TB) []*sidecar.MailInboxMessage {
	t.Helper()
	listed, err := self.phone.GetMail().Inbox().List(`{"folder":"all","limit":50}`)
	var page struct {
		Ok bool `json:"ok"`
		sidecar.MailInboxPage
	}
	if err != nil || json.Unmarshal([]byte(listed), &page) != nil {
		t.Fatalf("the phone's inbox answered %s: %v", listed, err)
	}
	return page.Messages
}

// Fails where any of the count messages reads as seen on the desk or the phone.
func (self *userToolMail) requireUnread(ctx context.Context, t testing.TB, count int) {
	t.Helper()
	page, err := self.mailbox.Mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderAll, Limit: 50})
	if err != nil || len(page.Entries) != count {
		t.Fatalf("the desk lists %d messages, want %d: %v", len(page.Entries), count, err)
	}
	for _, entry := range page.Entries {
		if entry.Flags != nil && entry.Flags.Seen {
			t.Fatalf("an agent's read marked %q read", entry.Entry.GetSubject())
		}
	}
	messages := self.onPhone(t)
	if len(messages) != count {
		t.Fatalf("the phone lists %d messages, want %d", len(messages), count)
	}
	for _, message := range messages {
		if message.Seen {
			t.Fatalf("the phone shows %q as read", message.Subject)
		}
	}
}
