//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-4 (QD-1727, QD-1753, QD-1765, QD-1768, QD-1819): Ana names one of her inboxes on her phone and her laptop follows
// it, where neither Ben, on her team, nor a server can read it. Her Unsubscribe sends one fixed request, through her
// network's exit, and only where the list signed both of its fields. Marking spam tells nobody. Report spam is a tap of
// its own, and tells URnetwork's spam controls the headers of a message URnetwork carried, once she has read the notice.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

// One request the list's server took.
type userDecListRequest struct {
	method string
	target string
	header http.Header
	form   map[string][]string
	files  int
}

// The mailing list's own server, reached only through exits this fake hands out: each session is another provider's,
// resolves every name to a documentation address standing for a public one, and dials the list alone.
type userDecExit struct {
	list *httptest.Server

	stateLock sync.Mutex
	sessions  int
	dials     []string
	requests  []*userDecListRequest
}

// Stands up the list's server, and gives the app an exit that reaches it and nothing else.
func openUserDecExit(t testing.TB, app *sdk.Sidecar) *userDecExit {
	t.Helper()
	self := &userDecExit{}
	self.list = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		taken := &userDecListRequest{method: request.Method, target: "https://" + request.Host + request.URL.RequestURI(), header: request.Header.Clone()}
		if err := request.ParseMultipartForm(4096); err == nil {
			taken.form, taken.files = request.MultipartForm.Value, len(request.MultipartForm.File)
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.requests = append(self.requests, taken)
		}()
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(self.list.Close)
	roots := x509.NewCertPool()
	roots.AddCert(self.list.Certificate())
	if err := sidecar.InstallWebFetchOutsideForTest(app.Core(), roots, func(context.Context) (sidecar.FetchSession, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.sessions++
		return &userDecExitSession{exit: self, id: sidecar.NewId()}, nil
	}); err != nil {
		t.Fatalf("put the list's server outside Ana's phone: %v", err)
	}
	return self
}

// How much left the phone: exits taken, connections made and requests answered.
func (self *userDecExit) used() (sessions int, dials int, requests []*userDecListRequest) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.sessions, len(self.dials), slices.Clone(self.requests)
}

// One way out of the exit, by its id.
type userDecExitSession struct {
	exit *userDecExit
	id   sidecar.Id
}

// The provider this session leaves by.
func (self *userDecExitSession) Exit() (sidecar.Id, string) { return self.id, "US" }

// See sidecar.FetchSession.
func (self *userDecExitSession) Resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("192.0.2.80")}, nil
}

// See sidecar.FetchSession.
func (self *userDecExitSession) DialPinned(ctx context.Context, host string, port uint16, addrs []netip.Addr) (net.Conn, error) {
	func() {
		self.exit.stateLock.Lock()
		defer self.exit.stateLock.Unlock()
		self.exit.dials = append(self.exit.dials, host)
	}()
	return (&net.Dialer{}).DialContext(ctx, "tcp", self.exit.list.Listener.Addr().String())
}

// See sidecar.FetchSession.
func (self *userDecExitSession) Close() error { return nil }

// What the app's inbox answers to one call.
type userDecInbox struct {
	Ok       bool                        `json:"ok"`
	Code     string                      `json:"code"`
	Message  string                      `json:"message"`
	Messages []*sidecar.MailInboxMessage `json:"messages"`

	Unsubscribe *struct {
		State      string `json:"state"`
		Status     int    `json:"status"`
		ApprovalId string `json:"approval_id"`
	} `json:"unsubscribe"`
}

// Reads what the inbox answered. A refusal is an answer too.
func readUserDecInbox(t testing.TB, what string, answer string, err error) *userDecInbox {
	t.Helper()
	decoded := &userDecInbox{}
	if err != nil || json.Unmarshal([]byte(answer), decoded) != nil {
		t.Fatalf("%s was answered %q: %v", what, answer, err)
	}
	return decoded
}

// Waits until folder on the phone holds the message whose subject is subject.
func awaitUserDecMessage(ctx context.Context, t testing.TB, app *sdk.Sidecar, folder string, subject string) *sidecar.MailInboxMessage {
	t.Helper()
	var found *sidecar.MailInboxMessage
	userRecoveryWait(ctx, t, "the phone's message "+subject, func() (bool, error) {
		answer, err := app.GetMail().Inbox().List(`{"folder":"` + folder + `","limit":50}`)
		page := readUserDecInbox(t, "the phone's "+folder, answer, err)
		if !page.Ok {
			return false, nil
		}
		index := slices.IndexFunc(page.Messages, func(message *sidecar.MailInboxMessage) bool { return message.Subject == subject })
		if index < 0 {
			return false, nil
		}
		found = page.Messages[index]
		return true, nil
	})
	return found
}

// The preferences the app's Burner shows for one of its person's own addresses.
func readUserDecInboxSettings(t testing.TB, app *sdk.Sidecar, address string) *sidecar.MailInboxPreference {
	t.Helper()
	answer, err := app.GetMail().Book().State()
	state := &struct {
		Addresses []*struct {
			Address string `json:"address"`
			*sidecar.MailInboxPreference
		} `json:"addresses"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), state) != nil {
		t.Fatalf("the phone's addresses were answered %q: %v", answer, err)
	}
	for _, each := range state.Addresses {
		if each.Address == address {
			return each.MailInboxPreference
		}
	}
	return nil
}

// Puts the approval gate on a phone as ur daemon does on a computer, until the answer is called. No app installs one,
// and a phone without one refuses every outward action (I-8) but those with a gate of their own call (QD-2025): a send,
// a personal address and an Unsubscribe. A report of spam has none.
func gateUserDecPhone(ctx context.Context, t testing.TB, core *sidecar.Sidecar) (*sidecar.ApprovalGate, func()) {
	t.Helper()
	follower := core.ConfigFollower()
	if follower == nil || follower.Client() == nil || follower.AclEngine() == nil {
		t.Fatal("the phone follows no configuration to gate its actions by")
	}
	client := follower.Client()
	gate, remove, err := core.InstallApprovalGateIfAbsent(&sidecar.ApprovalGateSources{
		Grants: follower.AclEngine(),
		States: func() (sidecar.ApprovalStates, error) { return follower.ApprovalStates(client) },
	})
	if err != nil || gate == nil {
		t.Fatalf("install the phone's approval gate: %v", err)
	}
	if _, err := gate.Reconcile(ctx); err != nil {
		remove()
		t.Fatalf("reconcile the phone's approval gate: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() { gate.Inbox().Run(runCtx) })
	return gate, func() {
		cancel()
		running.Wait()
		remove()
	}
}

// An Unsubscribe its person taps in the app, whose approval sends it (SidecarMail.UnsubscribeOnApproval).
type userDecUnsubscribe struct {
	approvals chan string
	answers   <-chan connect.ApiCallbackResult[*sdk.SidecarResult]
}

// See sdk.SidecarMailApprovalListener.
func (self *userDecUnsubscribe) OnMailApproval(approvalId string) {
	self.approvals <- approvalId
}

// Taps Unsubscribe on the message id names, as the app does.
func tapUserDecUnsubscribe(ctx context.Context, app *sdk.Sidecar, id string) *userDecUnsubscribe {
	callback, answers := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	tap := &userDecUnsubscribe{approvals: make(chan string, 1), answers: answers}
	app.GetMail().UnsubscribeOnApproval(id, tap, callback)
	return tap
}

// The request the tap asked its person to approve. The tap must not end first.
func (self *userDecUnsubscribe) request(ctx context.Context, t testing.TB, what string) string {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	select {
	case approvalId := <-self.approvals:
		return approvalId
	case answer := <-self.answers:
		t.Fatalf("%s ended with no request: %+v, %v", what, answer.Result, answer.Error)
	case <-wait.Done():
		t.Fatalf("%s asked for no approval: %v", what, wait.Err())
	}
	return ""
}

// What the tap came to, with no request left unread.
func (self *userDecUnsubscribe) answer(ctx context.Context, t testing.TB, what string) *sdk.SidecarResult {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	select {
	case answer := <-self.answers:
		if answer.Error != nil || answer.Result == nil {
			t.Fatalf("%s was answered %+v, %v", what, answer.Result, answer.Error)
		}
		select {
		case approvalId := <-self.approvals:
			t.Errorf("%s asked for the approval %s", what, approvalId)
		default:
		}
		return answer.Result
	case <-wait.Done():
		t.Fatalf("%s was never answered: %v", what, wait.Err())
	}
	return nil
}

// Every request to one of api's report routes, of abuse or of mail.
type userDecReports struct {
	stateLock sync.Mutex
	taken     []string
}

// Notes a request to a report route, and lets every one through.
func (self *userDecReports) hook(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	if path := request.URL.Path; strings.HasPrefix(path, "/abuse/") || strings.Contains(path, "report") || strings.Contains(path, "spam") {
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.taken = append(self.taken, request.Method+" "+path)
		}()
	}
	return serve()
}

// What was noted so far.
func (self *userDecReports) all() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.taken)
}

// DEC-4.
func TestE2eUserDec4(t *testing.T) {
	qualification := qualifyUserReview(t, "DEC-4", 2)
	closing := newCaseClose(t, "DEC-4", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = userMailWorldBlocks()
			settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		sender, mailSettings := world.dnssec.sender, DefaultWorldMailSettings()

		// Ana's team: her laptop, which receives its mail, her phone, and Ben's laptop.
		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "studio-team", 1, []string{"mail"}
		settings.Grants = defaultWorldSmokeMailSettings().AclGrants
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("open Ana's team: %v", err)
		}
		if err := worldAgeNetwork(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		laptop := team.Owner.Devices()[0]
		// the team's configuration is saved more than once on the way
		hearUserNetLog(ctx, t, closing, laptop.Follower().Client())
		enableMail := func(device *sidecart3.T3Device, receive bool) *sidecar.MailClient {
			t.Helper()
			if _, err := world.InstallDeviceGate(ctx, device, sidecar.SidecarActionAliasCreate); err != nil {
				t.Fatalf("%s's gate: %v", device.Name, err)
			}
			mail, err := world.StartMail(ctx, device, receive, mailSettings)
			if err != nil {
				t.Fatalf("start %s's mail: %v", device.Name, err)
			}
			if _, err := world.EnableMail(ctx, device, mail, mailSettings); err != nil {
				t.Fatalf("turn %s's mail on: %v", device.Name, err)
			}
			return mail
		}
		laptopMail := enableMail(laptop, true)
		alias, err := laptopMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "ana"})
		if err != nil || alias == nil || !alias.Known {
			t.Fatalf("make Ana's address: %v", err)
		}
		address := alias.Address
		if _, err := world.AwaitMailReceiver(ctx, laptop, laptopMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		person, err := world.NewPerson(ctx, "ben")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, laptop, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatalf("invite Ben: %v", err)
		}
		ben, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatalf("Ben accepts: %v", err)
		}
		if _, err := team.AdmitMember(ctx, laptop, ben); err != nil {
			t.Fatal(err)
		}
		if _, err := team.AddMemberDevices(ctx, ben, invite, 1); err != nil {
			t.Fatal(err)
		}
		benLaptop := ben.Devices()[0]
		enableMail(benLaptop, false)
		hearUserNetLog(ctx, t, closing, laptop.Follower().Client())
		// the phone answers its own request, so it asks for her face or fingerprint
		face := newUserHumanAuthenticator(t)
		phone := openUserSdkPhoneWithApp(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			phone.presence = face
			return openUserSdkApp(t, phone)
		}, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		awaitUserMailShopSdkMail(t, ctx, phone.app.Core())
		(&userHumanWorld{phone: phone, owner: laptop, person: face}).registerPresence(ctx, t)
		ana := newCasePerson(closing, "ana", nil)

		hearUserNetLog(ctx, t, closing, laptop.Follower().Client())
		// 1. She names her inbox and quiets it on the phone, and the laptop has it. The laptop's change comes back.
		const inboxName = "Workshop desk, second floor"
		// evs takes the phone's settings and the phone hears nothing: they are in the mailbox once, under the laptop's own
		set := qualification.disturb(t, world, mergeLostPushBy(phone.app.Core().Identity().ClientId))
		answer, err := phone.app.GetMail().Book().SetInboxSettings(`{"address":"` + address + `","display_name":"` + inboxName + `","in_all_inboxes":false,"notify":false}`)
		if changed := readUserDecInbox(t, "the inbox's settings", answer, err); !changed.Ok {
			t.Fatalf("the phone did not change the inbox: %s %s", changed.Code, changed.Message)
		}
		userRecoveryWait(ctx, t, "the inbox's settings on the laptop", func() (bool, error) {
			settings, err := laptopMail.InboxSettings(ctx)
			if err != nil {
				return false, err
			}
			inbox := settings[address]
			return inbox != nil && inbox.DisplayName == inboxName && !inbox.InAllInboxes && !inbox.Notify, nil
		})
		set()
		loud := true
		if err := laptopMail.SetInboxSettings(ctx, &sidecar.MailInboxPreferenceUpdate{Address: address, Notify: &loud}); err != nil {
			t.Fatalf("turn the inbox's notifications on, on the laptop: %v", err)
		}
		ana.sees(ctx, t, "phone", "inbox settings", func() (string, error) {
			inbox := readUserDecInboxSettings(t, phone.app, address)
			if inbox == nil {
				return "", nil
			}
			return fmt.Sprintf("%s, all inboxes %t, notify %t", inbox.DisplayName, inbox.InAllInboxes, inbox.Notify), nil
		}, inboxName+", all inboxes false, notify true")

		const newsSubject, newsBody = "The reading room's autumn list", "Nine new books are on the shelf."
		domain := address[strings.LastIndex(address, "@")+1:]
		key, err := laptop.Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spki := key.SpkiSha256()
		dns, err := world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
		if err != nil {
			t.Fatal(err)
		}
		deliver := func(local string, subject string, message []byte) *sidecar.MailInboxMessage {
			t.Helper()
			source := *mailSettings
			source.SenderAddress, source.SenderHelo = sender.Source(worldSenderAligned), sender.settings.MtaHost
			deliverOfflineMailBeforeDataRetries(t, ctx, world, &WorldMailDelivery{
				Dns: dns, From: sender.Address(local), To: []string{address}, Message: message,
			}, &source)
			if _, err := world.AwaitMailMessage(ctx, laptop, laptopMail, subject, nil, mailSettings); err != nil {
				t.Fatal(err)
			}
			return awaitUserDecMessage(ctx, t, phone.app, "inbox", subject)
		}
		// Ben is on the team and has a mailbox of his own there. Ana's is not one he can read, its settings with it.
		mailboxId, ok := worldMemberMailboxId(laptop)
		if !ok {
			t.Fatal("Ana's laptop has no mailbox")
		}
		if worldEvsAccess(benLaptop, mailboxId).Rights.Has(sidecar.AclEvsRead) {
			t.Error("Ben's laptop holds a right to read Ana's mailbox")
		}
		benEvs, err := benLaptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		var read bytes.Buffer
		if _, err := benEvs.Repo(mailboxId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: sidecar.MailInboxPreferencesPath, Fresh: true}, &read); err == nil || read.Len() != 0 {
			t.Errorf("Ben's laptop read %d bytes of Ana's inbox settings: %v", read.Len(), err)
		}

		hearUserNetLog(ctx, t, closing, laptop.Follower().Client())
		// 2. Each list's fields as its sender signed them, or did not. None of these taps leaves the phone.
		exit := openUserDecExit(t, phone.app)
		const listHost = "https://example.com"
		list := func(local string, subject string, listUrl string, covered ...string) []byte {
			t.Helper()
			return mailTriageSign(t, ctx, sender, local, address, subject, local+"-"+fmt.Sprint(len(subject)), []string{
				"Content-Type: text/plain; charset=utf-8", "List-Id: <" + local + "." + sender.Domain() + ">",
				"List-Unsubscribe: <" + listUrl + ">", "List-Unsubscribe-Post: List-Unsubscribe=One-Click",
			}, covered, newsBody)
		}
		both := []string{"List-Unsubscribe", "List-Unsubscribe-Post"}
		unsigned := list("chess", "The chess club meets on Monday", listHost+"/chess/ana", both...)
		// the signature's field runs to the message's own first one
		unsigned = unsigned[bytes.Index(unsigned, []byte("\r\nFrom: "))+2:]
		moved := bytes.Replace(list("choir", "The choir's winter dates", listHost+"/choir/ana", both...),
			[]byte(listHost+"/choir/ana"), []byte(listHost+"/other/ana"), 1)
		firstNews := deliver("news", newsSubject, list("news", newsSubject, listHost+"/news/first", both...))
		// a list is offered its Unsubscribe once it has written three times, and only on its latest message
		const secondSubject, latestSubject = newsSubject + ", again", newsSubject + ", corrected"
		deliver("news", secondSubject, list("news", secondSubject, listHost+"/news/first", both...))
		latestNews := deliver("news", latestSubject, list("news", latestSubject, listHost+"/news/latest", both...))
		for _, tap := range []struct {
			name    string
			message *sidecar.MailInboxMessage
			code    string
		}{
			{name: "a list that signed nothing", message: deliver("chess", "The chess club meets on Monday", unsigned), code: "MAIL_UNSUBSCRIBE_SIGNATURE"},
			{name: "a destination its signature leaves out", message: deliver("garden", "Seeds for the spring",
				list("garden", "Seeds for the spring", listHost+"/garden/ana", "List-Unsubscribe-Post")), code: "MAIL_UNSUBSCRIBE_SIGNATURE"},
			{name: "a one-click field its signature leaves out", message: deliver("allotment", "The plots are dug",
				list("allotment", "The plots are dug", listHost+"/allotment/ana", "List-Unsubscribe")), code: "MAIL_UNSUBSCRIBE_SIGNATURE"},
			{name: "a destination changed after it was signed", message: deliver("choir", "The choir's winter dates", moved), code: "MAIL_UNSUBSCRIBE_SIGNATURE"},
			{name: "a destination the list has since changed", message: firstNews, code: "MAIL_UNSUBSCRIBE_TARGET"},
		} {
			refused := tapUserDecUnsubscribe(ctx, phone.app, tap.message.Id).answer(ctx, t, "Unsubscribe on "+tap.name)
			if refused.Ok || refused.Code != tap.code || refused.Value != "" {
				t.Errorf("Unsubscribe on %s answered %+v, not %s", tap.name, refused, tap.code)
			}
		}
		if pending := phone.app.GetApprovals().GetPending(); pending != nil && pending.Len() != 0 {
			t.Errorf("a refused Unsubscribe left %d requests for Ana", pending.Len())
		}
		// the phone has no gate for anything else: the call that would come back for its approval is refused
		answer, err = phone.app.GetMail().Inbox().Unsubscribe(latestNews.Id)
		if refused := readUserDecInbox(t, "an Unsubscribe that waits for nobody", answer, err); refused.Ok || refused.Code == "" {
			t.Errorf("an Unsubscribe that waits for nobody answered %s", answer)
		}
		if pending := phone.app.GetApprovals().GetPending(); pending != nil && pending.Len() != 0 {
			t.Errorf("an Unsubscribe that waits for nobody left %d requests for Ana", pending.Len())
		}
		tapped := tapUserDecUnsubscribe(ctx, phone.app, latestNews.Id)
		approvalId := tapped.request(ctx, t, "the signed list's Unsubscribe")
		if sessions, dials, requests := exit.used(); sessions != 0 || dials != 0 || len(requests) != 0 {
			t.Fatalf("before Ana approved anything the phone took %d exits, %d connections and %d requests", sessions, dials, len(requests))
		}
		enrolledAsks := face.askedCount()
		// evs takes her yes and the phone hears nothing of it: it is one yes, and it sends one request
		decided := qualification.disturb(t, world, mergeLostPushBy(phone.app.Core().Identity().ClientId))
		card := ana.approve(ctx, t, "phone", phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindRequest, Action: "mail_unsubscribe", Reads: []string{listHost + "/news/latest", "Approving sends this request."},
		})
		if card.ApprovalId.String() != approvalId {
			t.Errorf("Ana approved %s, not the request %s her tap made", card.ApprovalId, approvalId)
		}
		if face.askedCount() <= enrolledAsks {
			t.Error("the Unsubscribe was approved without asking for Ana's face or fingerprint")
		}
		// Her yes sends it, with no second tap.
		if sent := tapped.answer(ctx, t, "the approved Unsubscribe"); !sent.Ok || sent.Value != sidecar.MailUnsubscribeStateSent {
			t.Fatalf("the approved Unsubscribe answered %+v", sent)
		}
		decided()
		_, dials, requests := exit.used()
		if dials != 1 || len(requests) != 1 {
			t.Fatalf("the approved Unsubscribe made %d connections and %d requests", dials, len(requests))
		}
		request := requests[0]
		if request.method != http.MethodPost || request.target != listHost+"/news/latest" || request.files != 0 || len(request.form) != 1 ||
			!slices.Equal(request.form["List-Unsubscribe"], []string{"One-Click"}) {
			t.Errorf("the list was sent %s %s with the form %v", request.method, request.target, request.form)
		}
		for name, values := range request.header {
			if slices.Contains([]string{"Cookie", "Authorization", "Referer", "Origin", "From"}, name) || strings.Contains(strings.Join(values, " "), address) {
				t.Errorf("the list was told more than the fixed value: its %s field", name)
			}
		}
		// one approval sends one request: the same tap again says that it went, and asks and sends nothing
		if again := tapUserDecUnsubscribe(ctx, phone.app, latestNews.Id).answer(ctx, t, "the same tap after the request"); !again.Ok || again.Value != sidecar.MailUnsubscribeStateSent {
			t.Errorf("the same tap after the request answered %+v", again)
		}
		if _, dials, requests := exit.used(); dials != 1 || len(requests) != 1 {
			t.Errorf("one approval made %d connections and %d requests", dials, len(requests))
		}

		// 3. She marks a message as spam. It moves on her devices, and nobody is told: not URnetwork and not the sender.
		reports := &userDecReports{}
		world.T3().Api().SetApiHook(reports.hook)
		defer world.T3().Api().SetApiHook(nil)
		cases, received := userDecAbuseCaseCount(ctx), len(sender.Mx().Transactions())
		answer, err = phone.app.GetMail().Inbox().Flag(`{"ids":["` + firstNews.Id + `"],"verdict":"spam"}`)
		if flagged := readUserDecInbox(t, "marking a message as spam", answer, err); !flagged.Ok {
			t.Fatalf("the phone did not mark the message as spam: %s %s", flagged.Code, flagged.Message)
		}
		if marked := awaitUserDecMessage(ctx, t, phone.app, "spam", newsSubject); !marked.Spam || marked.Verdict != "spam" || marked.Id != firstNews.Id {
			t.Errorf("the phone's Spam holds %+v", marked)
		}
		userRecoveryWait(ctx, t, "the spam on the laptop", func() (bool, error) {
			page, err := laptopMail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderSpam, Limit: 10})
			return err == nil && len(page.Entries) == 1, err
		})
		if _, dials, requests := exit.used(); dials != 1 || len(requests) != 1 {
			t.Errorf("the spam mark made %d connections and %d requests", dials-1, len(requests)-1)
		}
		if taken := reports.all(); len(taken) != 0 {
			t.Errorf("the spam mark was reported: %v", taken)
		}
		if after := userDecAbuseCaseCount(ctx); after != cases {
			t.Errorf("the spam mark opened %d cases", after-cases)
		}
		if after := len(sender.Mx().Transactions()); after != received {
			t.Errorf("the spam mark sent the sender's domain %d messages", after-received)
		}
		// A model has the mail tools of DESIGN 16.5 and no other: her inboxes' settings, both taps and the spam mark
		// stay a person's until the mail tools' own design. An agent_ tool is about agents' messages to each other.
		designed := []string{"mail_list", "mail_read", "mail_send", "mail_aliases", "mail_alias_create", "mail_alias_delete"}
		harness, err := phone.app.Core().Harness()
		if err != nil {
			t.Fatalf("open the phone's own model tools: %v", err)
		}
		for _, name := range harness.Tools().Names(sidecar.HarnessProfileLocal) {
			if slices.Contains(designed, name) || strings.HasPrefix(name, "agent_") {
				continue
			}
			for _, word := range []string{"mail", "inbox", "spam", "unsubscribe"} {
				if strings.Contains(name, word) {
					t.Errorf("a model has the tool %s", name)
				}
			}
		}

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "inbox name", inboxName)
		closing.Plant(capture, "newsletter", newsBody)
		closing.Screens().Reads("phone", "newsletter", func(ctx context.Context) (string, error) {
			return phone.app.GetMail().Inbox().Read(latestNews.Id)
		})
		closing.Screens().Says("phone", "newsletter", newsBody)
		closing.Plant(capture, "unsubscribe address", "/news/latest")
		core := phone.app.Core()
		closing.expect(&caseNetwork{
			network: team.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				laptop.Sidecar().Identity().SidecarId: "Ana's laptop", core.Identity().SidecarId: "Ana's phone", benLaptop.Sidecar().Identity().SidecarId: "Ben's laptop",
			},
			files: []*caseRepoFile{{
				repo: core.EvsClient().Repo(mailboxId), path: sidecar.MailInboxPreferencesPath,
				versions: []*caseFileWrite{{deviceName: "Ana's phone", byteCount: 1}, {deviceName: "Ana's laptop", byteCount: 1}},
			}},
			draws: map[string]int64{sidecar.QuotaMeterMx: int64(7 * len(newsBody)), sidecar.QuotaMeterEvs: int64(7 * len(newsBody))},
			// a member's vault, which the close takes on its own, is in no line
			statements: []string{
				"repo_create(directory) by Ana's laptop",
				"repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"repo_create(mailbox) by Ben's laptop", "sidecar_admit by Ana's laptop",
				"key_register by Ana's phone",
			},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// One request to a report route, as api took it.
type userDecReportRequest struct {
	route string
	body  []byte
}

// Keeps every request that tells api something of abuse whole, and passes it on. A GET asks for a network's own standing
// or cases, as its devices do before they send.
type userDecReportBodies struct {
	stateLock sync.Mutex
	taken     []*userDecReportRequest
}

// Keeps a report whole, puts its body back and lets it through.
func (self *userDecReportBodies) hook(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	if request.Method != http.MethodGet && strings.HasPrefix(request.URL.Path, "/abuse/") {
		taken := &userDecReportRequest{route: request.Method + " " + request.URL.Path}
		if request.Body != nil {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				return nil, err
			}
			taken.body, request.Body = body, io.NopCloser(bytes.NewReader(body))
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.taken = append(self.taken, taken)
		}()
	}
	return serve()
}

// The reports kept so far.
func (self *userDecReportBodies) all() []*userDecReportRequest {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.taken)
}

// Sends a plain message from one network's address to another's, through the edge that carries hosted mail, and waits
// until the other's receiver took it.
func sendUserDecMail(ctx context.Context, t testing.TB, mail *life2ReportWorld, from *mailNetwork, to *mailNetwork, subject string, body string) {
	t.Helper()
	queued, err := mailSend(ctx, from.ReaderMail, &sidecar.MailSendArgs{
		From: from.Addresses[0], To: []string{to.Addresses[0]}, Subject: subject, Text: body,
	}, mail.settings.Mail.Mail)
	if err != nil || queued == nil || len(queued.EffectKey) == 0 {
		t.Fatalf("send %q: %v", subject, err)
	}
	from.WakeProver()
	if _, err := mail.world.AwaitMailSendResult(ctx, from.Prover(), from.ReaderMail, queued.SendId, func(result *sidecar.SmtpSendResult) bool {
		return len(result.Domains) == 1 && result.Domains[0].Outcome == sidecar.SmtpOutcomeSent
	}, mail.settings.Mail.Mail); err != nil {
		t.Fatalf("Ana's receiver did not take %q: %v", subject, err)
	}
}

// The rows of table as JSON, one text a row.
func userDecRows(ctx context.Context, table string) (rows []string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT row_to_json(kept)::text FROM `+table+` kept`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row string
				server.Raise(result.Scan(&row))
				rows = append(rows, row)
			}
		})
	})
	return
}

// DEC-4's step 3 with the report route: another network writes to Ana through URnetwork, and she taps Report spam. She
// reads the notice before anything leaves. Then URnetwork gets the message's headers and nothing else, once, however
// often and on whichever device she taps, and keeps the sending network, its join keys and reporter class burner. A
// message that never passed through URnetwork, and one she reports with the switch off, reach nobody.
func TestE2eUserDec4SpamReport(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "DEC-4", "default")
	closing := newCaseClose(t, "DEC-4", nil)
	closing.leaveOut("the case counts each report's requests, cases and complaints itself", sidecartest.CaseCheckOnce)
	closing.leaveOut("a report buys nothing and is charged nothing", sidecartest.CaseCheckMoney)
	closing.leaveOut("a report signs nothing into Ana's log: its record is the case, whose row the test reads whole", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		mail := newLife2ReportWorld(t, closing.join)
		ctx, world := mail.ctx, mail.world
		spammer, ana := mail.networks[0], mail.networks[1]
		phone := openUserSdkPhone(ctx, t, mail.space, ana.NetworkId, ana.OwnerUserId, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		userVariantCleanup(t, func() { phone.close(t) })
		userFindAdmitPhone(ctx, t, ana.Owner(), phone.app)
		awaitUserMailShopSdkMail(t, ctx, phone.app.Core())
		inbox := phone.app.GetMail().Inbox()
		reports := &userDecReportBodies{}
		world.T3().Api().SetApiHook(reports.hook)
		userVariantCleanup(t, func() { world.T3().Api().SetApiHook(nil) })

		type spamReport struct {
			Ok     bool                          `json:"ok"`
			Code   string                        `json:"code"`
			Report *sidecar.MailSpamReportResult `json:"report"`
		}
		report := func(what string, messageId string, noticeSeen bool) *sidecar.MailSpamReportResult {
			t.Helper()
			answer, err := inbox.ReportSpam(messageId, noticeSeen)
			decoded := &spamReport{}
			if err != nil || json.Unmarshal([]byte(answer), decoded) != nil || !decoded.Ok || decoded.Report == nil {
				t.Fatalf("%s was answered %q: %v", what, answer, err)
			}
			return decoded.Report
		}
		requireReports := func(what string, count int) []*userDecReportRequest {
			t.Helper()
			taken := reports.all()
			if len(taken) != count {
				t.Fatalf("%s: api took %d reports, want %d", what, len(taken), count)
			}
			if cases := len(userDecRows(ctx, "abuse_case")); cases != min(count, 1) {
				t.Fatalf("%s: %d cases, want %d", what, cases, min(count, 1))
			}
			return taken
		}

		const firstSubject, firstBody = "Your parcel waits at the depot", "Pay the small fee today to have it sent on."
		const secondSubject, secondBody = "A prize drawn for you", "Answer this week to claim the prize."
		const outsideSubject, outsideBody = "Cheap ink for every printer", "Our ink costs half of what you pay now."
		capture := world.T3().Net().Capture()
		closing.Plant(capture, "reported message", firstBody)
		sendUserDecMail(ctx, t, mail, spammer, ana, firstSubject, firstBody)
		sendUserDecMail(ctx, t, mail, spammer, ana, secondSubject, secondBody)
		internet := world.dnssec.sender
		source := *mail.settings.Mail.Mail
		source.SenderAddress, source.SenderHelo = internet.Source(worldSenderAligned), internet.settings.MtaHost
		deliverOfflineMailBeforeDataRetries(t, ctx, world, &WorldMailDelivery{
			Dns: ana.MailDns, From: internet.Address("ink"), To: []string{ana.Addresses[0]},
			Message: mailTriageSign(t, ctx, internet, "ink", ana.Addresses[0], outsideSubject, "ink-offer",
				[]string{"Content-Type: text/plain; charset=utf-8"}, nil, outsideBody),
		}, &source)
		first := awaitUserDecMessage(ctx, t, phone.app, "inbox", firstSubject)
		second := awaitUserDecMessage(ctx, t, phone.app, "inbox", secondSubject)
		outside := awaitUserDecMessage(ctx, t, phone.app, "inbox", outsideSubject)
		closing.Screens().Reads("phone", "reported message", func(ctx context.Context) (string, error) {
			return inbox.Read(first.Id)
		})
		closing.Screens().Says("phone", "reported message", firstBody)

		// The first tap answers the notice and sends nothing. The message is her spam all the same.
		if told := report("the first report", first.Id, false); told.Network != sidecar.MailSpamReportStateNotice || told.Notice != sidecar.MailSpamReportNotice || told.Provider != sidecar.MailSpamReportStateOff {
			t.Fatalf("the first report was answered %+v, not the notice", told)
		}
		requireReports("before Ana read the notice", 0)
		awaitUserDecMessage(ctx, t, phone.app, "spam", firstSubject)

		// She read it and taps again.
		life1Cut(t, run, world, WorldBlockEvs)
		if sent := report("the report after the notice", first.Id, true); sent.Network != sidecar.MailSpamReportStateReported || sent.Provider != sidecar.MailSpamReportStateOff {
			t.Fatalf("the report after the notice was answered %+v", sent)
		}
		taken := requireReports("after Ana read the notice", 1)[0]
		fields := map[string][]byte{}
		if err := json.Unmarshal(taken.body, &fields); err != nil || taken.route != "POST /abuse/mail-report" || len(fields) != 1 {
			t.Fatalf("api took %s with %d fields: %v", taken.route, len(fields), err)
		}
		headers := string(fields["headers"])
		if strings.Index(headers, "\r\n\r\n") != len(headers)-4 || !strings.HasPrefix(headers, "Received: ") || !strings.Contains(headers, "\r\nSubject: "+firstSubject+"\r\n") {
			t.Errorf("the report is not one header section with the receiver's own hop first: %d bytes", len(headers))
		}
		if strings.Contains(headers, firstBody) || strings.Contains(strings.ToLower(headers), "authentication-results:") {
			t.Error("the report carries the message's text or its receiver's verdicts")
		}

		// The case names who sent it and how it was joined. Nothing kept says who reported, or what the headers said.
		sends := userDecRows(ctx, "smtp_send")
		cases, complaints := userDecRows(ctx, "abuse_case"), userDecRows(ctx, "smtp_complaint")
		if len(cases) != 1 || len(complaints) != 1 {
			t.Fatalf("the report left %d cases and %d complaints", len(cases), len(complaints))
		}
		kept := &struct {
			NetworkId     string `json:"network_id"`
			ReporterClass string `json:"reporter_class"`
			JoinKind      string `json:"join_kind"`
			JoinKey       string `json:"join_key"`
			Target        string `json:"target"`
		}{}
		if err := json.Unmarshal([]byte(cases[0]), kept); err != nil {
			t.Fatal(err)
		}
		_, messageIdLine, _ := strings.Cut(headers, "\r\nMessage-ID: ")
		messageId, _, _ := strings.Cut(messageIdLine, "\r\n")
		messageId = strings.Trim(messageId, "<>")
		if messageId == "" {
			t.Fatal("the report carries no Message-ID to join by")
		}
		if kept.NetworkId != spammer.NetworkId.String() || kept.Target != spammer.Domain || kept.ReporterClass != string(model.AbuseReporterClassBurner) ||
			kept.JoinKind != string(model.AbuseJoinKindHeaders) || kept.JoinKey != hex.EncodeToString(smtpedgeservice.SmtpMessageIdHash(messageId)) {
			t.Errorf("the case holds %+v", kept)
		}
		for what, secret := range map[string]string{
			"Ana's address": ana.Addresses[0], "Ana's domain": ana.Domain, "Ana's network": ana.NetworkId.String(), "Ana's account": ana.OwnerUserId.String(),
			"Ana's phone": phone.app.Core().Identity().SidecarId.String(), "the sender's address": spammer.Addresses[0], "the subject": firstSubject, "the Message-ID": messageId,
		} {
			for _, row := range append(slices.Clone(cases), complaints...) {
				if strings.Contains(row, secret) {
					t.Errorf("a row the report left holds %s", what)
				}
			}
		}
		if len(sends) == 0 {
			t.Error("the edge kept no send to join")
		}

		// Tapped again, on the phone and on her laptop, the message is reported already.
		if again := report("the same report again", first.Id, true); again.Network != sidecar.MailSpamReportStateReported {
			t.Errorf("the same report again was answered %+v", again)
		}
		ref, err := sidecar.ParseMailMessageRef(first.Id)
		if err != nil {
			t.Fatal(err)
		}
		userRecoveryWait(ctx, t, "the reported message on the laptop", func() (bool, error) {
			page, err := ana.ReaderMail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderSpam, Limit: 10})
			return err == nil && len(page.Entries) == 1, err
		})
		again, err := ana.ReaderMail.ReportSpam(ctx, ref, &sidecar.MailSpamReportArgs{Confirmed: true})
		if err != nil || again.Network != sidecar.MailSpamReportStateReported {
			t.Errorf("the laptop's report of the same message was answered %+v: %v", again, err)
		}
		requireReports("after the message was reported again", 1)

		// Mail from outside is nothing URnetwork carried, and its sender is told nothing.
		received := len(internet.Mx().Transactions())
		if told := report("an outside message's report", outside.Id, true); told.Network != sidecar.MailSpamReportStateNotCarried || told.Provider != sidecar.MailSpamReportStateOff {
			t.Errorf("an outside message's report was answered %+v", told)
		}
		// With the switch off, a message URnetwork did carry stays with her too.
		if answer, err := inbox.SetSpamReportSettings(`{"to_network":false}`); err != nil || !strings.Contains(answer, `"ok":true`) {
			t.Fatalf("turn reporting off: %s, %v", answer, err)
		}
		if told := report("a report with the switch off", second.Id, true); told.Network != sidecar.MailSpamReportStateOff || told.Provider != sidecar.MailSpamReportStateOff {
			t.Errorf("a report with the switch off was answered %+v", told)
		}
		requireReports("after an outside message and one with the switch off", 1)
		if after := len(internet.Mx().Transactions()); after != received {
			t.Errorf("the reports sent the outside sender's domain %d messages", after-received)
		}
		if status := life2Status(ctx, t, world, spammer); len(status.Halts) != 0 {
			t.Errorf("one person's report alone stopped the sender: %+v", status.Halts[0])
		}
		closing.finish(ctx, t)
		run.Complete()
	})
}

// DEC-4's step 3 with her other switch, reports to the sender's provider, off until she turns it on. A shop writes to Ana
// through a sending service. With the switch on, a tap asks her first and sends nothing. Her no keeps it that way. Her yes
// sends the service's abuse@ one report with the whole message from the address it reached, once, however often and on
// whichever device she taps. Mail that only its own sender's domain signed names no provider, and URnetwork is told of
// none of it.
func TestE2eUserDec4ProviderReport(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "DEC-4", "default")
	closing := newCaseClose(t, "DEC-4", nil)
	closing.leaveOut("the case counts each report the provider's server took itself", sidecartest.CaseCheckOnce)
	closing.leaveOut("three short messages in and one out; TIER-3 and MAIL-4 hold mail's draw to its ledger", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads the report whole, and Ana's own card and answer, in the step that made them", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		mail := newLife2ReportWorld(t, closing.join)
		ctx, world, ana := mail.ctx, mail.world, mail.networks[1]
		service := world.dnssec.sender
		const shopDomain = "shop-by-post.example"
		shopSettings := sidecartest.DefaultFakeDnsInternetSettings()
		shopSettings.ResolverNames = append(slices.Clone(shopSettings.ResolverNames), worldDnsDeviceResolver)
		shops, err := sidecartest.NewFakeDnsInternet(shopSettings)
		if err != nil {
			t.Fatal(err)
		}
		userVariantCleanup(t, shops.Close)
		if err := shops.AddDomain(shopDomain, "plainhost", sidecartest.FakeDnsHostZoneSettings{NoConnect: true}); err != nil {
			t.Fatal(err)
		}
		userVariantCleanup(t, func() { world.dnssec.attached.internet.Store(nil) })

		// the phone answers its own request, so it asks for her face or fingerprint
		face := newUserHumanAuthenticator(t)
		phone := openUserSdkPhoneWithApp(ctx, t, mail.space, userMailRoot(ana.WorldNetwork), func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			phone.presence = face
			return openUserSdkApp(t, phone)
		}, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		userVariantCleanup(t, func() { phone.close(t) })
		userFindAdmitPhone(ctx, t, ana.Owner(), phone.app)
		awaitUserMailShopSdkMail(t, ctx, phone.app.Core())
		gate, ungate := gateUserDecPhone(ctx, t, phone.app.Core())
		userVariantCleanup(t, ungate)
		(&userHumanWorld{phone: phone, owner: ana.Owner(), person: face}).registerPresence(ctx, t)
		person := newCasePerson(closing, "ana", nil)
		inbox := phone.app.GetMail().Inbox()
		reports := &userDecReportBodies{}
		world.T3().Api().SetApiHook(reports.hook)
		userVariantCleanup(t, func() { world.T3().Api().SetApiHook(nil) })

		source := *mail.settings.Mail.Mail
		source.SenderAddress, source.SenderHelo = service.Source(worldSenderAligned), service.settings.MtaHost
		deliver := func(from string, subject string, messageId string, body string) (*sidecar.MailInboxMessage, []byte) {
			t.Helper()
			signed, err := service.sign(ctx, worldSenderAligned, service.Address("bounce"),
				worldMailMessageBytesAt(from, ana.Addresses[0], subject, messageId, body, time.Now()))
			if err != nil {
				t.Fatal(err)
			}
			deliverOfflineMailBeforeDataRetries(t, ctx, world, &WorldMailDelivery{
				Dns: ana.MailDns, From: service.Address("bounce"), To: []string{ana.Addresses[0]}, Message: signed,
			}, &source)
			return awaitUserDecMessage(ctx, t, phone.app, "inbox", subject), signed
		}
		const body = "Every lamp in the shop is half price until Sunday."
		capture := world.T3().Net().Capture()
		closing.Plant(capture, "reported message", body)
		// the shop's name is in the DNS while its mail comes in. The platform's own names are not in this internet, and Ana's
		// computer signs no mail until its key's name answers there, so it is gone again before she reports.
		world.dnssec.attached.internet.Store(shops)
		first, original := deliver("lamps@"+shopDomain, "Half price lamps", "lamps-1@"+shopDomain, body)
		second, _ := deliver("lamps@"+shopDomain, "The last lamps", "lamps-2@"+shopDomain, body)
		own, _ := deliver(service.Address("offers"), "Send more mail with us", "offers-1@"+service.Domain(), "Our plans start at one coin a month.")
		world.dnssec.attached.internet.Store(nil)
		closing.Screens().Reads("phone", "reported message", func(ctx context.Context) (string, error) { return inbox.Read(first.Id) })
		closing.Screens().Says("phone", "reported message", body)

		report := func(what string, message *sidecar.MailInboxMessage, provider string) *sidecar.MailSpamReportResult {
			t.Helper()
			answer, err := inbox.ReportSpam(message.Id, true)
			decoded := &struct {
				Ok     bool                          `json:"ok"`
				Report *sidecar.MailSpamReportResult `json:"report"`
			}{}
			if err != nil || json.Unmarshal([]byte(answer), decoded) != nil || !decoded.Ok || decoded.Report == nil {
				t.Fatalf("%s was answered %q: %v", what, answer, err)
			}
			if decoded.Report.Provider != provider || decoded.Report.Network != sidecar.MailSpamReportStateNotCarried {
				t.Fatalf("%s was answered %+v, want the provider's %s", what, decoded.Report, provider)
			}
			return decoded.Report
		}
		// what the service's server took, once the prover host has looked at Ana's outgoing mail
		requireTaken := func(what string, count int) []*sidecartest.MxTransaction {
			t.Helper()
			ana.WakeProver()
			if count != 0 {
				awaitPassiveVaultWithinT3(t, ctx, mail.settings.Mail.Mail.Timeout, what, func(ctx context.Context) (bool, error) {
					ana.WakeProver()
					if count <= len(service.Mx().Transactions()) {
						return true, nil
					}
					// a report her host cannot send ends the wait with its outcome
					sends, err := ana.ReaderMail.ListSends(ctx, &sidecar.MailSendListArgs{Open: true})
					if err != nil {
						return false, ctx.Err()
					}
					for _, send := range sends.Sends {
						if send.State == sidecar.MailSendStateAttention {
							return false, fmt.Errorf("the report did not go: %s", mailDescribeOutcomes(&sidecar.SmtpSendResult{Domains: send.Domains}))
						}
					}
					return false, nil
				})
			}
			taken := service.Mx().Transactions()
			if len(taken) != count {
				t.Fatalf("%s: the provider took %d messages, want %d", what, len(taken), count)
			}
			if told := reports.all(); len(told) != 0 || userDecAbuseCaseCount(ctx) != 0 {
				t.Fatalf("%s: URnetwork was told of a message it did not carry: %d requests", what, len(told))
			}
			return taken
		}
		requireSent := func(what string, count int) {
			t.Helper()
			copies := func() (int, error) {
				page, err := ana.ReaderMail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderSent, Limit: 10})
				if err != nil {
					return 0, err
				}
				return len(page.Entries), nil
			}
			if count != 0 {
				userRecoveryWait(ctx, t, what, func() (bool, error) {
					held, err := copies()
					return count <= held, err
				})
			}
			if held, err := copies(); err != nil || held != count {
				t.Fatalf("%s: Ana's Sent holds %d copies, want %d: %v", what, held, count, err)
			}
		}

		// The switch is off at first, and she has read the notice.
		report("a report with the provider's switch off", second, sidecar.MailSpamReportStateOff)
		if answer, err := inbox.SetSpamReportSettings(`{"to_provider":true}`); err != nil || !strings.Contains(answer, `"ok":true`) {
			t.Fatalf("turn reports to providers on: %s, %v", answer, err)
		}
		if pending := phone.app.GetApprovals().GetPending(); pending != nil && pending.Len() != 0 {
			t.Errorf("before a report to a provider %d requests wait for Ana", pending.Len())
		}

		// A tap asks her. The card names who gets it, and until she answers nothing leaves her devices.
		abuse := service.Address("abuse")
		card := &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "mail_send", Reads: []string{abuse}}
		answered := func(what string, waiting *sidecar.MailSpamReportResult, item *sdk.SidecarApprovalItem) {
			t.Helper()
			if waiting.ApprovalId == nil || item.ApprovalId.String() != waiting.ApprovalId.String() {
				t.Fatalf("%s: Ana answered %s, not the request %v her tap made", what, item.ApprovalId, waiting.ApprovalId)
			}
			if err := gate.Inbox().Poll(ctx); err != nil {
				t.Fatalf("%s: read Ana's answer on the phone: %v", what, err)
			}
		}
		waiting := report("the report she declines", second, sidecar.MailSpamReportStatePending)
		requireSent("before Ana answered", 0)
		answered("the report she declines", waiting, person.decline(ctx, t, "phone", phone.app, card))
		report("the declined report again", second, sidecar.MailSpamReportStateRefused)
		requireSent("after Ana's no", 0)

		waiting = report("the report she approves", first, sidecar.MailSpamReportStatePending)
		if again := report("the waiting report again", first, sidecar.MailSpamReportStatePending); again.ApprovalId == nil || *again.ApprovalId != *waiting.ApprovalId {
			t.Errorf("the same tap made a second request: %v and %v", waiting.ApprovalId, again.ApprovalId)
		}
		asked := face.askedCount()
		answered("the report she approves", waiting, person.approve(ctx, t, "phone", phone.app, card))
		if face.askedCount() <= asked {
			t.Error("the report was approved without asking for Ana's face or fingerprint")
		}
		requireSent("after the yes alone", 0)
		requireTaken("before the approved tap", 0)
		life1Cut(t, run, world, WorldBlockEvs)
		report("the approved report", first, sidecar.MailSpamReportStateReported)
		taken := requireTaken("the report at the sender's provider", 1)[0]

		// The report: from the address the message reached to abuse@ alone, in RFC 5965's three parts, the last the
		// message as it came.
		if bounces := strings.ToLower(strings.Trim(taken.Sender, "<>")); !taken.Secure || !strings.HasSuffix(bounces, "@b."+ana.Domain) || !slices.Equal(taken.Recipients, []string{"<" + abuse + ">"}) {
			t.Errorf("the report went from %s to %v, over TLS %t", taken.Sender, taken.Recipients, taken.Secure)
		}
		requireUserDecProviderReport(t, taken.Message, original, ana.Addresses[0], abuse)
		// her phone's list of sends has it among her mail, and what became of it (NOTICE-12's list)
		userRecoveryWait(ctx, t, "the report's outcome in the phone's list of sends", func() (bool, error) {
			answer, err := inbox.Sends(`{}`)
			listed := &struct {
				Ok    bool `json:"ok"`
				Sends []*struct {
					SendId string `json:"send_id"`
					State  string `json:"state"`
				} `json:"sends"`
			}{}
			if err != nil {
				return false, err
			}
			if err := json.Unmarshal([]byte(answer), listed); err != nil {
				return false, err
			}
			return listed.Ok && len(listed.Sends) == 1 && listed.Sends[0].SendId != "" && listed.Sends[0].State == sidecar.MailSendStateSent, nil
		})

		// Tapped again, on the phone and on her laptop, it is reported already.
		report("the same report again", first, sidecar.MailSpamReportStateReported)
		ref, err := sidecar.ParseMailMessageRef(first.Id)
		if err != nil {
			t.Fatal(err)
		}
		// the laptop's own gate would let a second report go, so nothing but the note on the message stops it there
		userRecoveryWait(ctx, t, "the report noted on the laptop", func() (bool, error) {
			page, err := ana.ReaderMail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderSpam, Limit: 10})
			if err != nil {
				return false, err
			}
			return slices.ContainsFunc(page.Entries, func(entry *sidecar.MailViewEntry) bool {
				return entry.Flags != nil && entry.Flags.HasLabel(sidecar.MailLabelReportedProvider)
			}), nil
		})
		if again, err := ana.ReaderMail.ReportSpam(ctx, ref, &sidecar.MailSpamReportArgs{Confirmed: true}); err != nil || again.Provider != sidecar.MailSpamReportStateReported {
			t.Errorf("the laptop's report of the same message was answered %+v: %v", again, err)
		}
		// a mailing service writing for itself is its own sender, and a spammer's own abuse@ tells it that she reads
		report("mail its own sender's domain signed", own, sidecar.MailSpamReportStateNoProvider)
		requireSent("after every report", 1)
		requireTaken("after every report", 1)
		if pending := phone.app.GetApprovals().GetPending(); pending != nil && pending.Len() != 0 {
			t.Errorf("after the reports %d requests wait for Ana", pending.Len())
		}
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Requires that message is one RFC 5965 report from an address to a provider's abuse@, whose third part is original byte
// for byte under the Received field Ana's own receiver wrote, and which carries none of that receiver's verdicts.
func requireUserDecProviderReport(t testing.TB, message []byte, original []byte, from string, to string) {
	t.Helper()
	parsed, err := netmail.ReadMessage(bytes.NewReader(message))
	if err != nil {
		t.Fatalf("read the report: %v", err)
	}
	mediaType, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	// each field one address alone, in angle brackets or not, and no name beside it
	names := func(field string, address string) bool {
		named, err := parsed.Header.AddressList(field)
		return err == nil && len(named) == 1 && named[0].Address == address && named[0].Name == ""
	}
	if err != nil || mediaType != "multipart/report" || params["report-type"] != "feedback-report" || !names("To", to) || !names("From", from) {
		t.Fatalf("the report is a %s %v from %s to %s: %v", mediaType, params, parsed.Header.Get("From"), parsed.Header.Get("To"), err)
	}
	parts := multipart.NewReader(parsed.Body, params["boundary"])
	kinds, contents := []string{}, []string{}
	for {
		part, err := parts.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read the report's parts: %v", err)
		}
		content, err := io.ReadAll(part)
		if err != nil {
			t.Fatal(err)
		}
		kind, _, _ := strings.Cut(part.Header.Get("Content-Type"), ";")
		kinds, contents = append(kinds, kind), append(contents, string(content))
	}
	if !slices.Equal(kinds, []string{"text/plain", "message/feedback-report", "message/rfc822"}) {
		t.Fatalf("the report's parts are %v", kinds)
	}
	if !strings.Contains(contents[1], "Feedback-Type: abuse\r\n") || !strings.Contains(contents[1], "\r\nVersion: 1\r\n") {
		t.Errorf("the machine's part says %q", contents[1])
	}
	received, carried := strings.CutSuffix(contents[2], string(original))
	if !carried || !strings.HasPrefix(received, "Received: ") || strings.Count(received, "\r\nReceived: ") != 0 || strings.Contains(strings.ToLower(received), "authentication-results:") {
		t.Errorf("the reported message is not the one that came under one Received field: %d bytes over %d", len(received), len(original))
	}
}

// How many abuse cases the platform has open or closed.
func userDecAbuseCaseCount(ctx context.Context) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM abuse_case`).Scan(&count))
	})
	return
}
