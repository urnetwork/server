//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-12 (QD-1749, QD-1750, QD-2011): Dana writes on her phone and reviews each message on her tablet. An older app
// sends an approved message only when she presses Send again; the app of today says that her yes sends it, and it does,
// once. No yes ever sends words, recipients or a sender she did not read. Her Outbox, which the app holds in memory
// alone, shows on the home screen only while something in it needs her or is on its way.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Where a message of the Outbox stands, the most pressing first, as the home row picks what to say.
type notice12Stage int

const (
	notice12NotSent notice12Stage = iota
	notice12Problem
	notice12Waiting
	notice12Completing
	notice12Draft
	notice12OnWay
	notice12Sent
)

// The words of each stage, as the app has them (android's strings.xml, burner_outbox_* and burner_waiting*).
var notice12StageWords = map[notice12Stage]string{
	notice12NotSent:    "Not sent",
	notice12Problem:    "Not delivered to everyone",
	notice12Waiting:    "Waiting for approval on another device. Nothing was sent yet. After you approve it there, send it again.",
	notice12Completing: "Waiting for approval on another device. Approving sends this message.",
	notice12Draft:      "Draft",
	notice12OnWay:      "On its way",
	notice12Sent:       "Sent",
}

// What an approver reads where a yes sends the message, and what the Outbox says of everything it holds.
const (
	notice12Consequence = "Approving sends this message."
	notice12MemoryOnly  = "Kept only while the app is open."
)

// One message Dana wrote.
type notice12Letter struct {
	From    string
	To      []string
	Cc      []string
	Bcc     []string
	Subject string
	Body    string

	stage   notice12Stage
	problem string
	// The request that holds the last press, the send it became and what each domain outside said.
	approvalId string
	sendId     string
	domains    []*sdk.SidecarSendDomain
	approvals  notice12Approvals
	answers    chan *sdk.SidecarResult
}

// What the person who approves the message reads of it.
func (self *notice12Letter) reads() []string {
	return slices.Concat([]string{self.From, self.Subject, self.Body}, self.To, self.Cc, self.Bcc)
}

// The message as the app hands it to Send, its lists its own.
func (self *notice12Letter) draft() *sdk.SidecarDraft {
	list := func(addresses []string) *sdk.StringList {
		values := sdk.NewStringList()
		for _, address := range addresses {
			values.Add(address)
		}
		return values
	}
	return &sdk.SidecarDraft{
		From: self.From, To: list(self.To), Cc: list(self.Cc), Bcc: list(self.Bcc), Subject: self.Subject, Body: self.Body,
	}
}

// A mail_send event the app raised.
type notice12Event struct {
	approvalId string
	sendId     string
	outcome    string
}

// The phone's Outbox, scripted over what the app's mail answers: it holds what Dana wrote while the app is open, asks
// each send once, and reads what became of one as it goes out and as the app's mail_send event names it.
type notice12Outbox struct {
	app     *sdk.Sidecar
	screens *sidecartest.CaseScreens
	letters []*notice12Letter
	sub     sdk.Sub

	stateLock sync.Mutex
	events    []*notice12Event
	changed   chan struct{}
}

// Opens the Outbox of a newly opened app: empty, since the app keeps no message.
func openNotice12Outbox(app *sdk.Sidecar, screens *sidecartest.CaseScreens) *notice12Outbox {
	self := &notice12Outbox{app: app, screens: screens, changed: make(chan struct{}, 1)}
	self.sub = app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		if event.Kind != string(sidecar.SidecarEventMailSend) {
			return
		}
		raised := &notice12Event{outcome: event.Outcome}
		if event.ApprovalId != nil {
			raised.approvalId = event.ApprovalId.String()
		}
		if event.SendId != nil {
			raised.sendId = event.SendId.String()
		}
		self.stateLock.Lock()
		self.events = append(self.events, raised)
		self.stateLock.Unlock()
		select {
		case self.changed <- struct{}{}:
		default:
		}
	}))
	return self
}

// How many mail_send events the app raised that match.
func (self *notice12Outbox) eventCount(matches func(*notice12Event) bool) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, event := range self.events {
		if matches(event) {
			count++
		}
	}
	return count
}

// Keeps what Dana wrote and did not send.
func (self *notice12Outbox) keep(letter *notice12Letter) *notice12Letter {
	letter.stage = notice12Draft
	self.letters = append(self.letters, letter)
	return letter
}

// Dana is done with a message, or throws it away.
func (self *notice12Outbox) discard(letter *notice12Letter) {
	self.letters = slices.DeleteFunc(self.letters, func(held *notice12Letter) bool { return held == letter })
}

// The Outbox's row on the home screen: how many messages need something and the most pressing of it, "" for no row.
func (self *notice12Outbox) row() string {
	count, pressing := 0, notice12Sent
	for _, letter := range self.letters {
		if letter.stage != notice12Sent {
			count++
			pressing = min(pressing, letter.stage)
		}
	}
	if count == 0 {
		return ""
	}
	return fmt.Sprintf("Outbox, %d: %s", count, notice12StageWords[pressing])
}

// Checks the home row, count 0 for none, and shows the home screen.
func (self *notice12Outbox) checkRow(t testing.TB, when string, count int, stage notice12Stage) {
	t.Helper()
	want := ""
	if 0 < count {
		want = fmt.Sprintf("Outbox, %d: %s", count, notice12StageWords[stage])
	}
	row := self.row()
	if row != want {
		t.Errorf("%s, the home row reads %q, want %q", when, row, want)
	}
	if row != "" {
		self.screens.Showed("phone", "outbox", row+"\n"+notice12MemoryOnly)
	}
}

// Dana presses Send. An app that completes on approval passes a listener for the request; an older one has only Send.
func (self *notice12Outbox) press(letter *notice12Letter, completes bool) {
	letter.approvals, letter.answers = make(notice12Approvals, 1), make(chan *sdk.SidecarResult, 1)
	answers := letter.answers
	callback := s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		if err != nil || result == nil {
			result = &sdk.SidecarResult{Message: fmt.Sprintf("the app answered %+v, %v", result, err)}
		}
		answers <- result
	})
	if completes {
		self.app.GetMail().SendOnApproval(letter.draft(), letter.approvals, callback)
	} else {
		self.app.GetMail().Send(letter.draft(), callback)
	}
}

// Waits for what the press came to, as the screen then says it.
func (self *notice12Outbox) awaitAnswer(ctx context.Context, t testing.TB, letter *notice12Letter) *sdk.SidecarResult {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	select {
	case answer := <-letter.answers:
		approvalId, waits := strings.CutPrefix(answer.Value, "approval_pending:")
		switch {
		case answer.Ok:
			letter.stage, letter.sendId, letter.problem = notice12OnWay, answer.Value, ""
		case waits:
			letter.stage, letter.approvalId = notice12Waiting, approvalId
		default:
			letter.stage, letter.problem = notice12NotSent, answer.Code+" "+answer.Message
		}
		return answer
	case <-wait.Done():
		t.Fatalf("the app never answered the press of Send for %q: %v", letter.Subject, wait.Err())
		return nil
	}
}

// Waits until the app says that a yes to the press's request sends it.
func (self *notice12Outbox) awaitRequest(ctx context.Context, t testing.TB, letter *notice12Letter) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	select {
	case letter.approvalId = <-letter.approvals:
		letter.stage = notice12Completing
	case answer := <-letter.answers:
		t.Fatalf("the press of Send for %q ended with no request: %+v", letter.Subject, answer)
	case <-wait.Done():
		t.Fatalf("the app never said what a yes to %q does: %v", letter.Subject, wait.Err())
	}
}

// Dana changes a message that waits, which takes its request back first.
func (self *notice12Outbox) edit(ctx context.Context, t testing.TB, letter *notice12Letter, change func(*notice12Letter)) {
	t.Helper()
	if letter.stage == notice12Completing {
		if !self.app.GetMail().WithdrawApproval(letter.approvalId) {
			t.Fatalf("the app did not take back the request of %q", letter.Subject)
		}
		if answer := self.awaitAnswer(ctx, t, letter); answer.Ok || letter.stage != notice12NotSent {
			t.Fatalf("the taken back send of %q answered %+v", letter.Subject, answer)
		}
	}
	change(letter)
	letter.stage, letter.problem = notice12Draft, ""
}

// Reads what became of a message that went, as the app does when it goes and at each event that names it, until done.
func (self *notice12Outbox) follow(ctx context.Context, t testing.TB, letter *notice12Letter, done func(map[string]*sdk.SidecarSendDomain) bool) {
	t.Helper()
	sendId, err := sdk.ParseId(letter.sendId)
	if err != nil {
		t.Fatalf("the send of %q has no id: %v", letter.Subject, err)
	}
	wait, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	last := ""
	for {
		answers := make(chan *sdk.SidecarSendResult, 1)
		self.app.GetMail().GetSendResult(sendId, notice12SendResult(func(result *sdk.SidecarSendResult, err error) {
			if err != nil || result == nil {
				result = &sdk.SidecarSendResult{Message: fmt.Sprintf("%+v, %v", result, err)}
			}
			answers <- result
		}))
		select {
		case result := <-answers:
			last = result.Code + " " + result.Message
			if result.Ok {
				byDomain := map[string]*sdk.SidecarSendDomain{}
				letter.domains = []*sdk.SidecarSendDomain{}
				lines := []string{}
				for index := range result.Domains.Len() {
					domain := result.Domains.Get(index)
					letter.domains = append(letter.domains, domain)
					byDomain[domain.Domain] = domain
					lines = append(lines, strings.TrimSpace(domain.Domain+": "+domain.Outcome+" "+domain.Copy))
				}
				letter.stage = notice12StageOf(letter.domains)
				last = strings.Join(lines, "\n")
				if done(byDomain) {
					self.screens.Showed("phone", "sent message", letter.Subject+"\n"+last)
					return
				}
			}
		case <-wait.Done():
			t.Fatalf("the app never answered what became of %q: %v", letter.Subject, wait.Err())
		}
		select {
		case <-self.changed:
		case <-wait.Done():
			t.Fatalf("what became of %q stayed %q: %v", letter.Subject, last, wait.Err())
		}
	}
}

// Where a message that went stands by what each domain outside said.
func notice12StageOf(domains []*sdk.SidecarSendDomain) notice12Stage {
	stage := notice12Sent
	for _, domain := range domains {
		switch domain.Outcome {
		case sdk.SidecarSendOutcomeSent:
		case sdk.SidecarSendOutcomeQueued, sdk.SidecarSendOutcomeDeferred, sdk.SidecarSendOutcomeUnknown:
			stage = min(stage, notice12OnWay)
		default:
			stage = notice12Problem
		}
	}
	return stage
}

// The id of the request a press waits for, as the app tells its screen.
type notice12Approvals chan string

// Hands the request's id on.
func (self notice12Approvals) OnMailApproval(approvalId string) {
	self <- approvalId
}

// Whether the app lists address among its person's own.
func notice12HoldsAddress(app *sdk.Sidecar, address string) bool {
	aliases := app.GetMail().GetAliases()
	for index := range aliases.Len() {
		if aliases.Get(index).Address == address {
			return true
		}
	}
	return false
}

// Answers a GetSendResult call.
type notice12SendResult func(*sdk.SidecarSendResult, error)

// Hands the app's answer on.
func (self notice12SendResult) Result(result *sdk.SidecarSendResult, err error) {
	self(result, err)
}

// Dana's phone, which composes, and her tablet, which reviews, with the outside mail servers scripted.
type notice12World struct {
	home   *notice11Home
	tablet *userSdkPhone
	dana   *casePerson
	outbox *notice12Outbox
	queue  sidecar.SmtpMailbox
	// The subjects of what she sent so far, in order.
	sent []string
}

// The card of letter's request on the tablet.
func (self *notice12World) card(letter *notice12Letter, more ...string) *casePersonCard {
	return &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "mail_send", Reads: append(letter.reads(), more...)}
}

// Holds everything that left to what Dana sent: one entry each in her mailbox's outgoing queue while no computer of
// hers takes it, and one Sent copy each.
func (self *notice12World) checkSends(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	read := func() ([]string, int, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		queued, err := self.queue.ListOutbox(window)
		if err != nil {
			return nil, 0, err
		}
		page, err := self.home.laptopMail.List(window, &sidecar.MailListArgs{Folder: sidecar.MailFolderSent, Limit: 50})
		if err != nil {
			return nil, 0, err
		}
		subjects := []string{}
		for _, entry := range page.Entries {
			subjects = append(subjects, entry.Entry.GetSubject())
		}
		slices.Sort(subjects)
		return subjects, len(queued), nil
	}
	want := slices.Sorted(slices.Values(self.sent))
	userRecoveryWait(ctx, t, "what Dana sent "+when, func() (bool, error) {
		subjects, queued, err := read()
		if err != nil {
			return false, err
		}
		if len(want) < len(subjects) || len(want) < queued {
			t.Fatalf("%s, more left than Dana sent: Sent holds %q and the queue %d, want %q", when, subjects, queued, want)
		}
		if !slices.Equal(subjects, want) || queued != len(want) {
			return false, fmt.Errorf("Sent holds %q and the queue %d, want %q", subjects, queued, want)
		}
		return true, nil
	})
}

// Waits until the phone itself has read a yes to the request.
func (self *notice12World) awaitYes(ctx context.Context, t testing.TB, approvalId string) {
	t.Helper()
	id, err := sidecar.ParseId(approvalId)
	if err != nil {
		t.Fatal(err)
	}
	userRecoveryWait(ctx, t, "Dana's yes on the phone", func() (bool, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		record, err := self.home.phone.app.Core().Record()
		if err != nil {
			return false, err
		}
		decision, err := record.Approvals().Decision(window, id)
		if err != nil || decision == nil {
			return false, err
		}
		if decision.Decision.GetDecision() != uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE) {
			t.Fatalf("the phone reads another answer: %d", decision.Decision.GetDecision())
		}
		return true, nil
	})
}

// Holds that the press still waits: the app answered nothing.
func (self *notice12World) checkWaits(t testing.TB, when string, letter *notice12Letter) {
	t.Helper()
	select {
	case answer := <-letter.answers:
		t.Fatalf("%s, the press of Send for %q ended: %+v", when, letter.Subject, answer)
	default:
	}
}

// Serves domain at address: with a TLSA record for its certificate when proven, so a sender may trust its TLS.
func addNotice12Mx(t testing.TB, fixture *sidecartest.MxWorld, domain string, address string, proven bool, script *sidecartest.MxScript) *sidecartest.ScriptedMx {
	t.Helper()
	host := "mx." + domain
	mx, err := sidecartest.NewScriptedMx(host, script, nil)
	if err != nil {
		t.Fatal(err)
	}
	records := []*sidecar.SmtpTlsaRecord{}
	if proven {
		records = append(records, sidecartest.MxTlsaFor(mx.Certificate()))
	}
	if err := errors.Join(
		fixture.AddZone(domain, nil),
		fixture.SetMx(domain, &sidecar.SmtpMxHost{Preference: 10, Host: host}),
		fixture.AddMx(host, netip.MustParseAddr(address), mx, records...),
	); err != nil {
		t.Fatal(err)
	}
	return mx
}

// Every message the mail servers took, as "<subject> to <recipients>".
func notice12Delivered(servers ...*sidecartest.ScriptedMx) ([]string, error) {
	keys := []string{}
	for _, mx := range servers {
		for _, transaction := range mx.Transactions() {
			message, err := mail.ReadMessage(bytes.NewReader(transaction.Message))
			if err != nil {
				return nil, err
			}
			if !transaction.Secure {
				return nil, fmt.Errorf("%q came outside TLS", message.Header.Get("Subject"))
			}
			keys = append(keys, message.Header.Get("Subject")+" to "+strings.Join(transaction.Recipients, ", "))
		}
	}
	return keys, nil
}

// The approval screen says when Send takes effect.
// The phone's answer to a list of Dana's sends, as SidecarMailInbox.Sends gives it.
type notice12Sends struct {
	Ok    bool `json:"ok"`
	Sends []*struct {
		SendId  string `json:"send_id"`
		State   string `json:"state"`
		Message *struct {
			Subject string `json:"subject"`
		} `json:"message"`
		Domains []*sdk.SidecarSendDomain `json:"domains"`
	} `json:"sends"`
}

// What a list of sends says of one: its id, where it stands, its copy's subject and what each domain did, by domain.
func notice12SendLine(sendId string, state string, subject string, domains []*sdk.SidecarSendDomain) string {
	outcomes := []string{}
	for _, domain := range domains {
		outcomes = append(outcomes, fmt.Sprintf("%s: %s %d %s", domain.Domain, domain.Outcome, domain.ReplyCode, domain.Copy))
	}
	slices.Sort(outcomes)
	return strings.Join(append([]string{sendId, state, subject}, outcomes...), "\n")
}

// Holds the copies in Sent, on the phone, to letters, newest first: each names its send and says what every domain did
// with it as the send's own result does. The list of what is still open holds those of them that did not all go.
func (self *notice12World) checkSentCopies(ctx context.Context, t testing.TB, when string, letters ...*notice12Letter) {
	t.Helper()
	states := map[notice12Stage]string{
		notice12OnWay: sidecar.MailSendStateOnItsWay, notice12Problem: sidecar.MailSendStateAttention, notice12Sent: sidecar.MailSendStateSent,
	}
	all, open := []string{}, []string{}
	for _, letter := range letters {
		stage := notice12StageOf(letter.domains)
		line := notice12SendLine(letter.sendId, states[stage], letter.Subject, letter.domains)
		all = append(all, line)
		if stage != notice12Sent {
			open = append(open, line)
		}
	}
	for request, want := range map[string][]string{`{}`: all, `{"open":true}`: open} {
		userRecoveryWait(ctx, t, "the phone's list "+request+" of what Dana sent "+when, func() (bool, error) {
			reply, err := self.home.phone.app.GetMail().Inbox().Sends(request)
			if err != nil {
				return false, err
			}
			answer := &notice12Sends{}
			if err := json.Unmarshal([]byte(reply), answer); err != nil {
				return false, err
			}
			lines := []string{}
			for _, send := range answer.Sends {
				if send.Message == nil {
					return false, fmt.Errorf("a send with no copy: %s", reply)
				}
				lines = append(lines, notice12SendLine(send.SendId, send.State, send.Message.Subject, send.Domains))
			}
			if !answer.Ok || !slices.Equal(lines, want) {
				return false, fmt.Errorf("it answers %s, want %q", reply, want)
			}
			for _, line := range lines {
				self.outbox.screens.Showed("phone", "sent folder", line)
			}
			return true, nil
		})
	}
}

// See the file's comment.
func TestE2eUserNotice12(t *testing.T) {
	run := newUserVariantRun(t, "NOTICE-12", "default")
	closing := newCaseClose(t, "NOTICE-12", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const studioDomain, closedDomain, paperDomain = "studio-mail.example", "closed-mail.example", "paper-mail.example"
		fixture, err := sidecartest.NewMxWorld(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer fixture.Wait()
		studio := addNotice12Mx(t, fixture, studioDomain, "192.0.2.90", true, nil)
		refusing := sidecartest.DefaultMxScript()
		refusing.RcptReplies["editor"] = "550 5.1.1 The account has closed"
		closed := addNotice12Mx(t, fixture, closedDomain, "192.0.2.91", true, refusing)
		// it proves nothing about its TLS, so mail does not go there
		paper := addNotice12Mx(t, fixture, paperDomain, "192.0.2.92", false, nil)

		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = append(userMailWorldBlocks(), WorldBlockSmtpedge)
			settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
			settings.SmtpFixtureMx = fixture
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute+30*time.Second)
		defer cancel()

		// Dana writes on her phone and reviews on her tablet. Her laptop, which carries her mail out, sleeps for now.
		home := openNotice11Home(ctx, t, world, space, defaultNotice11HomeSettings())
		defer home.phone.close(t)
		if err := world.VerifyNetwork(ctx, home.team.WorldNetwork, false, nil); err != nil {
			t.Fatal(err)
		}
		books, err := home.laptopMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "dana-books"})
		if err != nil || books == nil || !books.Known {
			t.Fatalf("make Dana's second address: %v", err)
		}
		tablet := openUserSdkPhoneWithApp(ctx, t, space, strings.TrimPrefix(home.team.Owner.Root, "Bearer "), openUserSdkApp, sdk.SidecarComponentEvs)
		defer tablet.close(t)
		userFindAdmitPhone(ctx, t, home.laptop, tablet.app)
		userRecoveryWait(ctx, t, "Dana's second address on her phone", func() (bool, error) {
			return notice12HoldsAddress(home.phone.app, books.Address), nil
		})
		queue, err := home.laptopMail.SmtpMailbox()
		if err != nil {
			t.Fatal(err)
		}
		screens := closing.Screens()
		dana := &notice12World{
			home: home, tablet: tablet, dana: newCasePerson(closing, "dana", nil), outbox: openNotice12Outbox(home.phone.app, screens), queue: queue,
		}
		outbox, address := dana.outbox, home.address
		laptopId, phoneId, tabletId := home.laptop.Sidecar().Identity().SidecarId, home.phone.app.Core().Identity().SidecarId, tablet.app.Core().Identity().SidecarId

		// 1. The home screen has no Outbox until she writes something. A draft is in the app's memory alone, and a send
		// that fails says so there and keeps her words.
		outbox.checkRow(t, "before she writes", 0, notice12Sent)
		plans := outbox.keep(&notice12Letter{
			From: address, To: []string{"stage@" + studioDomain}, Subject: "The rehearsal order", Body: "We open with the lantern scene.",
		})
		outbox.checkRow(t, "with a draft", 1, notice12Draft)
		screens.Says("phone", "outbox", notice12StageWords[notice12Draft], notice12MemoryOnly)
		dana.checkSends(ctx, t, "with a draft")
		// a domain of hers that nobody has verified
		plans.From = "dana@books-by-dana.example"
		outbox.press(plans, true)
		if answer := outbox.awaitAnswer(ctx, t, plans); answer.Ok || plans.stage != notice12NotSent || answer.Code == "" {
			t.Fatalf("a send from an address that is not hers answered %+v", answer)
		}
		outbox.checkRow(t, "after a send that failed", 1, notice12NotSent)
		screens.Says("phone", "outbox", notice12StageWords[notice12NotSent])
		outbox.edit(ctx, t, plans, func(letter *notice12Letter) { letter.From = address })
		dana.checkSends(ctx, t, "after a send that failed")

		// 2. An older app: a press leaves the message waiting, and a yes changes nothing until she presses Send again.
		gate, ungate := gateUserDecPhone(ctx, t, home.phone.app.Core())
		endGate := sync.OnceFunc(ungate)
		defer endGate()
		asked := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%2)))
		outbox.press(plans, false)
		if answer := outbox.awaitAnswer(ctx, t, plans); plans.stage != notice12Waiting {
			t.Fatalf("the older app's Send answered %+v", answer)
		}
		firstRequest := plans.approvalId
		outbox.checkRow(t, "while an older app waits", 1, notice12Waiting)
		screens.Says("phone", "outbox", "After you approve it there, send it again.")
		card := dana.dana.approve(ctx, t, "tablet", tablet.app, dana.card(plans))
		if strings.Contains(card.Text, notice12Consequence) {
			t.Errorf("the tablet says a yes sends a message that it does not send: %s", card.Text)
		}
		dana.awaitYes(ctx, t, firstRequest)
		asked()
		firstId, err := sidecar.ParseId(firstRequest)
		if err != nil {
			t.Fatal(err)
		}
		// each look at the log would be a chance to retry
		for range 5 {
			if err := gate.Inbox().Poll(ctx); err != nil {
				t.Fatalf("read Dana's yes on the phone: %v", err)
			}
		}
		if status, err := gate.Inbox().Status(firstId); err != nil || status.State != sidecar.ApprovalStatusApproved {
			t.Fatalf("the phone holds the yes as %+v, %v", status, err)
		}
		dana.checkSends(ctx, t, "after a yes with no second press")
		if count := outbox.eventCount(func(*notice12Event) bool { return true }); count != 0 {
			t.Errorf("the older app raised %d send events before the second press", count)
		}
		// other words need a yes of their own
		other := outbox.keep(&notice12Letter{From: plans.From, To: plans.To, Subject: plans.Subject, Body: "We open with the storm scene."})
		outbox.press(other, false)
		if answer := outbox.awaitAnswer(ctx, t, other); other.stage != notice12Waiting || other.approvalId == firstRequest {
			t.Fatalf("other words under the first yes answered %+v", answer)
		}
		dana.dana.decline(ctx, t, "tablet", tablet.app, dana.card(other))
		outbox.discard(other)
		dana.checkSends(ctx, t, "after other words")
		outbox.press(plans, false)
		if answer := outbox.awaitAnswer(ctx, t, plans); !answer.Ok {
			t.Fatalf("the second press answered %+v", answer)
		}
		dana.sent = append(dana.sent, plans.Subject)
		outbox.checkRow(t, "after the second press", 1, notice12OnWay)
		dana.checkSends(ctx, t, "after the second press")
		endGate()

		// 3. The app of today: the card says what a yes does, and one yes sends the message, once.
		invite := outbox.keep(&notice12Letter{
			From: address, To: []string{"door@" + studioDomain}, Subject: "Seats for Friday", Body: "Please keep four seats by the aisle.",
		})
		outbox.press(invite, true)
		outbox.awaitRequest(ctx, t, invite)
		outbox.checkRow(t, "while a yes would send", 2, notice12Completing)
		screens.Says("phone", "outbox", notice12Consequence)
		dana.checkSends(ctx, t, "before the yes")
		dana.dana.approve(ctx, t, "tablet", tablet.app, dana.card(invite, notice12Consequence))
		screens.Says("tablet", "approval", append(invite.reads(), notice12Consequence)...)
		if answer := outbox.awaitAnswer(ctx, t, invite); !answer.Ok {
			t.Fatalf("the approved send answered %+v", answer)
		}
		dana.sent = append(dana.sent, invite.Subject)
		outbox.checkRow(t, "after the yes", 2, notice12OnWay)
		dana.checkSends(ctx, t, "after the yes")
		// the yes comes again
		inviteId, err := sdk.ParseId(invite.approvalId)
		if err != nil {
			t.Fatal(err)
		}
		again := make(chan *sdk.SidecarResult, 1)
		decideListedApproval(tablet.app.GetApprovals(), inviteId, sdk.SidecarDecisionApprove, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
			again <- result
		}))
		select {
		case answer := <-again:
			if answer != nil && answer.Ok {
				t.Errorf("the tablet took a second yes to one request: %+v", answer)
			}
		case <-ctx.Done():
			t.Fatalf("the tablet's second yes: %v", ctx.Err())
		}
		for range 3 {
			for _, app := range []*sdk.Sidecar{tablet.app, home.phone.app} {
				record, err := app.Core().Record()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := record.ApprovalNotices().Pass(ctx); err != nil {
					t.Errorf("tell of the yes again: %v", err)
				}
			}
			dana.awaitYes(ctx, t, invite.approvalId)
		}
		if home.phone.app.GetMail().WithdrawApproval(invite.approvalId) {
			t.Error("the app took back a request whose message went")
		}
		dana.checkSends(ctx, t, "after the yes came again")

		// A no sends nothing. It is to somebody new, since her yes to the door stands for what she writes there next
		// (decision 280).
		refused := outbox.keep(&notice12Letter{
			From: address, To: []string{"foyer@" + studioDomain}, Subject: "A second party", Body: "We may bring eight more people.",
		})
		outbox.press(refused, true)
		outbox.awaitRequest(ctx, t, refused)
		dana.dana.decline(ctx, t, "tablet", tablet.app, dana.card(refused, notice12Consequence))
		if answer := outbox.awaitAnswer(ctx, t, refused); answer.Ok || refused.stage != notice12NotSent {
			t.Fatalf("the declined send answered %+v", answer)
		}
		outbox.checkRow(t, "after a no", 3, notice12NotSent)
		dana.checkSends(ctx, t, "after a no")
		outbox.discard(refused)

		// She changes the sender, the recipient or the words of a message that waits. The yes to what stood there
		// before, given late, sends neither.
		oldRequests, changedLetters := []string{}, []*notice12Letter{}
		for _, changed := range []struct {
			what   string
			change func(*notice12Letter)
		}{
			{what: "sender", change: func(letter *notice12Letter) { letter.From = books.Address }},
			{what: "recipient", change: func(letter *notice12Letter) { letter.To = []string{"cellar@" + studioDomain} }},
			{what: "words", change: func(letter *notice12Letter) { letter.Body = "The keys are with the neighbor." }},
		} {
			letter := outbox.keep(&notice12Letter{
				From: address, To: []string{"porter@" + studioDomain}, Subject: "Keys, " + changed.what, Body: "The keys are under the mat.",
			})
			outbox.press(letter, true)
			outbox.awaitRequest(ctx, t, letter)
			before := *letter
			outbox.edit(ctx, t, letter, changed.change)
			outbox.press(letter, true)
			outbox.awaitRequest(ctx, t, letter)
			if letter.approvalId == before.approvalId {
				t.Fatalf("the changed %s went under the request that was there", changed.what)
			}
			dana.dana.approve(ctx, t, "tablet", tablet.app, dana.card(&before, notice12Consequence))
			dana.awaitYes(ctx, t, before.approvalId)
			oldRequests = append(oldRequests, before.approvalId)
			dana.checkSends(ctx, t, "after a yes to the "+changed.what+" before the change")
			dana.checkWaits(t, "after a yes to the "+changed.what+" before the change", letter)
			dana.dana.decline(ctx, t, "tablet", tablet.app, dana.card(letter, notice12Consequence))
			changedLetters = append(changedLetters, letter)
		}
		// by the time the phone has acted on the no to each, it has seen the late yes to what stood there before
		for _, letter := range changedLetters {
			if answer := outbox.awaitAnswer(ctx, t, letter); answer.Ok {
				t.Fatalf("the declined message %q went: %+v", letter.Subject, answer)
			}
			outbox.discard(letter)
		}
		dana.checkSends(ctx, t, "after three changes")

		// She closes the app while a message waits. The app held it alone, so the yes that follows finds nothing to send.
		unsent := outbox.keep(&notice12Letter{
			From: address, To: []string{"porter@" + studioDomain}, Subject: "A spare lamp", Body: "Is the lamp in the hall still free?",
		})
		outbox.press(unsent, true)
		outbox.awaitRequest(ctx, t, unsent)
		if _, err := dana.dana.awaitCard(ctx, tablet.app, dana.card(unsent, notice12Consequence)); err != nil {
			t.Fatalf("the tablet's card of the message that waits: %v", err)
		}
		oldRequests = append(oldRequests, unsent.approvalId)
		for _, request := range append([]string{firstRequest}, oldRequests...) {
			if count := outbox.eventCount(func(event *notice12Event) bool { return event.approvalId == request && event.sendId != "" }); count != 0 {
				t.Errorf("request %s, which sends nothing by itself, raised %d sends", request, count)
			}
		}
		if count := outbox.eventCount(func(event *notice12Event) bool {
			return event.approvalId == invite.approvalId && event.sendId == invite.sendId
		}); count != 1 {
			t.Errorf("one yes raised %d sends", count)
		}
		outbox.sub.Close()
		if err := home.phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the phone's app: %v", err)
		}
		dana.dana.approve(ctx, t, "tablet", tablet.app, dana.card(unsent, notice12Consequence))
		home.phone.app = openUserSdkApp(t, home.phone)
		s12SdkResult(ctx, t, "open the phone's app again", func(callback sdk.SidecarResultCallback) { home.phone.app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, home.phone.app, sidecar.SidecarStateOnline, "")
		awaitUserMailShopSdkMail(t, ctx, home.phone.app.Core())
		outbox = openNotice12Outbox(home.phone.app, screens)
		defer outbox.sub.Close()
		dana.outbox = outbox
		dana.awaitYes(ctx, t, unsent.approvalId)
		outbox.checkRow(t, "after the app closed", 0, notice12Sent)
		dana.checkSends(ctx, t, "after the app closed")
		// what she did send is in her mailbox, so the app that opened again still says where each stands
		onWay := func(domains map[string]*sdk.SidecarSendDomain) bool { return len(domains) == 1 }
		outbox.follow(ctx, t, invite, onWay)
		outbox.follow(ctx, t, plans, onWay)
		dana.checkSentCopies(ctx, t, "after the app closed", invite, plans)

		// One message to three domains. Her laptop wakes and carries everything out, and the Outbox says what each
		// domain did with it.
		programme := outbox.keep(&notice12Letter{
			From: address, To: []string{"stage@" + studioDomain}, Cc: []string{"editor@" + closedDomain}, Bcc: []string{"printer@" + paperDomain},
			Subject: "The printed programme", Body: "The programme goes to print on Thursday.",
		})
		outbox.press(programme, true)
		outbox.awaitRequest(ctx, t, programme)
		dana.dana.approve(ctx, t, "tablet", tablet.app, dana.card(programme, notice12Consequence))
		if answer := outbox.awaitAnswer(ctx, t, programme); !answer.Ok {
			t.Fatalf("the approved programme answered %+v", answer)
		}
		dana.sent = append(dana.sent, programme.Subject)
		outbox.checkRow(t, "with the laptop asleep", 1, notice12OnWay)
		screens.Says("phone", "outbox", notice12StageWords[notice12OnWay])
		dana.checkSends(ctx, t, "with the laptop asleep")
		prover := DefaultWorldMailSenderSettings()
		prover.Sender = func(sender *sidecar.SmtpSenderSettings) {
			sender.RetryFirstTimeout, sender.RetryMaxTimeout, sender.OutboxPollInterval = time.Second, 5*time.Second, time.Second
		}
		carrier, err := world.StartMailSender(ctx, home.laptop, home.laptopMail, prover)
		if err != nil {
			t.Fatalf("wake the laptop: %v", err)
		}
		defer carrier.Stop()
		outbox.follow(ctx, t, programme, func(domains map[string]*sdk.SidecarSendDomain) bool {
			return len(domains) == 3 && notice12StageOf(programme.domains) == notice12Problem &&
				!slices.ContainsFunc(programme.domains, func(domain *sdk.SidecarSendDomain) bool {
					return domain.Outcome == sdk.SidecarSendOutcomeQueued || domain.Outcome == sdk.SidecarSendOutcomeDeferred
				})
		})
		for _, domain := range programme.domains {
			want, code := map[string]string{
				studioDomain: sdk.SidecarSendOutcomeSent, closedDomain: sdk.SidecarSendOutcomeRefused, paperDomain: sdk.SidecarSendOutcomeTlsRefused,
			}[domain.Domain], map[string]int32{closedDomain: 550}[domain.Domain]
			if domain.Outcome != want || domain.ReplyCode != code || (want != sdk.SidecarSendOutcomeSent && domain.Copy == "") {
				t.Errorf("the programme at %s: %+v, want %s %d", domain.Domain, domain, want, code)
			}
		}
		outbox.checkRow(t, "after two domains took nothing", 1, notice12Problem)
		screens.Says("phone", "outbox", notice12StageWords[notice12Problem])
		gone := func(domains map[string]*sdk.SidecarSendDomain) bool {
			return len(domains) == 1 && domains[studioDomain] != nil && domains[studioDomain].Outcome == sdk.SidecarSendOutcomeSent
		}
		outbox.follow(ctx, t, invite, gone)
		outbox.follow(ctx, t, plans, gone)
		dana.checkSentCopies(ctx, t, "after the laptop woke", programme, invite, plans)
		screens.Says("phone", "sent folder", programme.Subject, closedDomain+": "+sdk.SidecarSendOutcomeRefused, paperDomain+": "+sdk.SidecarSendOutcomeTlsRefused)
		outbox.discard(programme)
		outbox.checkRow(t, "after she is done with it", 0, notice12Sent)

		// every message she sent reached the studio once, and nothing else reached anyone
		wantDelivered := []string{
			plans.Subject + " to <stage@" + studioDomain + ">", invite.Subject + " to <door@" + studioDomain + ">",
			programme.Subject + " to <stage@" + studioDomain + ">",
		}
		userRecoveryWait(ctx, t, "Dana's mail at the studio", func() (bool, error) {
			delivered, err := notice12Delivered(studio, closed, paper)
			if err != nil {
				return false, err
			}
			if len(wantDelivered) < len(delivered) {
				t.Fatalf("the mail servers took %q", delivered)
			}
			return len(delivered) == len(wantDelivered), fmt.Errorf("the mail servers took %q", delivered)
		})
		requireUserMail4NoEnvelope(t, paper.Events())
		const delivery = "message at a mail server"
		for _, key := range wantDelivered {
			closing.Effects().Did(delivery, key)
		}
		closing.Effects().Read(delivery, func(context.Context) ([]string, error) { return notice12Delivered(studio, closed, paper) })

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "message", invite.Body)
		closing.Plant(capture, "subject", programme.Subject)
		closing.Plant(capture, "changed message", "The keys are with the neighbor.")
		closing.Plant(capture, "unsent message", unsent.Body)
		// each message goes out once and leaves its copy in Sent
		sentByteCount := int64(len(plans.Body) + len(invite.Body) + len(programme.Body))
		closing.expect(&caseNetwork{
			network: home.team.T3Network, client: home.laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{laptopId: "laptop", phoneId: "phone", tabletId: "tablet"},
			draws:       map[string]int64{sidecar.QuotaMeterSmtp: sentByteCount, sidecar.QuotaMeterEvs: sentByteCount},
			statements: []string{
				"repo_create(directory) by laptop", "repo_create(mailcfg) by laptop", "repo_create(mailbox) by laptop",
				"sidecar_admit by laptop", "sidecar_admit by laptop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
