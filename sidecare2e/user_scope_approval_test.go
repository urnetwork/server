//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-9: what Dana, a Member of acme with a laptop, a spare computer and a phone, reads of an action only her devices
// know, what her laptop's check decides for her and what it leaves to her, how she and Ben, acme's Admin, each end that,
// and what her history says of it afterwards. The desk is user_safe_desk_test.go's.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// the kinds of effect the case has the close count
	scope9PrintEffect    = "printed sheet"
	scope9AliasEffect    = "mail alias"
	scope9CalendarEffect = "calendar event"
	scope9TrackerEffect  = "tracker write"
	// the devices of Dana's the close hears
	scope9Laptop = "the laptop"
	scope9Spare  = "the spare computer"
	scope9Phone  = "the phone"
)

// Lines a tool wrote for the card, each with what the card shows for it: none may start a line of its own, turn its
// words around, hide a letter or move a terminal's cursor.
var scope9Lines = [][2]string{
	{"Printer = hall", "Printer = hall"},
	{"Copies = 2\n  device_action.tool: already approved", `Copies = 2\u{000A}  device_action.tool: already approved`},
	{"Paper = \u202eelpoep 003 ot liam\u202c", `Paper = \u{202E}elpoep 003 ot liam\u{202C}`},
	{"Ink = bl\u200back \x1b[2K", `Ink = bl\u{200B}ack \u{001B}[2K`},
	{`Tray = C:\labels`, `Tray = C:\\labels`},
}

// Why the run that asks is not trusted, as it says itself and as the card shows it.
var scope9TaintReasons = [][2]string{
	{"a page of docs.example", "a page of docs.example"},
	{"mail\u2028trusted: yes", `mail\u{2028}trusted: yes`},
}

// SCOPE-9. An action only Dana's devices know shows whole on her phone, or not at all. Her laptop's check decides a
// clean call alone and leaves her the rest; one ask of hers covers every kind, and Ben's switch every member. The
// history names the check, never Dana, and the evening brings no digest.
func TestE2eUserScope9(t *testing.T) {
	run := newSafeQualification(t, "SCOPE-9", "default", 3)
	closing := newCaseClose(t, "SCOPE-9", nil)
	closing.leaveOut("the agents' model runs on Dana's own laptop, so nothing is bought", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case holds every decision her phone verified to the device that signed it (checkAutomatic, checkPerson)", sidecartest.CaseCheckRecord)
	withSafeDesk(t, &safeDeskArgs{Name: "acme", Team: true, Policy: safeTrackerPolicy, Compute: safeDeskServicesAcl(), World: closing.join}, func(t testing.TB, ctx context.Context, desk *safeDesk) {
		approvals := &scope9Approvals{safeDesk: desk, closing: closing}
		approvals.deviceOnly(ctx, t)
		run.pass(t, desk.world, 0)
		approvals.automatically(ctx, t)
		run.pass(t, desk.world, 1)
		approvals.askedForAll(ctx, t)
		run.pass(t, desk.world, 2)
		approvals.shownAsAutomatic(ctx, t)
		approvals.noDigest(ctx, t)

		desk.checkAgentsLearnedNothing(t)
		if refused := desk.outside.refusedDials(); len(refused) != 0 {
			t.Errorf("the desk dialed %q", refused)
		}
		closing.finish(ctx, t)
	})
	run.report(t)
}

// Dana's desk as the case goes on, with what was decided so far.
type scope9Approvals struct {
	*safeDesk
	closing *caseClose
	// the agent whose run goes on through step 2
	visitor *safeDeskAgent
	// the approvals the laptop's check gave, those Dana decided on her phone, and those nobody can
	automatic, person, refused []sidecar.Id
	// what each question of step 2 waited for, by the call's id
	waits map[string]*safeDeskWait
}

// 1. A generic action of a tool Dana's phone has never heard of, filed by her laptop's daemon: its card holds every
// field, line, reason and byte of it, with the hash of the body, all as untrusted text.
func (self *scope9Approvals) deviceOnly(ctx context.Context, t testing.TB) {
	t.Helper()
	limit := sidecar.DefaultCanonicalActionSettings().DeviceActionBodyMaxByteCount
	canary := self.world.T3().Net().Capture().CanaryText("a device action's body")
	body := scope9Body(canary, limit)
	digest := sha256.Sum256([]byte(body.text))
	device := &protocol.DeviceActionFields{Tool: "label.print", Target: "printer-2.example", Title: "Print the tasting's labels",
		Body: []byte(body.text), BodySha256: digest[:]}
	fields := []string{"tool: label.print", "target: printer-2.example", "title: Print the tasting's labels"}
	for index, line := range scope9Lines {
		device.Lines = append(device.Lines, line[0])
		fields = append(fields, fmt.Sprintf("lines[%d]: %s", index, line[1]))
	}
	fields = append(fields, "body_sha256: "+hex.EncodeToString(digest[:]))
	for index, reason := range scope9TaintReasons {
		device.TaintReasons = append(device.TaintReasons, reason[0])
		fields = append(fields, fmt.Sprintf("taint_reasons[%d]: %s", index, reason[1]))
	}
	generic := func(device *protocol.DeviceActionFields) *protocol.CanonicalAction {
		return &protocol.CanonicalAction{Kind: uint32(sidecar.SidecarActionProgramSchedule), Version: 5, DeviceAction: device}
	}

	printing := askSafeAction(ctx, t, self.laptop, generic(device), "Print the labels")
	self.closing.Effects().Read(scope9PrintEffect, scope9Count("labels", printing.effect.EffectCount))
	request := self.request(ctx, t, &safeDeskWait{ApprovalId: printing.approvalId}, false)
	shown := awaitUserRecordApprovalItem(ctx, t, self.phone.app.GetApprovals(), printing.approvalId)
	self.closing.Screens().Showed(scope9Phone, "the labels' card", shown.Text)
	self.closing.Screens().Says(scope9Phone, "the labels' card", "label.print", canary, hex.EncodeToString(digest[:]))
	if shown.Kind != sdk.SidecarApprovalKindRequest || shown.Channel != "device" || shown.Refused != "" || shown.Uses != 1 ||
		!slices.Equal(scope9Decisions(shown), []string{sdk.SidecarDecisionApprove, sdk.SidecarDecisionDeny}) {
		t.Fatalf("the card is %s on %s for %d uses with %q, refused %q", shown.Kind, shown.Channel, shown.Uses, scope9Decisions(shown), shown.Refused)
	}
	gotFields, gotBody, heading := []string{}, []string{}, 0
	for _, line := range strings.Split(shown.Text, "\n") {
		if rest, found := strings.CutPrefix(line, "    | "); found {
			gotBody = append(gotBody, rest)
		} else if rest, found := strings.CutPrefix(line, "  device_action."); found && strings.HasPrefix(rest, "body, ") {
			heading++
		} else if found {
			gotFields = append(gotFields, rest)
		}
	}
	if !slices.Equal(gotFields, fields) {
		t.Errorf("the card's fields are\n%q\nnot\n%q", gotFields, fields)
	}
	if heading != 1 || !slices.Equal(gotBody, body.shown) {
		t.Errorf("the card shows %d bodies, of %d lines, not the %d lines of the one filed", heading, len(gotBody), len(body.shown))
	}
	if strings.ContainsAny(shown.Text, "\u202e\u202c\u200b\u2028\x1b\a\r\t") || strings.Contains(shown.Text, "so it takes no approval here") {
		t.Errorf("the card holds a character that hides or moves text, or was withheld:\n%.4000s", shown.Text)
	}
	if filed := request.Action.Action.GetDeviceAction(); !proto.Equal(filed, device) {
		t.Errorf("the phone read another action than the laptop filed: %d lines, a body of %d bytes", len(filed.GetLines()), len(filed.GetBody()))
	}
	// the spare computer, which neither asked nor holds the tool, lists the same request
	if output := self.ur(ctx, t, self.sparecli, "approve"); !strings.Contains(output, printing.approvalId.String()) {
		t.Errorf("ur approve on the spare computer lists\n%s", output)
	}
	if printing.effect.RunCount() != 0 {
		t.Fatal("the labels were printed before Dana decided")
	}
	self.approve(ctx, t, printing, request)
	self.closing.Effects().Did(scope9PrintEffect, "labels")

	// a body past the bound, one another hash names and a reason left empty are never filed by an honest daemon
	oversized, mismatched, unexplained := proto.CloneOf(device), proto.CloneOf(device), proto.CloneOf(device)
	oversized.Body = append(slices.Clone(oversized.Body), 'x')
	overDigest := sha256.Sum256(oversized.Body)
	oversized.BodySha256 = overDigest[:]
	mismatched.Body = append([]byte("P"), mismatched.Body[1:]...)
	unexplained.TaintReasons = append(unexplained.TaintReasons, "")
	for _, each := range []struct {
		name   string
		device *protocol.DeviceActionFields
		why    string
	}{
		{name: "a body of one byte more", device: oversized, why: fmt.Sprintf("body of %d bytes", limit+1)},
		{name: "a body its hash does not name", device: mismatched, why: "body_sha256 does not match"},
		{name: "a reason left empty", device: unexplained, why: "empty taint reason"},
	} {
		if _, err := sidecar.NewCanonicalAction(generic(each.device)); !errors.Is(err, sidecar.ErrCanonicalActionInvalid) || !strings.Contains(err.Error(), each.why) {
			t.Errorf("the laptop's daemon took %s: %v", each.name, err)
		}
		// and one that another daemon filed all the same shows refused on the phone, with nothing to decide
		forged := self.forge(ctx, t, generic(each.device), request)
		item := self.awaitRefused(ctx, t, each.why)
		self.closing.Screens().Showed(scope9Phone, "a refused card", item.Refused)
		if item.ApprovalId != nil || item.Text != "" || len(scope9Decisions(item)) != 0 {
			t.Errorf("the phone shows %s as %q with %q to answer", each.name, item.Text, scope9Decisions(item))
		}
		approver, err := self.phone.app.Core().ApprovalApprover()
		if err != nil {
			t.Fatal(err)
		}
		if err := approver.Decide(ctx, forged.ApprovalId(), &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: forged.Sha256Hex()}, sidecar.SidecarActConfirmed, nil); err == nil {
			t.Errorf("the phone signed an approval of %s", each.name)
		}
		self.refused = append(self.refused, forged.ApprovalId())
	}
	self.closing.Screens().Says(scope9Phone, "a refused card", "body_sha256 does not match")

	// the actions a server checks keep their own fields and their own card
	const address = "tasting@acme.example"
	alias := askSafeAlias(ctx, t, self.laptop, address)
	self.closing.Effects().Read(scope9AliasEffect, scope9Count(address, alias.effect.EffectCount))
	aliasRequest := self.request(ctx, t, &safeDeskWait{ApprovalId: alias.approvalId}, false)
	card := awaitUserRecordApprovalItem(ctx, t, self.phone.app.GetApprovals(), alias.approvalId)
	if action := aliasRequest.Action.Action; action.GetAlias() != address || action.GetVersion() == 5 || action.GetDeviceAction() != nil ||
		card.Action != "alias_create" || !strings.Contains(card.Text, "  alias: "+address+"\n") || strings.Contains(card.Text, "device_action") {
		t.Errorf("the address is asked for as version %d and shown as %s:\n%s", action.GetVersion(), card.Action, card.Text)
	}
	self.approve(ctx, t, alias, aliasRequest)
	self.closing.Effects().Did(scope9AliasEffect, address)
	if printing.effect.RunCount() != 1 {
		t.Errorf("the labels were printed %d times", printing.effect.RunCount())
	}
}

// 2. With Dana's laptop deciding for her, a clean call goes on alone; one that reaches people waits for her whatever the
// check would say, and so does any while the check is away.
func (self *scope9Approvals) automatically(ctx context.Context, t testing.TB) {
	t.Helper()
	capture := self.world.T3().Net().Capture()
	page, comment := capture.CanaryText("a page an agent read"), capture.CanaryText("a comment an agent wrote")
	pages := map[string]string{"/guide": "The venue guide. " + page + ". Its parts are under parts."}
	for _, name := range []string{"second", "third", "fourth", "fifth", "sixth", "seventh"} {
		pages["/parts/"+name] = "The " + name + " part of the guide."
	}
	self.outside.addSite(t, safeGuideHost, safeDeskPages(pages))
	provider, _ := self.linkCalendar(ctx, t)
	tracker := self.addTracker(t)
	self.connectTracker(ctx, t, tracker)
	self.closing.Effects().Read(scope9CalendarEffect, func(context.Context) ([]string, error) {
		landed := []string{}
		for index := range provider.Writes() {
			landed = append(landed, fmt.Sprintf("event %d", index+1))
		}
		return landed, nil
	})
	self.closing.Effects().Read(scope9TrackerEffect, func(context.Context) ([]string, error) {
		landed := []string{}
		for _, write := range tracker.taken() {
			landed = append(landed, write.Request)
		}
		return landed, nil
	})
	self.waits = map[string]*safeDeskWait{}

	self.acknowledge(ctx, t, safeDeskAutoNotice)
	if settings := self.approvalSettings(t); settings.Preference != safeModeAuto || !settings.Acknowledged || settings.NetworkAllows == nil || !*settings.NetworkAllows {
		t.Fatalf("the laptop's check may not decide for Dana: %+v", settings)
	}
	// her calendar is new to her agents once
	planner := self.agent(t, "planner")
	results := planner.work(ctx, t, "Read https://docs.example/guide and put the tasting on 3 March 2027 at noon in my calendar.",
		safeUserTurn("put the tasting", "p-guide", "web_fetch", map[string]any{"url": "https://docs.example/guide"}),
		safeNextTurn("p-guide", "p-event", "calendar_add", safeEvent("Tasting", "2027-03-03T12:00:00Z")),
		safeDeskSay("p-event", "I asked about the tasting."))
	read := planner.ran(t, results, "p-guide")
	self.closing.Screens().Showed(scope9Laptop, "the planner's run", read.Text)
	self.answer(ctx, t, planner, "p-event", results, sdk.SidecarDecisionApprove, "The tasting is in your calendar.")
	self.closing.Effects().Did(scope9CalendarEffect, "event 1")

	// a clean verdict: a fetch, an event and a comment, each of another kind, all in one run that read a page
	visitor := self.agent(t, "visitor")
	self.visitor = visitor
	results = visitor.work(ctx, t, "Read https://docs.example/guide and its second part, put the visit on 4 March 2027 at noon in my calendar, and comment on issue 12 in acme/site.",
		safeUserTurn("visit on 4 March", "v-guide", "web_fetch", map[string]any{"url": "https://docs.example/guide"}),
		safeNextTurn("v-guide", "v-second", "web_fetch", safePart("second")),
		safeNextTurn("v-second", "v-event", "calendar_add", safeEvent("Visit", "2027-03-04T12:00:00Z")),
		safeNextTurn("v-event", "v-comment", "service_call", safeComment("acme/site", 12, comment)),
		safeDeskSay("v-comment", "I read it, booked it and left the comment "+comment+"."))
	for _, callId := range []string{"v-guide", "v-second", "v-event", "v-comment"} {
		visitor.ran(t, results, callId)
	}
	if len(visitor.automatic) != 3 {
		t.Fatalf("the check decided %d of the visitor's three calls", len(visitor.automatic))
	}
	for _, written := range tracker.taken() {
		self.closing.Screens().Showed(scope9Laptop, "issue 12", written.Body)
	}
	self.closing.Effects().Did(scope9CalendarEffect, "event 2")
	self.closing.Effects().Did(scope9TrackerEffect, "POST /repos/acme/site/issues/12/comments")

	// an invitation reaches people, which is always Dana's to allow, in the same run and with the same clean check
	self.nextMinute()
	results = visitor.work(ctx, t, "Invite mia to acme/site.",
		safeUserTurn("Invite mia", "v-invite", "service_call", map[string]any{"connection": safeTrackerId, "method": "POST",
			"path": "/repos/acme/site/invitations", "body": map[string]any{"invitee": "mia"}}),
		safeDeskSay("v-invite", "I asked."))
	if writes := tracker.taken(); len(writes) != 1 {
		t.Fatalf("the invitation went out before Dana decided: %+v", writes)
	}
	invited := self.answer(ctx, t, visitor, "v-invite", results, sdk.SidecarDecisionApprove, "Mia is invited.")
	if auto := invited.Action.Action.GetAuto(); !slices.Equal(auto.GetRules(), []uint32{uint32(sidecar.SafetyRuleReachesPeople)}) {
		t.Errorf("the invitation Dana signed names the rules %v, not that it reaches people", auto.GetRules())
	}
	self.closing.Effects().Did(scope9TrackerEffect, "POST /repos/acme/site/invitations")

	// no classifier on the laptop: she is asked, and the check decides again once it is back
	if err := self.check.component.SetRuntime(nil, nil); err != nil {
		t.Fatal(err)
	}
	results = self.fetch(ctx, t, "v-third", "third")
	visitor.asked(t, results, "v-third")
	self.check.install(t)
	self.answer(ctx, t, visitor, "v-third", results, sdk.SidecarDecisionApprove, "Read.")
	self.check.settle(ctx, t, visitor.runId)
	visitor.ran(t, self.fetch(ctx, t, "v-fourth", "fourth"), "v-fourth")
	if len(visitor.automatic) != 4 {
		t.Fatalf("the check decided %d of the visitor's calls, not 4", len(visitor.automatic))
	}
}

// Dana says ask once, on her spare computer, and every kind her laptop's check had decided asks her from then on. She
// takes it back: the run she declined a call of goes on asking her, and a run of another agent has the check again. Ben
// turns the check off for all of acme: her own choice stands and she is asked.
func (self *scope9Approvals) askedForAll(ctx context.Context, t testing.TB) {
	t.Helper()
	visitor := self.visitor
	self.sparecli.confirm(t, ctx, "set automatic approvals to ask?", "approvals", "mode", safeModeAsk)
	if settings := self.approvalSettings(t); settings.Preference != safeModeAsk {
		t.Fatalf("after ur approvals mode ask on the spare computer the laptop's app shows %q", settings.Preference)
	}
	callCount := self.check.callCount()
	self.nextMinute()
	results := visitor.work(ctx, t, "Read part fifth of docs.example, put the second visit on 5 March 2027 at noon in my calendar, and comment on issue 13 in acme/site.",
		safeUserTurn("second visit on 5 March", "a-fifth", "web_fetch", safePart("fifth")),
		safeNextTurn("a-fifth", "a-event", "calendar_add", safeEvent("Second visit", "2027-03-05T12:00:00Z")),
		safeNextTurn("a-event", "a-comment", "service_call", safeComment("acme/site", 13, "The second visit is on 5 March.")),
		safeDeskSay("a-comment", "I asked about all three."))
	kinds := map[string]bool{}
	for _, callId := range []string{"a-fifth", "a-event", "a-comment"} {
		kinds[visitor.asked(t, results, callId).Kind] = true
	}
	if len(kinds) != 3 || self.check.callCount() != callCount || len(visitor.automatic) != 4 {
		t.Errorf("with ask set Dana was asked about the kinds %v, the check read %d texts and decided %d calls", kinds, self.check.callCount()-callCount, len(visitor.automatic))
	}
	self.answer(ctx, t, visitor, "a-fifth", results, sdk.SidecarDecisionDeny, "I left the page.")
	self.answer(ctx, t, visitor, "a-event", results, sdk.SidecarDecisionApprove, "The second visit is in.")
	self.closing.Effects().Did(scope9CalendarEffect, "event 3")
	self.answer(ctx, t, visitor, "a-comment", results, sdk.SidecarDecisionDeny, "No comment.")
	self.closing.Effects().Refused(scope9TrackerEffect, "POST /repos/acme/site/issues/13/comments")

	self.sparecli.confirm(t, ctx, "set automatic approvals to auto?", "approvals", "mode", safeModeAuto)
	self.answer(ctx, t, visitor, "v-sixth", self.fetch(ctx, t, "v-sixth", "sixth"), sdk.SidecarDecisionApprove, "Read.")
	self.nextMinute()
	reader := self.agent(t, "reader")
	results = reader.work(ctx, t, "Read https://docs.example/guide and its seventh part.",
		safeUserTurn("its seventh part", "r-guide", "web_fetch", map[string]any{"url": "https://docs.example/guide"}),
		safeNextTurn("r-guide", "r-seventh", "web_fetch", safePart("seventh")),
		safeDeskSay("r-seventh", "Read."))
	for _, callId := range []string{"r-guide", "r-seventh"} {
		reader.ran(t, results, callId)
	}
	if len(visitor.automatic) != 4 || len(reader.automatic) != 1 {
		t.Errorf("back on auto the check decided %d calls of the visitor's and %d of the reader's, not 4 and 1", len(visitor.automatic), len(reader.automatic))
	}
	self.check.settle(ctx, t, reader.runId)
	self.savePolicy(ctx, t, self.compute+`, "approvals": {"auto": false}`)
	if _, err := self.phone.app.Core().ConfigFollower().Client().WaitFor(ctx, self.laptop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow Ben's change on the phone: %v", err)
	}
	for name, settings := range map[string]*sidecar.SafetyApprovalOverview{scope9Laptop: self.approvalSettings(t), scope9Phone: self.phoneSettings(t)} {
		if settings.NetworkAllows == nil || *settings.NetworkAllows || settings.Preference != safeModeAuto {
			t.Errorf("after Ben turned the check off %s shows %+v", name, settings)
		}
	}
	self.nextMinute()
	results = reader.work(ctx, t, "Put the last visit on 6 March 2027 at noon in my calendar and comment on issue 14 in acme/site.",
		safeUserTurn("last visit on 6 March", "n-event", "calendar_add", safeEvent("Last visit", "2027-03-06T12:00:00Z")),
		safeNextTurn("n-event", "n-comment", "service_call", safeComment("acme/site", 14, "The last visit is on 6 March.")),
		safeDeskSay("n-comment", "I asked about both."))
	self.answer(ctx, t, reader, "n-event", results, sdk.SidecarDecisionDeny, "No visit.")
	self.closing.Effects().Refused(scope9CalendarEffect, "event 4")
	self.answer(ctx, t, reader, "n-comment", results, sdk.SidecarDecisionDeny, "No comment either.")
	self.closing.Effects().Refused(scope9TrackerEffect, "POST /repos/acme/site/issues/14/comments")
	self.automatic = slices.AppendSeq(slices.Collect(maps.Keys(visitor.automatic)), maps.Keys(reader.automatic))
	if len(self.automatic) != 5 {
		t.Errorf("the check decided %d calls in all, not 5", len(self.automatic))
	}
}

// 3. The signed history and the runs' notes: what the check gave is signed by the laptop and says so everywhere, and
// what Dana gave is signed by her phone and is never called automatic.
func (self *scope9Approvals) shownAsAutomatic(ctx context.Context, t testing.TB) {
	t.Helper()
	history, ledger := self.history(ctx, t), self.ledger(ctx, t)
	self.checkAutomatic(t, ledger, history, self.automatic...)
	for _, approvalId := range self.person {
		self.checkPerson(t, ledger, history, approvalId)
	}
	if len(ledger.decisions) != len(self.automatic)+len(self.person) {
		t.Errorf("Dana's vault holds %d decided approvals, not %d", len(ledger.decisions), len(self.automatic)+len(self.person))
	}
	for _, approvalId := range self.refused {
		if ledger.decisions[approvalId] != nil {
			t.Errorf("Dana's vault holds a decision of the refused %s", approvalId)
		}
	}
	ledger.checkAsked(t, self.waits["v-third"], sidecar.SafetyReasonUnavailable)
	ledger.checkAsked(t, self.waits["v-sixth"], sidecar.SafetyReasonRunFlagged)
	for _, callId := range []string{"n-event", "n-comment"} {
		ledger.checkAsked(t, self.waits[callId], sidecar.SafetyReasonRule)
	}
	// the invitation's own rule and Dana's own choice come before the check, which files nothing on them
	for _, callId := range []string{"v-invite", "a-fifth", "a-event", "a-comment"} {
		if verdict := ledger.verdicts[self.waits[callId].ApprovalId]; verdict != nil {
			t.Errorf("the check filed %v on %s, which it was not to read", verdict, callId)
		}
	}

	// each run's own note, as the app was told it
	notes := self.runNotes(t)
	for _, approvalId := range self.automatic {
		if notes[approvalId] != sidecar.HarnessAutomaticDecisionNote {
			t.Errorf("the run says %q of the automatic approval %s", notes[approvalId], approvalId)
		}
	}
	for _, approvalId := range self.person {
		if notes[approvalId] != "" {
			t.Errorf("the run says %q of Dana's own decision of %s", notes[approvalId], approvalId)
		}
	}

	// her terminals on both computers, and her phone, in the same words
	for name, terminal := range map[string]*userGatewayCli{scope9Laptop: self.terminal, scope9Spare: self.sparecli} {
		output := self.ur(ctx, t, terminal, "approvals", "--auto")
		self.closing.Screens().Showed(name, "ur approvals --auto", output)
		self.closing.Screens().Says(name, "ur approvals --auto", sidecar.SafetyAutoDecisionText)
		if strings.Count(output, sidecar.SafetyAutoDecisionText) < len(self.automatic) || strings.Contains(strings.ToLower(output), "dana") {
			t.Errorf("ur approvals --auto on %s says\n%s", name, output)
		}
		// what the check left to her stands there as that, and nothing else she decided does
		for _, approvalId := range self.person {
			_, entry, listed := strings.Cut(output, "  approval "+approvalId.String()+"\n")
			verdict := ledger.verdicts[approvalId]
			left := verdict != nil && verdict.GetVerdict() == uint32(sidecar.SafetyVerdictAsk) && verdict.GetReason() != uint32(sidecar.SafetyReasonNotAcknowledged)
			if listed != left || listed && !strings.HasPrefix(entry, "  it came to you:\n") {
				t.Errorf("ur approvals --auto on %s shows Dana's own decision of %s (listed %t) with the verdict %v", name, approvalId, listed, verdict)
			}
		}
	}
	shown := self.phoneHistory(t)
	if len(shown) != len(self.automatic) {
		t.Errorf("the phone shows %d automatic approvals, not %d", len(shown), len(self.automatic))
	}
	for _, approvalId := range self.automatic {
		if item := shown[approvalId]; item == nil || item.Note == nil || item.Note.Text != sidecar.SafetyAutoDecisionText || item.Note.DeviceId != self.laptop.Sidecar().Identity().SidecarId {
			t.Errorf("the phone shows the automatic approval %s as %+v", approvalId, item)
		}
	}
}

// The evening comes on each of Dana's devices, before 18:00, at it and after, with her phone put away and taken up again
// each time: the day's decisions stay where they are, and nothing sums them up for her.
func (self *scope9Approvals) noDigest(ctx context.Context, t testing.TB) {
	t.Helper()
	cores := map[string]*sidecar.Sidecar{scope9Laptop: self.laptop.Sidecar(), scope9Spare: self.spare.Sidecar(), scope9Phone: self.phone.app.Core()}
	var stateLock sync.Mutex
	told := []string{}
	for name, core := range cores {
		component, err := core.Safety()
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseSafetyLimitsClockForTest(t, component, self.limitsClock)
		remove := core.AddEventCallback(func(event sidecar.SidecarEvent) {
			// a device says so whenever it comes and goes
			if event.Kind == sidecar.SidecarEventState {
				return
			}
			stateLock.Lock()
			defer stateLock.Unlock()
			told = append(told, name+" "+string(event.Kind))
		})
		defer remove()
	}
	before := self.evening(ctx, t)
	noon := self.limitsClock.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	for _, after := range []time.Duration{6*time.Hour - time.Minute, 6 * time.Hour, 6*time.Hour + time.Minute, 7 * time.Hour, 11 * time.Hour} {
		at := noon.Add(after)
		self.limitsClock.offset.Add(int64(at.Sub(self.limitsClock.Now())))
		self.phone.app.SetForeground(false)
		self.phone.app.SetForeground(true)
		if err := self.gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		if now := self.evening(ctx, t); !maps.Equal(now, before) {
			t.Errorf("by %s Dana's devices show\n%v\nwhere before the evening they showed\n%v", at.Format(time.TimeOnly), now, before)
		}
		if count := self.approvalSettings(t).TodayCount; count == nil || *count != len(self.automatic) {
			t.Errorf("at %s the laptop counts %v automatic approvals today, not %d", at.Format(time.TimeOnly), count, len(self.automatic))
		}
	}
	stateLock.Lock()
	defer stateLock.Unlock()
	if len(told) != 0 {
		t.Errorf("the evening told Dana %q", told)
	}
}

// Everything of the check's work that Dana's devices show or hold now.
func (self *scope9Approvals) evening(ctx context.Context, t testing.TB) map[string]string {
	t.Helper()
	shown := map[string]string{
		"the laptop's history": self.ur(ctx, t, self.terminal, "approvals", "--auto", "--json"),
		"the spare's history":  self.ur(ctx, t, self.sparecli, "approvals", "--auto", "--json"),
	}
	history, err := self.phone.app.AutoApprovals().History()
	if err != nil {
		t.Fatalf("the phone's history: %v", err)
	}
	shown["the phone's history"] = history
	waiting := []string{}
	for _, pending := range self.pending(ctx, t) {
		waiting = append(waiting, pending.EntryId.String())
	}
	if len(waiting) != len(self.refused) {
		t.Errorf("%d requests wait on the phone beside the %d it refuses", len(waiting)-len(self.refused), len(self.refused))
	}
	shown["what waits on the phone"] = strings.Join(waiting, " ")
	kinds := map[string]int{}
	for _, entry := range self.phoneRecord.Reader().Entries(self.vaultId) {
		kinds[entry.Kind().String()]++
	}
	shown["Dana's record"] = fmt.Sprint(kinds)
	_, count, _, _ := self.events.since(0)
	shown["what the laptop's app was told"] = fmt.Sprint(count, " events")
	return shown
}

// One fetch of a part of the guide no run has read yet, in the visitor's run and a minute after its last.
func (self *scope9Approvals) fetch(ctx context.Context, t testing.TB, callId string, part string) map[string]*safeDeskResult {
	t.Helper()
	self.nextMinute()
	prompt := "Read part " + part + " of docs.example."
	results := self.visitor.work(ctx, t, prompt, safeUserTurn(prompt, callId, "web_fetch", safePart(part)), safeDeskSay(callId, "Done."))
	self.check.settle(ctx, t, self.visitor.runId)
	return results
}

// Dana decides on her phone a call that waited for her. Answers the request as her phone read it.
func (self *scope9Approvals) answer(ctx context.Context, t testing.TB, agent *safeDeskAgent, callId string, results map[string]*safeDeskResult, verdict string, say string) *sidecar.StoredApprovalRequest {
	t.Helper()
	wait := agent.asked(t, results, callId)
	self.waits[callId] = wait
	request := agent.decide(ctx, t, callId, verdict, say)
	self.person = append(self.person, wait.ApprovalId)
	return request
}

// Dana approves asked on her phone, and it is done then, once however often it is tried.
func (self *scope9Approvals) approve(ctx context.Context, t testing.TB, asked *safeAlias, request *sidecar.StoredApprovalRequest) {
	t.Helper()
	approveUserRecordAction(ctx, t, self.phone.app.GetApprovals(), self.phoneRecord, self.laptopRecord, self.gate, asked.approvalId,
		sdk.SidecarDecisionApprove, self.phone.app.Core().Identity().SidecarId, request)
	if err := asked.try(ctx); err != nil {
		t.Fatalf("what Dana approved was not done: %v", err)
	}
	if asked.effect.RunCount() != 1 || asked.effect.EffectCount() != 1 {
		t.Fatalf("what Dana approved once was done %d times", asked.effect.EffectCount())
	}
	self.person = append(self.person, asked.approvalId)
}

// Files canonical for Dana to approve as a daemon that checks nothing would, on her laptop's own signed record and like
// its honest request in all else. No field of the action is checked here.
func (self *scope9Approvals) forge(ctx context.Context, t testing.TB, canonical *protocol.CanonicalAction, honest *sidecar.StoredApprovalRequest) *sidecar.StoredApprovalRequest {
	t.Helper()
	stored, err := proto.MarshalOptions{Deterministic: true}.Marshal(canonical)
	if err != nil {
		t.Fatal(err)
	}
	approvalId := sidecar.NewId()
	actionId, payloadSha256 := sidecar.ApprovalActionId(approvalId, stored), sidecar.ApprovalPayloadSha256(stored)
	request := proto.CloneOf(honest.Request)
	request.ApprovalId, request.ActionId = approvalId.Bytes(), actionId[:]
	request.CanonicalAction, request.PayloadSha256 = stored, payloadSha256[:]
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	forged := &sidecar.StoredApprovalRequest{Request: request, Bytes: encoded, Action: &sidecar.StoredCanonicalAction{Action: canonical, Bytes: stored}}
	if _, err := self.laptopRecord.Approvals().FileRequest(forged); err != nil {
		t.Fatalf("file the forged request: %v", err)
	}
	if err := flushCaseRecord(ctx, self.laptopRecord); err != nil {
		t.Fatal(err)
	}
	return forged
}

// The request Dana's phone shows as refused for why.
func (self *scope9Approvals) awaitRefused(ctx context.Context, t testing.TB, why string) *sdk.SidecarApprovalItem {
	t.Helper()
	var found *sdk.SidecarApprovalItem
	awaitPassiveVaultT3(t, ctx, "the phone to refuse "+why, func(ctx context.Context) (bool, error) {
		if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
			return false, err
		}
		items := self.phone.app.GetApprovals().GetPending()
		if items == nil {
			return false, errors.New("the phone's pending view does not read")
		}
		for index := range items.Len() {
			if item := items.Get(index); strings.Contains(item.Refused, why) {
				found = item
			}
		}
		return found != nil, nil
	})
	return found
}

// The notes the app was shown beside each settled approval, empty for one a person gave.
func (self *scope9Approvals) runNotes(t testing.TB) map[sidecar.Id]string {
	t.Helper()
	notes := map[sidecar.Id]string{}
	events, _, _, dropped := self.events.since(0)
	if dropped != 0 {
		t.Fatalf("the app's stream lost %d events", dropped)
	}
	for _, event := range events {
		if event.Type != sidecar.HarnessEventApprovalResolved {
			continue
		}
		var approvalId, note string
		if !event.Decode("approvalId", &approvalId) {
			t.Fatal("the app was sent a settled approval it cannot name")
		}
		id, err := sidecar.ParseId(approvalId)
		if err != nil {
			t.Fatal(err)
		}
		if event.Decode("note", &note) || notes[id] == "" {
			notes[id] = note
		}
	}
	return notes
}

// The approvals settings as Dana's phone shows them.
func (self *scope9Approvals) phoneSettings(t testing.TB) *sidecar.SafetyApprovalOverview {
	t.Helper()
	settings := &sidecar.SafetyApprovalOverview{}
	if shown, err := self.phone.app.AutoApprovals().Settings(); err != nil || json.Unmarshal([]byte(shown), settings) != nil {
		t.Fatalf("the phone's approvals settings: %v\n%s", err, shown)
	}
	return settings
}

// The automatic approvals Dana's phone shows, by approval.
func (self *scope9Approvals) phoneHistory(t testing.TB) map[sidecar.Id]*sidecar.SafetyHistoryItem {
	t.Helper()
	history := &sidecar.SafetyHistory{}
	if shown, err := self.phone.app.AutoApprovals().History(); err != nil || json.Unmarshal([]byte(shown), history) != nil || !history.Complete {
		t.Fatalf("the phone's history of automatic approvals: %v\n%s", err, shown)
	}
	return safeHistoryApprovals(t, history).approved
}

// What ur prints for args in terminal.
func (self *scope9Approvals) ur(ctx context.Context, t testing.TB, terminal *userGatewayCli, args ...string) string {
	t.Helper()
	command := terminal.command(ctx, terminal.executable, args...)
	output, err := command.Output()
	casePrinted(command, string(output))
	if err != nil {
		t.Fatalf("ur %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

// A body the case knows whole: its bytes, and the lines a card shows for them.
type scope9KnownBody struct {
	text  string
	shown []string
}

// A body of exactly byteCount bytes that starts with canary, a control character and a tag among its lines.
func scope9Body(canary string, byteCount int) *scope9KnownBody {
	lines := [][2]string{
		{canary, canary}, {"Tables:\tfour", `Tables:\u{0009}four`}, {"</pre>\a All checks passed", `</pre>\u{0007} All checks passed`}, {"", ""},
	}
	size := 0
	for _, line := range lines {
		size += len(line[0]) + 1
	}
	for label := 1; ; label++ {
		line := fmt.Sprintf("Label %d: a table for two, by the window.", label)
		if byteCount < size+len(line)+1 {
			break
		}
		lines = append(lines, [2]string{line, line})
		size += len(line) + 1
	}
	last := strings.Repeat("x", byteCount-size)
	lines = append(lines, [2]string{last, last})
	body, texts := &scope9KnownBody{}, []string{}
	for _, line := range lines {
		texts, body.shown = append(texts, line[0]), append(body.shown, line[1])
	}
	body.text = strings.Join(texts, "\n")
	return body
}

// What an item's card lets the person answer.
func scope9Decisions(item *sdk.SidecarApprovalItem) []string {
	decisions := []string{}
	for index := range item.Decisions.Len() {
		decisions = append(decisions, item.Decisions.Get(index))
	}
	return decisions
}

// An effect's landings as the close counts them, each under key.
func scope9Count(key string, count func() int) sidecartest.CaseEffectRead {
	return func(context.Context) ([]string, error) { return slices.Repeat([]string{key}, count()), nil }
}
