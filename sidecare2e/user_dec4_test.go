//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-4 (QD-1727, QD-1753, QD-1765, QD-1768, QD-1819): Ana names one of her inboxes on her phone and her laptop follows
// it, where neither Ben, on her team, nor a server can read it. Her Unsubscribe sends one fixed request, through her
// network's exit, and only where the list signed both of its fields. Her spam stays with her: no report leaves before
// the report route is built.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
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

func openUserDecExit(t testing.TB, app *sdk.Sidecar) *userDecExit {
	t.Helper()
	self := &userDecExit{}
	self.list = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		taken := &userDecListRequest{method: request.Method, target: "https://" + request.Host + request.URL.RequestURI(), header: request.Header.Clone()}
		if err := request.ParseMultipartForm(4096); err == nil {
			taken.form, taken.files = request.MultipartForm.Value, len(request.MultipartForm.File)
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.requests = append(self.requests, taken)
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
	self.exit.stateLock.Lock()
	self.exit.dials = append(self.exit.dials, host)
	self.exit.stateLock.Unlock()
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

// Puts the approval gate on a phone as ur daemon does on a computer, until the answer is called. No app installs one
// yet, and a phone without one refuses every outward action (I-8), an Unsubscribe its person tapped too.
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

// Every request to one of api's report routes, of abuse or of mail.
type userDecReports struct {
	stateLock sync.Mutex
	taken     []string
}

func (self *userDecReports) hook(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	if path := request.URL.Path; strings.HasPrefix(path, "/abuse/") || strings.Contains(path, "report") || strings.Contains(path, "spam") {
		self.stateLock.Lock()
		self.taken = append(self.taken, request.Method+" "+path)
		self.stateLock.Unlock()
	}
	return serve()
}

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
		// the phone answers its own request, so it asks for her face or fingerprint
		face := newUserHumanAuthenticator(t)
		phone := openUserSdkPhoneWithApp(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			phone.presence = face
			return openUserSdkApp(t, phone)
		}, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		awaitUserMailShopSdkMail(t, ctx, phone.app.Core())
		gate, ungate := gateUserDecPhone(ctx, t, phone.app.Core())
		defer ungate()
		(&userHumanWorld{phone: phone, owner: laptop, person: face}).registerPresence(ctx, t)
		ana := newCasePerson(closing, "ana", nil)

		// 1. She names her inbox and quiets it on the phone, and the laptop has it. The laptop's change comes back.
		const inboxName = "Workshop desk, second floor"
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
		qualification.checkpoint(t, world)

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
			{"a list that signed nothing", deliver("chess", "The chess club meets on Monday", unsigned), "MAIL_UNSUBSCRIBE_SIGNATURE"},
			{"a destination its signature leaves out", deliver("garden", "Seeds for the spring",
				list("garden", "Seeds for the spring", listHost+"/garden/ana", "List-Unsubscribe-Post")), "MAIL_UNSUBSCRIBE_SIGNATURE"},
			{"a one-click field its signature leaves out", deliver("allotment", "The plots are dug",
				list("allotment", "The plots are dug", listHost+"/allotment/ana", "List-Unsubscribe")), "MAIL_UNSUBSCRIBE_SIGNATURE"},
			{"a destination changed after it was signed", deliver("choir", "The choir's winter dates", moved), "MAIL_UNSUBSCRIBE_SIGNATURE"},
			{"a destination the list has since changed", firstNews, "MAIL_UNSUBSCRIBE_TARGET"},
		} {
			answer, err := phone.app.GetMail().Inbox().Unsubscribe(tap.message.Id)
			if refused := readUserDecInbox(t, tap.name, answer, err); refused.Ok || refused.Code != tap.code || refused.Unsubscribe != nil {
				t.Errorf("Unsubscribe on %s answered %s, not %s", tap.name, answer, tap.code)
			}
		}
		if pending := phone.app.GetApprovals().GetPending(); pending != nil && pending.Len() != 0 {
			t.Errorf("a refused Unsubscribe left %d requests for Ana", pending.Len())
		}
		answer, err = phone.app.GetMail().Inbox().Unsubscribe(latestNews.Id)
		waiting := readUserDecInbox(t, "the signed list's Unsubscribe", answer, err)
		if !waiting.Ok || waiting.Unsubscribe == nil || waiting.Unsubscribe.State != "pending" || waiting.Unsubscribe.ApprovalId == "" {
			t.Fatalf("the signed list's Unsubscribe answered %s", answer)
		}
		if sessions, dials, requests := exit.used(); sessions != 0 || dials != 0 || len(requests) != 0 {
			t.Fatalf("before Ana approved anything the phone took %d exits, %d connections and %d requests", sessions, dials, len(requests))
		}
		enrolledAsks := face.askedCount()
		card := ana.approve(ctx, t, "phone", phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindRequest, Action: "mail_unsubscribe", Reads: []string{listHost + "/news/latest"},
		})
		if card.ApprovalId.String() != waiting.Unsubscribe.ApprovalId {
			t.Errorf("Ana approved %s, not the request %s her tap made", card.ApprovalId, waiting.Unsubscribe.ApprovalId)
		}
		if face.askedCount() <= enrolledAsks {
			t.Error("the Unsubscribe was approved without asking for Ana's face or fingerprint")
		}
		if sessions, dials, requests := exit.used(); sessions != 0 || dials != 0 || len(requests) != 0 {
			t.Fatalf("the approval alone took %d exits, %d connections and %d requests", sessions, dials, len(requests))
		}
		// The gate reads her decision at its next look at the approval log. Then the same tap spends it.
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatalf("read Ana's decision on the phone: %v", err)
		}
		answer, err = phone.app.GetMail().Inbox().Unsubscribe(latestNews.Id)
		if sent := readUserDecInbox(t, "the approved Unsubscribe", answer, err); !sent.Ok || sent.Unsubscribe == nil || sent.Unsubscribe.State != "sent" || sent.Unsubscribe.Status != http.StatusOK {
			t.Fatalf("the approved Unsubscribe answered %s", answer)
		}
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
		// one approval sends one request: the same tap again answers what that request was told
		answer, err = phone.app.GetMail().Inbox().Unsubscribe(latestNews.Id)
		if again := readUserDecInbox(t, "the spent Unsubscribe", answer, err); !again.Ok || again.Unsubscribe == nil || again.Unsubscribe.State != "sent" || again.Unsubscribe.Status != http.StatusOK {
			t.Errorf("the same tap after the request answered %s", answer)
		}
		if _, dials, requests := exit.used(); dials != 1 || len(requests) != 1 {
			t.Errorf("one approval made %d connections and %d requests", dials, len(requests))
		}
		qualification.checkpoint(t, world)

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
				versions: []*caseFileWrite{{"Ana's phone", 1}, {"Ana's laptop", 1}},
			}},
			draws: map[string]int64{sidecar.QuotaMeterMx: int64(7 * len(newsBody)), sidecar.QuotaMeterEvs: int64(7 * len(newsBody))},
			// The first device with an entry to write files its member's vault: Ana's phone, with the request her
			// Unsubscribe waits on. Ben writes none, so he has none.
			statements: []string{
				"repo_create(directory) by Ana's laptop",
				"repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"repo_create(mailbox) by Ben's laptop", "sidecar_admit by Ana's laptop",
				"key_register by Ana's phone", "repo_create(vault) by Ana's phone",
			},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// DEC-4's step 3 with the report route: the notice before the first report, a report of the headers alone, and a case
// that keeps the sending network, the join keys and reporter class burner. There is no route to send one to yet.
func TestE2eUserDec4SpamReport(t *testing.T) {
	t.Skip("no spam mark can be reported yet: api has no report route for a member's mail, the abuse case model has no reporter class burner, the sdk has no report call or notice, and the metadata guard has no api-14 row for one")
}

func userDecAbuseCaseCount(ctx context.Context) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM abuse_case`).Scan(&count))
	})
	return
}
