//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-11 (QD-1745, QD-1746): Dana reads a message with web addresses and a remote image on her phone. Each address
// a tap may open asks first, whose it is in ASCII and the whole address below, and only Open link reaches the web. Her
// deleted messages stay in Trash, off the four normal folders, where Put back finds them until 30 days have passed and
// her laptop erases them.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The web as the test browser reaches it: every host a message names is served here, over http and https, and each
// connection and request is written down.
type notice11Web struct {
	plain  *httptest.Server
	secure *httptest.Server
	roots  *x509.CertPool

	stateLock sync.Mutex
	dials     []string
	requests  []string
}

// Serves hosts over https too.
func openNotice11Web(t testing.TB, hosts ...string) *notice11Web {
	t.Helper()
	self := &notice11Web{roots: x509.NewCertPool()}
	serve := func(scheme string) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.requests = append(self.requests, scheme+"://"+request.Host+request.URL.RequestURI())
			io.WriteString(writer, "a synthetic page")
		})
	}
	self.plain = httptest.NewServer(serve("http"))
	t.Cleanup(self.plain.Close)
	named := map[string]bool{}
	for _, host := range hosts {
		named[host] = true
	}
	root, rootKey := userSdkWorldAuthority(t)
	certificate, rootPath := signS12SdkCertificate(t, named, root, rootKey)
	rootPem, err := os.ReadFile(rootPath)
	if err != nil || !self.roots.AppendCertsFromPEM(rootPem) {
		t.Fatalf("the test web's authority: %v", err)
	}
	self.secure = httptest.NewUnstartedServer(serve("https"))
	self.secure.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	self.secure.StartTLS()
	t.Cleanup(self.secure.Close)
	return self
}

// The connections made and the requests answered, in order.
func (self *notice11Web) used() (dials []string, requests []string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.dials), slices.Clone(self.requests)
}

// The browser a phone opens an address with: one GET, each host resolved to the test web.
func (self *notice11Web) browse(ctx context.Context, address string) error {
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: self.roots},
		DialContext: func(ctx context.Context, network string, target string) (net.Conn, error) {
			self.stateLock.Lock()
			self.dials = append(self.dials, target)
			self.stateLock.Unlock()
			server := self.plain
			if strings.HasSuffix(target, ":443") {
				server = self.secure
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
		},
	}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, err = io.Copy(io.Discard, response.Body)
	return err
}

// A message as the phone's Read answers it.
type notice11Message struct {
	Ok      bool                   `json:"ok"`
	Code    string                 `json:"code"`
	Message string                 `json:"message"`
	Read    *sidecar.MailInboxRead `json:"read"`
	Links   []*sidecar.MailWebLink `json:"links"`
}

// What the viewer asks before it opens an address.
type notice11Question struct {
	// Whose the address is, and the whole of it below.
	Host    string
	Address string
}

// Dana's message screen, scripted over what the app's inbox answers: it asks before an address opens, and a delete
// shows Undo for a while on the phone's own clock, then Trash is where the message is.
type notice11Viewer struct {
	app        *sdk.Sidecar
	screens    *sidecartest.CaseScreens
	web        *notice11Web
	clock      *sidecartest.CaseClock
	undoLength time.Duration

	clipboard string
	undoId    string
	undoUntil time.Time
}

// Opens the message id names, and answers what the inbox answered too.
func (self *notice11Viewer) open(t testing.TB, id string) (*notice11Message, string) {
	t.Helper()
	answer, err := self.app.GetMail().Inbox().Read(id)
	message := &notice11Message{}
	if err != nil || json.Unmarshal([]byte(answer), message) != nil {
		t.Fatalf("the phone's message was answered %q: %v", answer, err)
	}
	if message.Ok && message.Read != nil {
		self.screens.Showed("phone", "message", message.Read.Text)
	}
	return message, answer
}

// Dana taps the first character of part in the message's text. Nil is text, which a tap leaves alone.
func (self *notice11Viewer) tap(t testing.TB, message *notice11Message, part string) *notice11Question {
	t.Helper()
	before, _, shown := strings.Cut(message.Read.Text, part)
	if !shown {
		t.Fatalf("the message does not show %q: %q", part, message.Read.Text)
	}
	at := notice11UnitCount(before)
	for _, link := range message.Links {
		if link.Start <= at && at < link.End {
			question := &notice11Question{Host: link.Host, Address: link.Url}
			self.screens.Showed("phone", "link question", question.Host+"\n"+question.Address)
			return question
		}
	}
	return nil
}

// Copies the question's address to the clipboard.
func (self *notice11Viewer) copy(question *notice11Question) {
	self.clipboard = question.Address
}

// Opens the question's address in the viewer's browser.
func (self *notice11Viewer) openLink(ctx context.Context, question *notice11Question) error {
	return self.web.browse(ctx, question.Address)
}

// Marks the message in Trash or out of it.
func (self *notice11Viewer) setTrash(t testing.TB, id string, trash bool) {
	t.Helper()
	request, err := json.Marshal(map[string]any{"ids": []string{id}, "trash": trash})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.app.GetMail().Inbox().Flag(string(request))
	if flagged := readUserDecInbox(t, "a message's Trash", answer, err); !flagged.Ok {
		t.Fatalf("the phone did not move the message, trash %t: %s %s", trash, flagged.Code, flagged.Message)
	}
}

// The Delete button: the message goes to Trash at once and Undo shows for a while.
func (self *notice11Viewer) remove(t testing.TB, id string) {
	t.Helper()
	self.setTrash(t, id, true)
	self.undoId, self.undoUntil = id, self.clock.Now().Add(self.undoLength)
}

// The message Undo would bring back, "" once it has gone.
func (self *notice11Viewer) undoShows() string {
	if self.undoId == "" || !self.clock.Now().Before(self.undoUntil) {
		return ""
	}
	return self.undoId
}

// The subjects of a folder, as the phone lists it.
func (self *notice11Viewer) folder(t testing.TB, name string) []string {
	t.Helper()
	answer, err := self.app.GetMail().Inbox().List(`{"folder":"` + name + `","limit":50}`)
	page := readUserDecInbox(t, "the phone's "+name, answer, err)
	if !page.Ok {
		t.Fatalf("the phone's %s: %s %s", name, page.Code, page.Message)
	}
	subjects := []string{}
	for _, message := range page.Messages {
		if message.Trash != (name == "trash") {
			t.Errorf("%s holds %q, in Trash %t", name, message.Subject, message.Trash)
		}
		subjects = append(subjects, message.Subject)
	}
	slices.Sort(subjects)
	self.screens.Showed("phone", name, strings.Join(subjects, "\n"))
	return subjects
}

// Holds each folder to exactly its messages.
func (self *notice11Viewer) checkFolders(t testing.TB, when string, folderSubjects map[string][]string) {
	t.Helper()
	for name, subjects := range folderSubjects {
		want := slices.Clone(subjects)
		slices.Sort(want)
		if got := self.folder(t, name); !slices.Equal(got, want) {
			t.Errorf("%s, %s holds %q, want %q", when, name, got, want)
		}
	}
}

// NOTICE-11.
func TestE2eUserNotice11(t *testing.T) {
	run := newUserVariantRun(t, "NOTICE-11", "default")
	closing := newCaseClose(t, "NOTICE-11", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = userMailWorldBlocks()
			settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		// the phone's Undo runs on this clock, and so does our server's time as the laptop's mail reads it, which says how
		// long a message has stood in Trash
		clock := sidecartest.NewCaseClock(closing.Log(), nil)
		homeSettings := defaultNotice11HomeSettings()
		homeSettings.LaptopApproves = append(homeSettings.LaptopApproves, sidecar.SidecarActionMail)
		homeSettings.Mail.Mail = func(_ string, mail *sidecar.MailSettings) {
			mail.SetServerTimeForTest(func() (time.Time, bool) { return clock.Now(), true })
			// its daily look, by the device's own clock, which stays right
			mail.TrashShredInterval, mail.TrashRetryInterval = 2*time.Second, 2*time.Second
		}
		home := openNotice11Home(ctx, t, world, space, homeSettings)
		defer home.phone.close(t)

		// 1. The message: addresses in its text, one that hides whose it is, others no browser opens, and an HTML part
		// with a remote image, which a server that would answer it serves.
		const plainUrl = "http://hall.example/programme"
		const secureUrl = "https://tickets.example/seats?row=4&seat=12"
		const disguisedUrl = "https://tickets.example@collect.example/pay"
		// its third letter from the end is the Cyrillic one
		const lookalikeUrl, lookalikeHost = "https://tick\u0435ts.example/sale", "xn--tickts-6of.example"
		const concertSubject, concertLine = "Your seats for the evening concert", "Row four is yours until Friday noon."
		web := openNotice11Web(t, "tickets.example", lookalikeHost)
		imageUrl := web.plain.URL + "/open.gif?reader=dana"
		part := func(kind string, text string) []string {
			lines := []string{"Content-Type: " + kind + "; charset=utf-8", "Content-Transfer-Encoding: base64", ""}
			encoded := base64.StdEncoding.EncodeToString([]byte(text))
			for 76 < len(encoded) {
				lines, encoded = append(lines, encoded[:76]), encoded[76:]
			}
			return append(lines, encoded)
		}
		const boundary = "notice-11-part"
		lines := []string{`Content-Type: multipart/alternative; boundary="` + boundary + `"`, "", "--" + boundary}
		lines = append(lines, part("text/plain", strings.Join([]string{
			concertLine, "The programme \U0001F3B5: " + plainUrl + ".", "Your seats: " + secureUrl, "Or pay at " + disguisedUrl,
			"The sale (" + lookalikeUrl + ")", "Files at ftp://files.example/plan, questions to mailto:hall@hall.example",
		}, "\r\n"))...)
		lines = append(lines, "--"+boundary)
		lines = append(lines, part("text/html", `<p>`+concertLine+`</p><a href="https://collect.example/other">`+secureUrl+`</a><img src="`+imageUrl+`">`)...)
		lines = append(lines, "--"+boundary+"--")
		from := world.dnssec.sender.Address("hall")
		concert := home.deliver(ctx, t, from, concertSubject, home.message(from, concertSubject, lines...))

		viewer := &notice11Viewer{app: home.phone.app, screens: closing.Screens(), web: web, clock: clock, undoLength: 10 * time.Second}
		shown, answer := viewer.open(t, concert.Id)
		if !shown.Ok || shown.Read == nil || !strings.Contains(shown.Read.Text, concertLine) {
			t.Fatalf("the phone did not open the message: %s", answer)
		}
		closing.Screens().Says("phone", "message", concertLine, disguisedUrl)
		// no part of the HTML reaches the screen, so nothing there can load
		for _, hidden := range []string{"open.gif", "<img", "collect.example/other"} {
			if strings.Contains(answer, hidden) {
				t.Errorf("the phone was handed the message's %q: %s", hidden, answer)
			}
		}
		type linkRow struct {
			address string
			host    string
			request string
		}
		links := []*linkRow{
			{address: plainUrl, host: "hall.example", request: plainUrl},
			{address: secureUrl, host: "tickets.example", request: secureUrl},
			{address: lookalikeUrl, host: lookalikeHost, request: "https://" + lookalikeHost + "/sale"},
		}
		for _, link := range links {
			question := viewer.tap(t, shown, link.address)
			if question == nil || question.Host != link.host || question.Address != link.address {
				t.Fatalf("a tap on %s asked %+v, want its host %s", link.address, question, link.host)
			}
			closing.Screens().Says("phone", "link question", link.host, link.address)
			viewer.copy(question)
			if viewer.clipboard != link.address {
				t.Errorf("Copy took %q, not %s", viewer.clipboard, link.address)
			}
			// the question again, and Cancel, which only closes it
			if again := viewer.tap(t, shown, link.address); again == nil || *again != *question {
				t.Errorf("the second tap on %s asked %+v", link.address, again)
			}
		}
		for _, text := range []string{disguisedUrl, "ftp://files.example/plan", "mailto:hall@hall.example"} {
			if question := viewer.tap(t, shown, text); question != nil {
				t.Errorf("a tap on %s asked to open %s of %s", text, question.Address, question.Host)
			}
		}
		if len(shown.Links) != len(links) {
			t.Errorf("the message has %d addresses to tap, want %d", len(shown.Links), len(links))
		}
		if dials, requests := web.used(); len(dials) != 0 || len(requests) != 0 {
			t.Fatalf("before Open link the web took %d connections and %v", len(dials), requests)
		}
		opened := []string{}
		for _, link := range links {
			if err := viewer.openLink(ctx, viewer.tap(t, shown, link.address)); err != nil {
				t.Fatalf("Open link on %s: %v", link.address, err)
			}
			opened = append(opened, link.request)
			if _, requests := web.used(); !slices.Equal(requests, opened) {
				t.Fatalf("after Open link on %s the web answered %v, want %v", link.address, requests, opened)
			}
			closing.Effects().Did("a page opened", link.request)
		}
		closing.Effects().Read("a page opened", func(context.Context) ([]string, error) {
			_, requests := web.used()
			return requests, nil
		})

		// 2. A message in each of the other folders, so an empty folder is not read as a right one.
		const archivedSubject, spamSubject, noteSubject = "The spring programme", "A synthetic prize", "A note to myself"
		filed := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%3), home.mailboxId))
		archived := home.deliverText(ctx, t, "programme", archivedSubject, "Six evenings from March.")
		spam := home.deliverText(ctx, t, "prize", spamSubject, "Synthetic words of a prize.")
		for id, change := range map[string]string{archived.Id: `"archive":true`, spam.Id: `"verdict":"spam"`} {
			answer, err := home.phone.app.GetMail().Inbox().Flag(`{"ids":["` + id + `"],` + change + `}`)
			if flagged := readUserDecInbox(t, "filing a message", answer, err); !flagged.Ok {
				t.Fatalf("the phone did not file a message by %s: %s %s", change, flagged.Code, flagged.Message)
			}
		}
		filed()
		if sent, err := home.laptopMail.Send(ctx, &sidecar.MailSendArgs{
			From: home.address, To: []string{home.address}, Subject: noteSubject, Text: "Bring the season card.",
		}); err != nil || !sent.SentCopy {
			t.Fatalf("Dana's note to herself: %+v, %v", sent, err)
		}
		awaitUserDecMessage(ctx, t, home.phone.app, "inbox", noteSubject)
		awaitUserDecMessage(ctx, t, home.phone.app, "sent", noteSubject)
		const cloakSubject, cloakLine = "The cloakroom's hours", "It closes an hour after the last encore."
		cloak := home.deliverText(ctx, t, "hall", cloakSubject, cloakLine)
		viewer.checkFolders(t, "before a delete", map[string][]string{
			"inbox": {concertSubject, noteSubject, cloakSubject}, "sent": {noteSubject}, "spam": {spamSubject}, "archive": {archivedSubject}, "trash": {},
		})

		// She deletes the concert's message and lets Undo pass, then finds it in Trash and puts it back.
		viewer.remove(t, concert.Id)
		if viewer.undoShows() != concert.Id {
			t.Error("a delete showed no Undo")
		}
		withoutConcert := map[string][]string{
			"inbox": {noteSubject, cloakSubject}, "sent": {noteSubject}, "spam": {spamSubject}, "archive": {archivedSubject}, "trash": {concertSubject},
		}
		viewer.checkFolders(t, "after the delete", withoutConcert)
		if err := clock.Advance(ctx, viewer.undoLength); err != nil {
			t.Fatal(err)
		}
		if viewer.undoShows() != "" {
			t.Error("Undo stayed past its time")
		}
		viewer.checkFolders(t, "once Undo had gone", withoutConcert)
		if held, answer := viewer.open(t, awaitUserDecMessage(ctx, t, home.phone.app, "trash", concertSubject).Id); !held.Ok || !strings.Contains(held.Read.Text, concertLine) {
			t.Errorf("the message in Trash does not open: %s", answer)
		}
		viewer.setTrash(t, concert.Id, false)
		viewer.checkFolders(t, "once it was put back", map[string][]string{
			"inbox": {concertSubject, noteSubject, cloakSubject}, "sent": {noteSubject}, "spam": {spamSubject}, "archive": {archivedSubject}, "trash": {},
		})

		// The cloakroom's message stays in Trash. On its 29th day it is still there, though the laptop has looked since.
		viewer.remove(t, cloak.Id)
		const day = 24 * time.Hour
		if err := clock.Advance(ctx, 29*day); err != nil {
			t.Fatal(err)
		}
		home.awaitTrashLook(ctx, t, clock.Now())
		for _, subject := range []string{"Choir practice on Monday", "Choir practice on Tuesday"} {
			home.deliverText(ctx, t, "choir", subject, "We begin at seven.")
		}
		if trashed := viewer.folder(t, "trash"); !slices.Equal(trashed, []string{cloakSubject}) {
			t.Fatalf("on its 29th day Trash holds %q", trashed)
		}
		if held, answer := viewer.open(t, cloak.Id); !held.Ok || !strings.Contains(held.Read.Text, cloakLine) {
			t.Fatalf("on its 29th day the message in Trash does not open: %s", answer)
		}
		evs, err := home.laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		mailbox := evs.Repo(home.mailboxId)
		if erasures, err := mailbox.Erasures(ctx); err != nil || len(erasures) != 0 {
			t.Fatalf("before its 30 days the mailbox has %d erasures: %v", len(erasures), err)
		}
		if err := clock.Advance(ctx, day+time.Hour); err != nil {
			t.Fatal(err)
		}
		home.deliverText(ctx, t, "choir", "Choir practice on Wednesday", "We begin at seven.")
		userRecoveryWait(ctx, t, "the end of the message's 30 days in Trash", func() (bool, error) {
			answer, err := home.phone.app.GetMail().Inbox().List(`{"folder":"trash","limit":50}`)
			page := readUserDecInbox(t, "the phone's trash", answer, err)
			return page.Ok && len(page.Messages) == 0, nil
		})
		if gone, answer := viewer.open(t, cloak.Id); gone.Ok || gone.Read != nil || gone.Code == "" {
			t.Errorf("after its 30 days the message still opens: %s", answer)
		}
		ref, err := sidecar.ParseMailMessageRef(cloak.Id)
		if err != nil {
			t.Fatal(err)
		}
		var body bytes.Buffer
		if _, err := mailbox.ReadHead(ctx, &sidecar.EvsReadArgs{Path: sidecar.MailMessagePath(ref.Month, ref.Id), Fresh: true}, &body); err == nil || body.Len() != 0 {
			t.Errorf("after its 30 days the mailbox still gives %d bytes of the message: %v", body.Len(), err)
		}
		userRecoveryWait(ctx, t, "the one erasure's end", func() (bool, error) {
			erasures, err := mailbox.Erasures(ctx)
			if 1 < len(erasures) {
				t.Fatalf("the mailbox has %d erasures of one message", len(erasures))
			}
			return len(erasures) == 1 && erasures[0].State == sidecar.MailErasureDone, err
		})
		viewer.checkFolders(t, "after the 30 days", map[string][]string{
			"inbox": {concertSubject, noteSubject, "Choir practice on Monday", "Choir practice on Tuesday", "Choir practice on Wednesday"},
			"sent":  {noteSubject}, "spam": {spamSubject}, "archive": {archivedSubject}, "trash": {},
		})
		if kept, answer := viewer.open(t, concert.Id); !kept.Ok || !strings.Contains(kept.Read.Text, concertLine) {
			t.Errorf("the message put back does not open after the 30 days: %s", answer)
		}
		if dials, requests := web.used(); len(dials) != len(links) || !slices.Equal(requests, opened) {
			t.Errorf("over the whole case the web took %d connections and %v, want only the links opened", len(dials), requests)
		}

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "message", concertLine)
		closing.Plant(capture, "deleted message", cloakLine)
		closing.Plant(capture, "link", "/seats?row=4")
		closing.Plant(capture, "subject", concertSubject)
		core := home.phone.app.Core()
		closing.expect(&caseNetwork{
			network: home.team.T3Network, client: home.laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				home.laptop.Sidecar().Identity().SidecarId: "Dana's laptop", core.Identity().SidecarId: "Dana's phone",
			},
			draws: map[string]int64{sidecar.QuotaMeterMx: int64(len(concertLine)), sidecar.QuotaMeterEvs: int64(len(concertLine))},
			statements: []string{
				"repo_create(directory) by Dana's laptop", "repo_create(mailcfg) by Dana's laptop",
				"repo_create(mailbox) by Dana's laptop", "sidecar_admit by Dana's laptop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
