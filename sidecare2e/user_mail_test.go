//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

func newUserMailWorld(t testing.TB) *World {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.Blocks = userMailWorldBlocks()
	return NewWorld(t, settings)
}

// The blocks a mail journey passes through.
func userMailWorldBlocks() []string {
	return []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
}

func openUserMailInbox(ctx context.Context, t testing.TB, world *World, name, subject, body string) *worldSmokeMailbox {
	t.Helper()
	settings := defaultWorldSmokeSettings()
	settings.Mail.Subject, settings.Mail.Body = subject, body
	network, err := world.AddNetwork(ctx, name, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := worldAgeNetwork(ctx, network.NetworkId, settings.Mail.SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), worldAclPolicy(settings.Mail.AclGrants...)); err != nil {
		t.Fatal(err)
	}
	return worldSmokeMailInbound(t, world, settings, network)
}

// MAIL-2's verification step across a real HTTPS signup, MX delivery, and a
// second enrolled device's code and vault views.
func TestE2eMailShopVerifiesWithBurnerCode(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserMailWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		const ordinarySubject = "Your personal inbox receipt"
		mailbox := openUserMailInbox(ctx, t, world, "shop-mail", ordinarySubject, "A delivery to the customer's regular address.")
		runUserMailShopSignup(t, ctx, world, mailbox, ordinarySubject)
	})
}

// The native mail and vault records the app can read after the private checkout.
type userMailShopResult struct {
	entries   []*protocol.VaultEntry
	order     *WorldMailMessage
	orderWord string
}

// Signup and purchase through one private checkout and the user's native mail and vault.
func runUserMailShopSignup(t testing.TB, ctx context.Context, world *World, mailbox *worldSmokeMailbox, ordinarySubject string) *userMailShopResult {
	t.Helper()
	mailSettings := DefaultWorldMailSettings()
	laptop, phone := mailbox.Reader, mailbox.Network.Clients[1]
	phoneMail, err := phone.Sidecar().Mail()
	if err != nil {
		t.Fatal(err)
	}
	const shopHost = "notebook-shop.example"
	const shopSite = "https://" + shopHost + "/signup"
	burner, err := mailbox.Mail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: shopSite})
	if err != nil || burner == nil || burner.Info == nil || burner.Info.Replying || !burner.Info.Granted || burner.EntryId == (sidecar.Id{}) ||
		burner.Info.MailboxRepoId != mailbox.MailboxId || burner.Info.CreatorSidecarId != laptop.Sidecar().Identity().SidecarId {
		t.Fatalf("creating the shop's receive-only burner: %v", err)
	}
	_, domain, ok := strings.Cut(burner.Address, "@")
	_, regularDomain, regularOk := strings.Cut(mailbox.Address, "@")
	if !ok || !regularOk || domain != burner.Label+"."+regularDomain {
		t.Fatal("the burner did not get its own child of the network's domain")
	}
	key, err := phone.Sidecar().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	dns, err := world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
	if err != nil || dns.MxHost != "mx."+regularDomain {
		t.Fatalf("the burner's wildcard MX: %v, %v", dns, err)
	}
	zone, err := worldDeviceZone(ctx, laptop)
	if err != nil {
		t.Fatal(err)
	}
	checkBurnerDnsRecords(ctx, t, zone.Root, mailbox.Network, domain, false)
	awaitUserMailShopBurner(t, ctx, phoneMail, burner.Info, mailSettings)
	t.Log("the private MX receiver loaded the signed receive-only burner")

	password, replacement := rand.Text(), rand.Text()
	if _, err := mailbox.Mail.UpdateVaultEntry(ctx, &sidecar.MailVaultEntryUpdate{EntryId: burner.EntryId, Password: &password}); err != nil {
		t.Fatal(err)
	}
	const verification = "583902"
	const subject = "Verify your notebook shop signup"
	const sender = "account@" + shopHost
	const orderSubject = "Your notebook order"
	const orderWord = "marigold"
	const orderBody = "Your " + orderWord + " hardcover notebook is ready for pickup."
	message := worldMailMessageBytes(sender, burner.Address, subject, "verify@"+shopHost, "Your verification code is "+verification+".")
	deliver := &WorldMailDelivery{Dns: dns, From: sender, To: []string{burner.Address}, Message: message}
	orderDelivery := &WorldMailDelivery{Dns: dns, From: sender, To: []string{burner.Address},
		Message: worldMailMessageBytes(sender, burner.Address, orderSubject, "order@"+shopHost, orderBody)}
	var signups atomic.Int32
	var verified atomic.Bool
	var rotated atomic.Bool
	var signedIn atomic.Bool
	var ordered atomic.Bool
	shop := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != shopHost || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/signup":
			if r.Form.Get("address") != burner.Address || r.Form.Get("password") != password {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if !signups.CompareAndSwap(0, 1) {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if err := world.DeliverMail(r.Context(), deliver, mailSettings); err != nil {
				t.Errorf("the fixture shop's SMTP delivery: %v", err)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		case "/verify":
			if signups.Load() != 1 || r.Form.Get("code") != verification || !verified.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/password":
			if !verified.Load() || r.Form.Get("old") != password || r.Form.Get("new") != replacement || !rotated.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/login":
			if !rotated.Load() || r.Form.Get("address") != burner.Address || r.Form.Get("password") != replacement {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			signedIn.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case "/order":
			if !signedIn.Load() || !ordered.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if err := world.DeliverMail(r.Context(), orderDelivery, mailSettings); err != nil {
				t.Errorf("the fixture shop's order delivery: %v", err)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer shop.Close()
	post := func(path string, form url.Values, status int) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, shop.URL+path, strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		request.Host = shopHost
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response, err := shop.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if _, err := io.Copy(io.Discard, response.Body); err != nil || response.StatusCode != status {
			t.Fatalf("fixture shop %s returned %d, want %d (%v)", path, response.StatusCode, status, err)
		}
	}
	post("/signup", url.Values{"address": {burner.Address}, "password": {password}}, http.StatusAccepted)
	got, err := world.AwaitMailMessage(ctx, phone, phoneMail, subject, nil, mailSettings)
	if err != nil {
		t.Fatal(err)
	}
	codes, err := phoneMail.OneTimeCodes(ctx, time.Time{})
	if err != nil || len(codes) != 1 || codes[0].Source != sidecar.MailOneTimeCodeMail || codes[0].Code != verification ||
		codes[0].Address != burner.Address || !bytes.Equal(codes[0].MessageId.Bytes(), got.Entry.Entry.GetId()) {
		t.Fatalf("the shop's message did not supply exactly one code for the burner: %v", err)
	}
	post("/verify", url.Values{"code": {codes[0].Code}}, http.StatusNoContent)
	if signups.Load() != 1 || !verified.Load() {
		t.Fatal("the customer did not complete exactly one signup")
	}
	for _, address := range []struct{ value, subject string }{
		{value: mailbox.Address, subject: ordinarySubject}, {value: burner.Address, subject: subject},
	} {
		page, err := phoneMail.ListAddress(ctx, address.value, nil)
		if err != nil || len(page.Entries) != 1 || page.Next != nil || page.Entries[0].Entry.GetSubject() != address.subject {
			t.Fatalf("the address's inbox did not select the expected message %q: %v", address.subject, err)
		}
	}

	// The phone changes the shop entry and saves another site on the same address.
	shopEntry, err := phoneMail.VaultEntry(ctx, burner.EntryId)
	if err != nil || shopEntry.GetAddress() != burner.Address || shopEntry.GetPassword() != password {
		t.Fatalf("the phone could not read the shop's saved signup: %v", err)
	}
	const firstNotes = "Pick up notebooks on Thursdays."
	const secondNotes = "Send binders to the rehearsal studio."
	shopNotes, secondNotesText := firstNotes, secondNotes
	shopTotp := &protocol.VaultTotp{Secret: []byte("12345678901234567890"), Algorithm: protocol.VaultTotpAlgorithm_VAULT_TOTP_SHA1, Digits: 6, Period: 30}
	otherTotp := &protocol.VaultTotp{Secret: []byte("98765432109876543210"), Algorithm: protocol.VaultTotpAlgorithm_VAULT_TOTP_SHA256, Digits: 8, Period: 60}
	post("/password", url.Values{"old": {shopEntry.GetPassword()}, "new": {replacement}}, http.StatusNoContent)
	rotatedAfter := uint64(time.Now().UnixMilli())
	if _, err := phoneMail.UpdateVaultEntry(ctx, &sidecar.MailVaultEntryUpdate{
		EntryId: burner.EntryId, Password: &replacement, Notes: &shopNotes, Totp: shopTotp,
	}); err != nil {
		t.Fatal(err)
	}
	otherTitle, otherPassword := "https://binder-shop.example/account", rand.Text()
	other, err := phoneMail.UpdateVaultEntry(ctx, &sidecar.MailVaultEntryUpdate{
		Address: &burner.Address, Title: &otherTitle, Password: &otherPassword, Urls: &[]string{otherTitle},
		Notes: &secondNotesText, Totp: otherTotp,
	})
	if err != nil {
		t.Fatal(err)
	}
	readCtx, cancelRead := context.WithTimeout(ctx, mailSettings.Timeout)
	defer cancelRead()
	var entries []*protocol.VaultEntry
	for {
		entries, err = mailbox.Mail.VaultEntries(readCtx)
		if err == nil && len(entries) == 2 && slices.ContainsFunc(entries, func(entry *protocol.VaultEntry) bool {
			return bytes.Equal(entry.GetEntryId(), burner.EntryId.Bytes()) && entry.GetPassword() == replacement
		}) {
			break
		}
		select {
		case <-readCtx.Done():
			t.Fatalf("waiting for both sites and the rotated password on the laptop: found %d entries, %v (%v)", len(entries), err, readCtx.Err())
		case <-time.After(mailSettings.RetryInterval):
		}
	}
	for _, entry := range entries {
		if entry.GetAddress() != burner.Address || entry.GetState() != protocol.VaultEntryState_VAULT_ENTRY_LIVE {
			t.Fatal("a site was saved under a different address or outside the live category")
		}
		switch {
		case bytes.Equal(entry.GetEntryId(), burner.EntryId.Bytes()):
			if entry.GetTitle() != shopSite || !slices.Equal(entry.GetUrls(), []string{shopSite}) || entry.GetPassword() != replacement ||
				entry.GetNotes() != firstNotes || !slices.Equal(entry.GetPasswordHistory(), []string{password}) || entry.GetUpdated() < rotatedAfter {
				t.Fatal("the shop's rotated credential or its own history was lost")
			}
			post("/login", url.Values{"address": {entry.GetAddress()}, "password": {entry.GetPassword()}}, http.StatusNoContent)
		case bytes.Equal(entry.GetEntryId(), other.GetEntryId()):
			if entry.GetTitle() != otherTitle || !slices.Equal(entry.GetUrls(), []string{otherTitle}) || entry.GetPassword() != otherPassword ||
				entry.GetNotes() != secondNotes || len(entry.GetPasswordHistory()) != 0 {
				t.Fatal("the second site's vault entry did not stay independent")
			}
		default:
			t.Fatal("there is an unexpected vault entry")
		}
	}
	if !laptop.Sidecar().Admitted() || laptop.Sidecar().Identity().SidecarId == phone.Sidecar().Identity().SidecarId {
		t.Fatal("the laptop and phone must be distinct admitted devices")
	}
	otherEntryId, err := sidecar.IdFromBytes(other.GetEntryId())
	if err != nil || burner.EntryId == otherEntryId {
		t.Fatal("the second site has no independent entry id")
	}
	shopSecrets := map[sidecar.Id]*protocol.VaultTotp{burner.EntryId: shopTotp, otherEntryId: otherTotp}
	verifyUserMailShopCodes(t, ctx, mailbox.Mail, shopSecrets, burner.Address, verification)
	verifyUserMailShopCodes(t, ctx, phoneMail, shopSecrets, burner.Address, verification)
	post("/login", url.Values{"address": {burner.Address}, "password": {password}}, http.StatusUnauthorized)
	post("/login", url.Values{"address": {burner.Address}, "password": {otherPassword}}, http.StatusUnauthorized)
	post("/order", nil, http.StatusAccepted)
	order, err := world.AwaitMailMessage(ctx, laptop, mailbox.Mail, orderSubject, nil, mailSettings)
	if err != nil {
		t.Fatal(err)
	}
	worldSmokeMailCheck(t, laptop, order, sender, "order@"+shopHost, orderBody, sidecar.MailTrustUntrusted)
	checkBurnerInbox(ctx, t, mailbox.Mail, mailbox.Address, ordinarySubject)
	checkBurnerInbox(ctx, t, mailbox.Mail, burner.Address, subject, orderSubject)
	t.Log("the laptop signed in with the rotated password, validated both site codes, and read the private MX order")
	return &userMailShopResult{entries: entries, order: order, orderWord: orderWord}
}

// Wildcard DNS can answer before the receiver applies the signed category row.
func awaitUserMailShopBurner(t testing.TB, ctx context.Context, receiver *sidecar.MailClient, expected *sidecar.MailBurnerInfo, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		burners, err := receiver.Burners(ctx)
		if err == nil {
			if len(burners) > 1 {
				t.Fatalf("the fresh shop mailbox has %d burner records, want one", len(burners))
			}
			if len(burners) == 1 {
				burner := burners[0]
				if burner.Label != expected.Label || burner.CreatorSidecarId != expected.CreatorSidecarId || burner.MailboxRepoId != expected.MailboxRepoId ||
					burner.State != protocol.MailBurnerState_MAIL_BURNER_LIVE || burner.Replying {
					t.Fatal("the receiver's signed burner record does not match the shop's live category")
				}
				if burner.Granted {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the receiver did not apply the granted shop burner before signup: %v (%v)", ctx.Err(), err)
		case <-time.After(settings.RetryInterval):
		}
	}
}

// The same burner address has separate current codes for both saved sites, and one email verification code.
func verifyUserMailShopCodes(t testing.TB, ctx context.Context, client *sidecar.MailClient, secrets map[sidecar.Id]*protocol.VaultTotp,
	address, verification string) {
	t.Helper()
	codes, err := client.OneTimeCodes(ctx, time.Time{})
	if err != nil || len(codes) != len(secrets)+1 {
		t.Fatalf("the vault did not show both site codes alongside the shop's email code: %v", err)
	}
	seen := map[sidecar.Id]bool{}
	emailCodes := 0
	for _, code := range codes {
		if code.Address != address {
			t.Fatal("a code was assigned to a different address")
		}
		if code.Source == sidecar.MailOneTimeCodeMail {
			if code.Code != verification || code.MessageId == (sidecar.Id{}) {
				t.Fatal("the emailed code has no matching mail receipt")
			}
			emailCodes++
			continue
		}
		want, until, err := sidecar.MailTotpCode(secrets[code.EntryId], code.Time)
		if code.Source != sidecar.MailOneTimeCodeTotp || seen[code.EntryId] || err != nil || code.Code != want || !code.Until.Equal(until) {
			t.Fatal("the code chip did not bind a current code and its expiration to the correct site")
		}
		seen[code.EntryId] = true
	}
	if emailCodes != 1 || len(seen) != len(secrets) {
		t.Fatal("the site codes and emailed code were not kept separate")
	}
}

// Exercises the daemon's loopback listeners and a second enrolled mailbox reader across a desktop restart.
func TestE2eMailAppMailboxAfterRestart(t *testing.T) {
	runMailAppMailboxAfterRestart(t, false, nil)
}

// Exercises MAIL-7 with a second device's TLS IMAP session and live edits from both devices.
func TestE2eUserMail7(t *testing.T) {
	run := readUserMail7Qualification(t)
	if run != nil {
		t.Cleanup(func() { run.report(t) })
	}
	runMailAppMailboxAfterRestart(t, true, run)
}

// Runs the loopback mailbox and restart fixture, optionally adding the full MAIL-7 workflow.
func runMailAppMailboxAfterRestart(t *testing.T, fullJourney bool, run *userMail7Qualification) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		if fullJourney {
			checkMailAppLocalTlsPolicy(t)
		}
		world := newUserMailWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()

		mailSettings := DefaultWorldMailSettings()
		const subject = "December studio booking"
		const body = "The studio has reserved the rehearsal room."
		primary := openUserMailInbox(ctx, t, world, "desktop-mail", subject, body)
		const secondarySubject = "Library return receipt"
		secondary := openUserMailInbox(ctx, t, world, "other-desktop-mail", secondarySubject, "The borrowed score has been returned.")
		phone := primary.Network.Clients[1]
		phoneMail, err := phone.Sidecar().Mail()
		if err != nil {
			t.Fatal(err)
		}

		dir, err := os.MkdirTemp("", "ur-mail-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		local := sidecar.DefaultSidecarSettings().LocalSettings
		local.FirstPort = 0
		daemonSettings := &sidecar.DaemonSettings{
			Instance:       "mail-app",
			StateDirectory: dir,
			SocketPath:     filepath.Join(dir, "mail.sock"),
			Local:          local,
			Listen:         []string{"127.0.0.1"},
		}
		startDaemon := func() (*sidecar.Daemon, func()) {
			t.Helper()
			daemon, err := sidecar.NewDaemon(ctx, daemonSettings)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- daemon.Run() }()
			stop := sync.OnceFunc(func() {
				daemon.Close()
				if err := <-done; err != nil {
					t.Errorf("closing the desktop daemon: %v", err)
				}
			})
			for _, mailbox := range []*worldSmokeMailbox{primary, secondary} {
				if err := daemon.AddSidecar(sidecar.Id(mailbox.Network.NetworkId), mailbox.Reader.Sidecar()); err != nil {
					stop()
					t.Fatal(err)
				}
			}
			return daemon, stop
		}
		daemon, stop := startDaemon()
		defer stop()
		if _, err := daemon.MailImap().Start(); !errors.Is(err, sidecar.ErrMailImapNoAccount) {
			t.Fatalf("opening IMAP before a credential exists: %v", err)
		}
		if _, err := daemon.MailSubmission().Start(); !errors.Is(err, sidecar.ErrMailSubmissionNoAccount) {
			t.Fatalf("opening submission before a credential exists: %v", err)
		}
		secret := installMailAppCredential(t, primary.Mail)
		otherSecret := installMailAppCredential(t, secondary.Mail)
		imapAddress, submissionAddress := startMailAppListeners(t, daemon)
		desktop := dialMailAppImap(t, ctx, imapAddress)
		if err := desktop.Login(sidecar.MailLocalCredentialUser, secret).Wait(); err != nil {
			t.Fatal(err)
		}
		var phoneImap *imapclient.Client
		if fullJourney {
			var stopPhoneImap func()
			phoneImap, stopPhoneImap = openMailAppPhoneImap(t, ctx, phone.Sidecar(), phoneMail)
			defer stopPhoneImap()
		}
		other := dialMailAppImap(t, ctx, imapAddress)
		if err := other.Login(sidecar.MailLocalCredentialUser, otherSecret).Wait(); err != nil {
			t.Fatal(err)
		}
		secondaryInbox, err := other.Select("INBOX", nil).Wait()
		if err != nil || secondaryInbox.NumMessages != 1 {
			t.Fatalf("second account's INBOX: %+v, %v", secondaryInbox, err)
		}
		mailAppSearchSubject(t, other, secondarySubject, 1)
		mailAppSearchSubject(t, other, subject, 0)

		folders, err := desktop.List("", "*", nil).Collect()
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"INBOX", "Sent", "Trash"} {
			if !slices.ContainsFunc(folders, func(folder *imap.ListData) bool { return folder.Mailbox == name }) {
				t.Fatalf("desktop cannot see the %s folder", name)
			}
		}
		mailAppMailboxStatus(t, desktop, "INBOX", 1, 1)
		if _, err := desktop.Select("INBOX", nil).Wait(); err != nil {
			t.Fatal(err)
		}
		uid := mailAppSearchSubject(t, desktop, subject, 1)[0]
		mailAppSearchSubject(t, desktop, secondarySubject, 0)
		section := &imap.FetchItemBodySection{Peek: true}
		messages, err := desktop.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{Flags: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
		if err != nil || len(messages) != 1 || slices.Contains(messages[0].Flags, imap.FlagSeen) ||
			!bytes.Contains(messages[0].FindBodySection(section), []byte(body)) {
			t.Fatalf("desktop peek of the delivered message: messages=%d, err=%v", len(messages), err)
		}
		if _, err := desktop.Store(imap.UIDSetNum(uid), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen}}, nil).Collect(); err != nil {
			t.Fatal(err)
		}
		mailAppMailboxStatus(t, desktop, "INBOX", 1, 0)
		original := awaitMailAppPage(t, ctx, phoneMail, mailSettings, sidecar.MailFolderInbox, subject, true, false)
		if fullJourney {
			flagMailAppMessage(t, ctx, mailSettings, desktop, phoneImap, primary.Mail, uid, subject, body)
			awaitMailAppPage(t, ctx, phoneMail, mailSettings, sidecar.MailFolderInbox, subject, true, false)
		}
		trashMailAppMessage(t, desktop, uid)
		awaitMailAppPage(t, ctx, phoneMail, mailSettings, sidecar.MailFolderTrash, subject, true, true)
		if fullJourney {
			restoreMailAppMessage(t, ctx, mailSettings, desktop, phoneImap, primary.Mail, original)
			checkMailAppSubmissionScope(t, ctx, submissionAddress, other, otherSecret, primary.Address, secondary.Address)
		}

		const sentSubject = "Rehearsal confirmed"
		const sentBody = "The studio booking is on my calendar."
		const sentMessageId = "confirmation@desktop-mail.example"
		submission := dialMailAppSubmission(t, ctx, submissionAddress)
		auth := smtp.PlainAuth("", sidecar.MailLocalCredentialUser, secret, "127.0.0.1")
		if err := submission.Auth(auth); err != nil {
			t.Fatalf("authenticating the mail client to submission: %v", err)
		}
		message := worldMailMessageBytes(primary.Address, primary.Address, sentSubject, sentMessageId, sentBody)
		if err := submitMailAppMessage(t, submission, primary.Address, primary.Address, message); err != nil {
			t.Fatalf("submitting a message to the member's address: %v", err)
		}
		if err := submission.Quit(); err != nil {
			t.Fatal(err)
		}
		inboxEntry := awaitMailAppPage(t, ctx, phoneMail, mailSettings, sidecar.MailFolderInbox, sentSubject, false, false)
		id, err := sidecar.IdFromBytes(inboxEntry.Entry.GetId())
		if err != nil {
			t.Fatal(err)
		}
		delivered, err := phoneMail.Read(ctx, &sidecar.MailReadArgs{Id: id, Month: sidecar.MailYearMonthOf(inboxEntry.Entry.GetTime())})
		if err != nil || delivered.Trust != sidecar.MailTrustMember || strings.TrimSpace(delivered.Text) != sentBody {
			t.Fatalf("the phone's signed delivery: %v", err)
		}
		mailAppMailboxStatus(t, desktop, "Sent", 1, 1)
		mailAppMailboxStatus(t, other, "INBOX", 1, 1)
		checkStockRecovery := func(checkpoint string) {
			if run != nil && run.chaos && run.checkpoint == checkpoint {
				run.checkRecovery(t, ctx, world, phone, primary.MailboxId, inboxEntry, delivered, message)
			}
		}
		var sentValidity uint32
		var sentUid imap.UID
		if fullJourney {
			phoneDelivery := &WorldMailMessage{Read: delivered}
			if phoneDelivery.Header("Message-ID") != "<"+sentMessageId+">" {
				t.Fatal("the phone did not receive the submitted Message-ID")
			}
			awaitMailAppPage(t, ctx, primary.Mail, mailSettings, sidecar.MailFolderSent, sentSubject, false, false)
			sent, err := desktop.Select("Sent", nil).Wait()
			if err != nil || sent.NumMessages != 1 || sent.UIDValidity == 0 {
				t.Fatalf("desktop's Sent before restart: %+v, %v", sent, err)
			}
			sentValidity = sent.UIDValidity
			sentUid = mailAppSearchSubject(t, desktop, sentSubject, 1)[0]
			mailAppMailboxStatus(t, other, "Sent", 0, 0)
			checkStockRecovery(userMail7AfterDelivery)
		}

		// The CLI's verifier replacement revokes the old credential for fresh connections.
		replacement := installMailAppCredential(t, primary.Mail)
		refused := dialMailAppImap(t, ctx, imapAddress)
		var imapReply *imap.Error
		if err := refused.Login(sidecar.MailLocalCredentialUser, secret).Wait(); !errors.As(err, &imapReply) ||
			imapReply.Type != imap.StatusResponseTypeNo || imapReply.Code != imap.ResponseCodeAuthenticationFailed {
			t.Fatalf("IMAP login with the replaced credential: %v", err)
		}
		oldSubmission := dialMailAppSubmission(t, ctx, submissionAddress)
		var smtpReply *textproto.Error
		if err := oldSubmission.Auth(auth); !errors.As(err, &smtpReply) || smtpReply.Code != 535 {
			t.Fatalf("submission auth with the replaced credential: %v", err)
		}
		trash, err := desktop.Select("Trash", nil).Wait()
		if err != nil || trash.NumMessages != 1 || trash.UIDValidity == 0 {
			t.Fatalf("desktop's Trash before restart: %+v, %v", trash, err)
		}
		trashUid := mailAppSearchSubject(t, desktop, subject, 1)[0]
		if fullJourney {
			checkMailAppReplacement(t, ctx, imapAddress, submissionAddress, replacement, subject, secondarySubject)
			checkStockRecovery(userMail7AfterReplacement)
		}
		desktop.Close()
		other.Close()
		refused.Close()
		oldSubmission.Close()
		stop()

		oldDesktop := primary.Reader.Sidecar()
		if err := primary.Reader.Restart(ctx); err != nil {
			t.Fatal(err)
		}
		if primary.Reader.Sidecar() == oldDesktop {
			t.Fatal("the desktop did not reopen its enrolled sidecar")
		}
		world.socketsLock.Lock()
		delete(world.socketsStarted, primary.Reader)
		world.socketsLock.Unlock()
		primary.Mail, err = world.StartMail(ctx, primary.Reader, false, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		awaitMailAppPage(t, ctx, primary.Mail, mailSettings, sidecar.MailFolderSent, sentSubject, false, false)
		restarted, stopRestarted := startDaemon()
		defer stopRestarted()
		imapAddress, _ = startMailAppListeners(t, restarted)
		desktop = dialMailAppImap(t, ctx, imapAddress)
		if err := desktop.Login(sidecar.MailLocalCredentialUser, replacement).Wait(); err != nil {
			t.Fatalf("restored desktop login: %v", err)
		}
		afterRestart, err := desktop.Select("Trash", nil).Wait()
		if err != nil || afterRestart.UIDValidity != trash.UIDValidity || afterRestart.NumMessages != 1 {
			t.Fatalf("desktop's Trash after restart: %+v, %v", afterRestart, err)
		}
		if reopenedUid := mailAppSearchSubject(t, desktop, subject, 1)[0]; reopenedUid != trashUid {
			t.Fatalf("trash message UID changed after restart: %d -> %d", trashUid, reopenedUid)
		}
		mailAppMailboxStatus(t, desktop, "INBOX", 1, 1)
		mailAppMailboxStatus(t, desktop, "Sent", 1, 1)
		phoneInbox := awaitMailAppPage(t, ctx, phoneMail, mailSettings, sidecar.MailFolderInbox, sentSubject, false, false)
		if fullJourney {
			trashMessages, err := desktop.Fetch(imap.UIDSetNum(trashUid), &imap.FetchOptions{Flags: true}).Collect()
			if err != nil || len(trashMessages) != 1 || !slices.Contains(trashMessages[0].Flags, imap.FlagSeen) ||
				!slices.Contains(trashMessages[0].Flags, imap.FlagFlagged) {
				t.Fatalf("desktop's saved Trash flags: messages=%d, err=%v", len(trashMessages), err)
			}
			reopenedSent, err := desktop.Select("Sent", nil).Wait()
			if err != nil || reopenedSent.UIDValidity != sentValidity || reopenedSent.NumMessages != 1 {
				t.Fatalf("desktop's Sent after restart: %+v, %v", reopenedSent, err)
			}
			if reopenedUid := mailAppSearchSubject(t, desktop, sentSubject, 1)[0]; reopenedUid != sentUid {
				t.Fatalf("sent message UID changed after restart: %d -> %d", sentUid, reopenedUid)
			}
			mailAppMailboxStatus(t, phoneImap, "INBOX", 1, 1)
			mailAppMailboxStatus(t, phoneImap, "Trash", 1, 0)
			if !bytes.Equal(phoneInbox.Entry.GetId(), inboxEntry.Entry.GetId()) {
				t.Fatal("the phone's SMTP delivery identity changed after the desktop restart")
			}
			other = dialMailAppImap(t, ctx, imapAddress)
			if err := other.Login(sidecar.MailLocalCredentialUser, otherSecret).Wait(); err != nil {
				t.Fatalf("restored second account login: %v", err)
			}
			mailAppMailboxStatus(t, other, "INBOX", 1, 1)
			mailAppMailboxStatus(t, other, "Sent", 0, 0)
			checkStockRecovery(userMail7AfterRestart)
		}
		if run != nil {
			run.finish(t, world)
		}
	})
}

const (
	userMail7AfterDelivery    = "after the phone verified the SMTP delivery"
	userMail7AfterReplacement = "after the desktop credential was replaced"
	userMail7AfterRestart     = "after the desktop mailbox restarted"
)

type userMail7Qualification struct {
	seed       string
	chaos      bool
	checkpoint string
	faults     int
	completed  bool
}

func readUserMail7Qualification(t *testing.T) *userMail7Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || os.Getenv("SIDECAR_E2E_VARIANT") != "hosted" ||
		(chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("MAIL-7 scheduling requires the hosted stack variant, an explicit chaos mode, and a canonical decimal seed")
	}
	checkpoints := [...]string{userMail7AfterDelivery, userMail7AfterReplacement, userMail7AfterRestart}
	return &userMail7Qualification{seed: seedText, chaos: chaos == "1", checkpoint: checkpoints[seed%uint64(len(checkpoints))]}
}

// Uses the same admitted phone to read the submitted message's signed mailbox file through an EVS outage.
func (run *userMail7Qualification) checkRecovery(t testing.TB, ctx context.Context, world *World, phone *sidecart3.T3Device,
	mailboxId sidecar.Id, inbox *sidecar.MailViewEntry, delivered *sidecar.MailReadResult, payload []byte) {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	if run.faults != 0 || block.RunCount() != 1 {
		t.Fatal("MAIL-7 expected an EVS fixture with no prior outages")
	}
	id, err := sidecar.IdFromBytes(inbox.Entry.GetId())
	if err != nil || id == (sidecar.Id{}) || mailboxId == (sidecar.Id{}) || inbox.RepoId != mailboxId || delivered.RepoId != mailboxId ||
		!bytes.Equal(delivered.Entry.GetId(), id.Bytes()) || delivered.Entry.GetTime() != inbox.Entry.GetTime() {
		t.Fatalf("the signed read must address the original phone INBOX delivery: %v", err)
	}
	reader := phone.Sidecar()
	identity, evs := reader.Identity(), reader.EvsClient()
	if identity == nil || evs == nil {
		t.Fatal("the phone had no enrolled EVS client")
	}
	checkReader := func() {
		t.Helper()
		current := phone.Sidecar().Identity()
		if phone.Sidecar() != reader || current == nil || current.SidecarId != identity.SidecarId ||
			!reader.Admitted() || reader.EvsClient() != evs || !worldEvsAccess(phone, mailboxId).Rights.Has(sidecar.AclEvsRead) {
			t.Fatal("the same admitted phone must retain access to the private mailbox")
		}
	}
	checkReader()
	path := sidecar.MailMessagePath(sidecar.MailYearMonthOf(inbox.Entry.GetTime()), id)
	repo := evs.Repo(mailboxId)
	const maxMailBytes = 128 << 10
	var before bytes.Buffer
	openCtx, stopOpen := context.WithTimeout(ctx, 20*time.Second)
	signed, err := repo.ReadHead(openCtx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: maxMailBytes}, &before)
	stopOpen()
	if err != nil || signed == nil || signed.Path != path || signed.RefId == (sidecar.Id{}) || signed.PushId == (sidecar.Id{}) ||
		signed.SignerSidecarId == (sidecar.Id{}) || signed.Version == 0 || signed.CommitVersion == 0 || !bytes.HasSuffix(before.Bytes(), payload) {
		t.Fatalf("the phone did not read the signed file for the original SMTP payload %s: %v", run.checkpoint, err)
	}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		checkReader()
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var wire bytes.Buffer
		file, err := repo.ReadVersion(readCtx, &sidecar.EvsReadArgs{
			RefId: &signed.RefId, Path: path, Version: signed.Version, Fresh: true, MaxByteCount: maxMailBytes,
		}, &wire)
		return file, wire.Bytes(), err
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private EVS block: %v", err)
	}
	file, wire, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if file != nil || len(wire) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the phone did not see a retryable EVS 503 with zero mail bytes %s: %v", run.checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != 1 {
		t.Fatal("EVS did not stay stopped through the phone's failed read")
	}
	t.Logf("MAIL-7 seed %s saw a retryable EVS 503 with zero mail bytes %s", run.seed, run.checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private EVS block on the same stores: %v", err)
	}
	if block.RunCount() != 2 {
		t.Fatal("the private EVS block did not start exactly one replacement")
	}
	file, wire, err = read()
	if err != nil || file == nil || file.Path != path || file.RefId != signed.RefId || file.PushId != signed.PushId ||
		file.Version != signed.Version || file.CommitVersion != signed.CommitVersion || file.SignerSidecarId != signed.SignerSidecarId ||
		!bytes.Equal(wire, before.Bytes()) {
		t.Fatalf("the phone did not recover the same signed SMTP delivery %s: %v", run.checkpoint, err)
	}
	run.faults++
	t.Logf("MAIL-7 seed %s recovered the same signed SMTP delivery on the admitted phone %s", run.seed, run.checkpoint)
}

func (run *userMail7Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	want := 0
	if run.chaos {
		want = 1
	}
	if run.faults != want || world.Block(WorldBlockEvs).RunCount() != 1+want {
		t.Fatalf("MAIL-7 verified %d EVS outages, want %d", run.faults, want)
	}
	run.completed = true
}

func (run *userMail7Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !run.completed {
		t.Fatal("MAIL-7 did not complete its stock qualification")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MAIL-7","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		run.seed, run.chaos, run.faults)
}

// The phone stars the read message and marks it unread before the desktop opens it again.
func flagMailAppMessage(
	t testing.TB, ctx context.Context, settings *WorldMailSettings,
	desktop, phone *imapclient.Client, desktopMail *sidecar.MailClient,
	desktopUid imap.UID, subject, body string,
) {
	t.Helper()
	if _, err := phone.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	mailAppMailboxStatus(t, phone, "INBOX", 1, 0)
	phoneUid := mailAppSearchSubject(t, phone, subject, 1)[0]
	if err := phone.Store(imap.UIDSetNum(phoneUid), &imap.StoreFlags{
		Op:    imap.StoreFlagsSet,
		Flags: []imap.Flag{imap.FlagFlagged},
	}, nil).Close(); err != nil {
		t.Fatalf("flagging the message and marking it unread on the phone: %v", err)
	}
	awaitMailAppPage(t, ctx, desktopMail, settings, sidecar.MailFolderInbox, subject, false, false)
	mailAppMailboxStatus(t, desktop, "INBOX", 1, 1)
	if _, err := desktop.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	found, err := desktop.UIDSearch(&imap.SearchCriteria{
		Header:  []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: subject}},
		Flag:    []imap.Flag{imap.FlagFlagged},
		NotFlag: []imap.Flag{imap.FlagSeen},
	}, nil).Wait()
	if err != nil || !slices.Equal(found.AllUIDs(), []imap.UID{desktopUid}) {
		t.Fatalf("the desktop did not find the phone's flagged unread message: %+v, %v", found, err)
	}
	readSection := &imap.FetchItemBodySection{}
	messages, err := desktop.Fetch(imap.UIDSetNum(desktopUid), &imap.FetchOptions{
		Flags: true, BodySection: []*imap.FetchItemBodySection{readSection},
	}).Collect()
	if err != nil || len(messages) != 1 || !slices.Contains(messages[0].Flags, imap.FlagSeen) ||
		!slices.Contains(messages[0].Flags, imap.FlagFlagged) || !bytes.Contains(messages[0].FindBodySection(readSection), []byte(body)) {
		t.Fatalf("reading the phone's flagged message on the desktop: messages=%d, err=%v", len(messages), err)
	}
}

// Moves the selected INBOX message to Trash and checks the IMAP session's updated count.
func trashMailAppMessage(t testing.TB, client *imapclient.Client, uid imap.UID) {
	t.Helper()
	if err := client.Store(imap.UIDSetNum(uid), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}, Silent: true}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Expunge().Close(); err != nil {
		t.Fatalf("expunging the inbox copy: %v", err)
	}
	if selected := client.Mailbox(); selected == nil || selected.NumMessages != 0 {
		t.Fatalf("client still shows the message in the selected inbox: %+v", selected)
	}
	mailAppMailboxStatus(t, client, "INBOX", 0, 0)
}

// The phone restores the same starred message to INBOX, then moves it back to Trash.
func restoreMailAppMessage(
	t testing.TB, ctx context.Context, settings *WorldMailSettings,
	desktop, phone *imapclient.Client, desktopMail *sidecar.MailClient, original *sidecar.MailViewEntry,
) {
	t.Helper()
	subject := original.Entry.GetSubject()
	mailAppMailboxStatus(t, phone, "INBOX", 0, 0)
	if _, err := phone.Select("Trash", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	phoneTrashUid := mailAppSearchSubject(t, phone, subject, 1)[0]
	if err := phone.Store(imap.UIDSetNum(phoneTrashUid), &imap.StoreFlags{
		Op:    imap.StoreFlagsDel,
		Flags: []imap.Flag{imap.FlagDeleted},
	}, nil).Close(); err != nil {
		t.Fatalf("restoring the message from Trash on the phone: %v", err)
	}
	restored := awaitMailAppPage(t, ctx, desktopMail, settings, sidecar.MailFolderInbox, subject, true, false)
	if !bytes.Equal(restored.Entry.GetId(), original.Entry.GetId()) || !restored.Flags.Flagged {
		t.Fatal("restoring the message changed its mailbox identity or star flag")
	}
	mailAppMailboxStatus(t, desktop, "INBOX", 1, 0)
	mailAppMailboxStatus(t, desktop, "Trash", 0, 0)
	if _, err := phone.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	phoneUid := mailAppSearchSubject(t, phone, subject, 1)[0]
	trashMailAppMessage(t, phone, phoneUid)
	awaitMailAppPage(t, ctx, desktopMail, settings, sidecar.MailFolderTrash, subject, true, true)
	mailAppMailboxStatus(t, desktop, "INBOX", 0, 0)
}

// Checks that a configured off-loopback address requires TLS before the native listener binds.
func checkMailAppLocalTlsPolicy(t testing.TB) {
	t.Helper()
	for _, service := range []sidecar.DaemonLocalService{sidecar.DaemonLocalImap, sidecar.DaemonLocalSubmission} {
		listener, err := sidecar.DaemonLocalListen(&sidecar.DaemonLocalListenArgs{
			Service: service,
			Listen:  []string{"192.0.2.1"},
		})
		if listener != nil {
			listener.Close()
		}
		if listener != nil || !errors.Is(err, sidecar.ErrDaemonLocalPlaintext) {
			t.Fatalf("%s accepted an off-loopback listener without TLS: %v", service, err)
		}
	}
}

// Checks that the second account cannot submit a message with the first account's From address.
func checkMailAppSubmissionScope(t testing.TB, ctx context.Context, submissionAddress string, other *imapclient.Client, otherSecret, primaryAddress, otherAddress string) {
	t.Helper()
	const subject = "Room reservation from the wrong account"
	submission := dialMailAppSubmission(t, ctx, submissionAddress)
	if err := submission.Auth(smtp.PlainAuth("", sidecar.MailLocalCredentialUser, otherSecret, "127.0.0.1")); err != nil {
		t.Fatalf("authenticating the second account to submission: %v", err)
	}
	message := worldMailMessageBytes(primaryAddress, otherAddress, subject, "wrong-account@desktop-mail.example", "The reservation is held.")
	var smtpReply *textproto.Error
	if err := submitMailAppMessage(t, submission, otherAddress, otherAddress, message); !errors.As(err, &smtpReply) || smtpReply.Code != 553 {
		t.Fatalf("the second account used the first account's From address: %v", err)
	}
	if err := submission.Quit(); err != nil {
		t.Fatal(err)
	}
	mailAppMailboxStatus(t, other, "Sent", 0, 0)
	mailAppSearchSubject(t, other, subject, 0)
}

// Opens fresh IMAP and SMTP sessions with the replacement credential and checks the selected account.
func checkMailAppReplacement(t testing.TB, ctx context.Context, imapAddress, submissionAddress, credential, subject, otherSubject string) {
	t.Helper()
	desktop := dialMailAppImap(t, ctx, imapAddress)
	defer desktop.Close()
	if err := desktop.Login(sidecar.MailLocalCredentialUser, credential).Wait(); err != nil {
		t.Fatalf("IMAP login with the replacement credential: %v", err)
	}
	submission := dialMailAppSubmission(t, ctx, submissionAddress)
	if err := submission.Auth(smtp.PlainAuth("", sidecar.MailLocalCredentialUser, credential, "127.0.0.1")); err != nil {
		t.Fatalf("submission auth with the replacement credential: %v", err)
	}
	if err := submission.Quit(); err != nil {
		t.Fatal(err)
	}
	if _, err := desktop.Select("Trash", nil).Wait(); err != nil {
		t.Fatalf("selecting Trash with the replacement credential: %v", err)
	}
	mailAppSearchSubject(t, desktop, subject, 1)
	mailAppSearchSubject(t, desktop, otherSubject, 0)
}

// Draws an app credential and stores its verifier using the same operation as the CLI.
func installMailAppCredential(t testing.TB, client *sidecar.MailClient) string {
	t.Helper()
	credential, err := client.LocalCredential()
	if err != nil {
		t.Fatal(err)
	}
	secret, err := sidecar.NewMailLocalCredentialSecret(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := credential.Install(secret.Verifier); err != nil {
		t.Fatal(err)
	}
	return secret.Text
}

// Starts the stock daemon services and checks their loopback-only binding.
func startMailAppListeners(t testing.TB, daemon *sidecar.Daemon) (string, string) {
	t.Helper()
	imapStatus, err := daemon.MailImap().Start()
	if err != nil || len(imapStatus.Addresses) != 1 || imapStatus.LanExposed {
		t.Fatalf("desktop IMAP listener: %+v, %v", imapStatus, err)
	}
	submissionStatus, err := daemon.MailSubmission().Start()
	if err != nil || len(submissionStatus.Addresses) != 1 || submissionStatus.LanExposed {
		t.Fatalf("desktop submission listener: %+v, %v", submissionStatus, err)
	}
	return imapStatus.Addresses[0], submissionStatus.Addresses[0]
}

// Serves the phone's production IMAP account on private TCP with its own device certificate.
func openMailAppPhoneImap(t testing.TB, ctx context.Context, phone *sidecar.Sidecar, mail *sidecar.MailClient) (*imapclient.Client, func()) {
	t.Helper()
	const host = "127.0.0.1"
	secret := installMailAppCredential(t, mail)
	account, ok := mail.ImapAccount()
	if !ok {
		t.Fatal("the phone's mail account is unavailable")
	}
	certificate, err := phone.TlsDeviceCertificate([]string{host})
	if err != nil || certificate == nil || len(certificate.Certificate) == 0 {
		t.Fatalf("getting the phone's device certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	server, err := sidecar.NewMailImapServer(ctx, &sidecar.MailImapServerArgs{
		Accounts: func() []*sidecar.MailImapAccount { return []*sidecar.MailImapAccount{account} },
	})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	tlsListener := tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{*certificate}, MinVersion: tls.VersionTLS12})
	done := make(chan error, 1)
	go func() { done <- server.Serve(tlsListener) }()
	stop := sync.OnceFunc(func() {
		tlsListener.Close()
		server.Close()
		if err := <-done; err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("closing the phone's TLS IMAP server: %v", err)
		}
	})
	t.Cleanup(stop)
	conn := tls.Client(dialMailApp(t, ctx, listener.Addr().String()), &tls.Config{
		RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS12,
	})
	if err := conn.HandshakeContext(ctx); err != nil {
		stop()
		t.Fatalf("authenticating the phone's private TLS server: %v", err)
	}
	client := imapclient.New(conn, nil)
	if err := client.Login(sidecar.MailLocalCredentialUser, secret).Wait(); err != nil {
		client.Close()
		stop()
		t.Fatalf("logging in to the phone's TLS mailbox: %v", err)
	}
	return client, func() {
		client.Close()
		stop()
	}
}

// Opens one connection and ties its lifetime to the scenario's context.
func dialMailApp(t testing.TB, ctx context.Context, address string) net.Conn {
	t.Helper()
	dialer := &net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	t.Cleanup(func() { stop(); conn.Close() })
	return conn
}

// Opens a normal IMAP client on the test daemon's loopback listener.
func dialMailAppImap(t testing.TB, ctx context.Context, address string) *imapclient.Client {
	t.Helper()
	client := imapclient.New(dialMailApp(t, ctx, address), nil)
	t.Cleanup(func() { client.Close() })
	return client
}

// Opens a normal SMTP client on the test daemon's loopback listener.
func dialMailAppSubmission(t testing.TB, ctx context.Context, address string) *smtp.Client {
	t.Helper()
	client, err := smtp.NewClient(dialMailApp(t, ctx, address), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

// Sends an SMTP transaction and returns the reply to the end of DATA for the caller to assert.
func submitMailAppMessage(t testing.TB, client *smtp.Client, from, to string, message []byte) error {
	t.Helper()
	if err := client.Mail(from); err != nil {
		t.Fatal(err)
	}
	if err := client.Rcpt(to); err != nil {
		t.Fatal(err)
	}
	data, err := client.Data()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := data.Write(message); err != nil {
		t.Fatal(err)
	}
	return data.Close()
}

// Returns the UIDs for one subject after checking the selected folder's exact match count.
func mailAppSearchSubject(t testing.TB, client *imapclient.Client, subject string, count int) []imap.UID {
	t.Helper()
	result, err := client.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: subject}}}, nil).Wait()
	if err != nil {
		t.Fatalf("searching for %q: %v", subject, err)
	}
	uids := result.AllUIDs()
	if len(uids) != count {
		t.Fatalf("searching for %q found %v, want %d matches", subject, uids, count)
	}
	return uids
}

// Checks the folder's message and unread counts over IMAP.
func mailAppMailboxStatus(t testing.TB, client *imapclient.Client, folder string, messages, unseen uint32) {
	t.Helper()
	status, err := client.Status(folder, &imap.StatusOptions{NumMessages: true, NumUnseen: true}).Wait()
	if err != nil || status.NumMessages == nil || status.NumUnseen == nil {
		t.Fatalf("asking for %s message and unread counts: %+v, %v", folder, status, err)
	}
	if *status.NumMessages != messages || *status.NumUnseen != unseen {
		t.Fatalf("%s contains %d messages, %d unread, want %d messages, %d unread", folder, *status.NumMessages, *status.NumUnseen, messages, unseen)
	}
}

// Waits for the native mailbox reader to see exactly one entry in the expected read and Trash state.
func awaitMailAppPage(t testing.TB, ctx context.Context, client *sidecar.MailClient, settings *WorldMailSettings, folder sidecar.MailFolder, subject string, seen, trash bool) *sidecar.MailViewEntry {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		page, err := client.List(ctx, &sidecar.MailListArgs{Folder: folder, Limit: 2})
		if err == nil && len(page.Entries) == 1 && page.Next == nil && page.Unreadable == 0 {
			entry := page.Entries[0]
			if entry.Entry.GetSubject() == subject && entry.Flags.Seen == seen && entry.Flags.Trash == trash {
				return entry
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("mail view did not converge to a single %q in folder %d, seen=%t, trash=%t: %+v, %v (%v)", subject, folder, seen, trash, page, err, ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// MAIL-5 covers the hosted shared inbox with separately enrolled Team members.
func TestE2eUserMail5(t *testing.T) {
	if variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant != "" && variant != "hosted" {
		t.Skipf("the MAIL-5 %s fixture is pending", variant)
	}
	qualification := readUserMail5Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserMailGroup(t, true, qualification)
}
