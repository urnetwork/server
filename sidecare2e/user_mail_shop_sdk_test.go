//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The hosted shop's mail and vault as seen from a newly consented SDK phone.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// The hosted shop checkout includes the native burner flow and the enrolled
// SDK phone's vault and order search.
func TestE2eUserMail2(t *testing.T) {
	if os.Getenv("SIDECAR_E2E_VARIANT") == "store" {
		runUserMail2Store(t)
		return
	}
	stock := readUserMail2StockRun(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runUserMailShopSdk(t, stock)
}

// Before admission a new phone holds no vault entries. After admission the
// same app opens both site records and finds the received order by its body.
func TestE2eMailShopVerifiesWithBurnerCodeSdk(t *testing.T) {
	runUserMailShopSdk(t, nil)
}

// Runs the private checkout and SDK checks in a single test environment.
func runUserMailShopSdk(t *testing.T, stock *userMail2StockRun) {
	t.Helper()
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MAIL-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
			joinUserMailWorld(closing, settings)
		})
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		if stock != nil {
			stock.start(t, world)
		}
		const ordinarySubject = "Your personal inbox receipt"
		mailbox := openUserMailInbox(ctx, t, world, "sdk-shop-mail", ordinarySubject, "A delivery to Sam's regular address.")
		for _, device := range mailbox.Network.Clients {
			writer, err := device.EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			if err := device.Sidecar().BindSearchWrites(writer); err != nil {
				t.Fatal(err)
			}
		}
		checkout := runUserMailShopSignup(t, ctx, world, mailbox, ordinarySubject)
		burnerAddress := checkout.order.Read.Entry.GetAddress()
		stock.interruptMxAt(t, ctx, world, mailbox, burnerAddress, userMail2AfterCheckout)
		phone := openUserSdkPhone(ctx, t, space, mailbox.Network.NetworkId, mailbox.Network.OwnerUserId, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer phone.close(t)
		mail := phone.app.GetMail()
		if mail == nil {
			t.Fatal("the enrolled SDK phone has no mail view")
		}
		refusal := userMailShopSdkVault(t, ctx, mail)
		if refusal.Ok || refusal.Entries != nil || (refusal.Code != "MAIL_NOT_CONSENTED" && refusal.Code != "MAIL_NO_MAILBOX" && refusal.Code != "MAIL_UNAVAILABLE") {
			t.Fatalf("the unadmitted app did not refuse the vault, code %q", refusal.Code)
		}
		t.Logf("the new SDK phone's vault call was refused before signed admission with %s", refusal.Code)
		userFindAdmitPhone(ctx, t, mailbox.Reader, phone.app)
		core := phone.app.Core()
		acl := requireUserMailShopConsent(t, core, mailbox)
		t.Log("the SDK phone verified Sam's signed admission and mailbox read right")
		awaitUserMailShopSdkMail(t, ctx, core)
		replica := core.MemberReplica()
		if replica == nil {
			t.Fatal("the consented SDK phone did not start its member replica")
		}
		requireUserMailShopSignedEntries(t, ctx, core, replica.Evs(), mailbox, acl, checkout.entries)
		t.Log("the SDK phone independently opened both signed site records")
		vault := userMailShopSdkVault(t, ctx, mail)
		if !vault.Ok || vault.Entries == nil || vault.Entries.Len() != len(checkout.entries) {
			t.Fatalf("the admitted phone's bound SDK vault did not show both entries, code %q", vault.Code)
		}
		requireUserMailShopSdkVault(t, vault.Entries, checkout.entries)
		t.Log("the consented SDK phone read both saved site entries")
		stock.interruptMxAt(t, ctx, world, mailbox, burnerAddress, userMail2AfterVault)

		search := phone.app.GetSearch()
		if search == nil {
			t.Fatal("the consented SDK phone has no search view")
		}
		search.SetForeground(true)
		search.SetConditions(true, true, false)
		repoId, err := sdk.IdFromBytes(mailbox.MailboxId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		repos := sdk.NewIdList()
		repos.Add(repoId)
		request := &sdk.SidecarSearchQuery{Text: checkout.orderWord, Scope: sdk.SidecarSearchScopeLatest, RepoIds: repos,
			Remote: sdk.SidecarSearchRemoteOff}
		var hits []*sdk.SidecarSearchHit
		awaitPassiveVaultT3(t, ctx, "the shop's order in the phone's local mail search", func(ctx context.Context) (bool, error) {
			hits = readUserFindResults(ctx, t, search, request)
			return len(hits) != 0, nil
		})
		requireUserMailShopOrderHit(t, ctx, core, mailbox.MailboxId, checkout.order, hits)
		stock.interruptMxAt(t, ctx, world, mailbox, burnerAddress, userMail2AfterSearch)
		if stock != nil {
			stock.verify(t, ctx, world, mailbox, replica.Evs(), acl, checkout, hits[0])
		}
		if stock != nil && stock.pending != nil {
			closing.Effects().Did(userMail1ListEffect, stock.pending.messageId)
		}
		closeUserMail2(closing, world, mailbox, checkout, vault.Entries)
		closing.finish(ctx, t)
	})
}

// What the sign-up did and showed: the shop's two messages once each, and what Sam saved on his phone's screen and in
// no store, log or wire in the clear.
func closeUserMail2(closing *caseClose, world *World, mailbox *worldSmokeMailbox, checkout *userMailShopResult, entries *sdk.SidecarVaultEntryList) {
	const shop = "notebook-shop.example"
	for _, name := range []string{"verify", "order"} {
		closing.Effects().Did(userMail1ListEffect, name+"@"+shop)
	}
	closing.Effects().Read(userMail1ListEffect, userMailListed(mailbox.Mail, sidecar.MailFolderAll, checkout.order.Read.Entry.GetAddress()))

	shown := []string{}
	for index := range entries.Len() {
		entry := entries.Get(index)
		shown = append(shown, entry.Title, entry.Address, entry.Password, entry.Notes)
	}
	closing.Screens().Showed("Sam's phone", "the saved sites", strings.Join(shown, "\n"))
	closing.Screens().Says("Sam's phone", "the saved sites", "https://"+shop+"/signup", "https://binder-shop.example/account")
	order := strings.TrimSpace(checkout.order.Read.Text)
	closing.Screens().Showed("Sam's laptop", "the order", order)
	closing.Screens().Says("Sam's laptop", "the order", checkout.orderWord)

	const replaced = "a password the shop no longer takes"
	closing.settings.Privacy.UnshownKindReasons[replaced] = "the app shows a site's current password, and the earlier ones stay in its entry"
	capture := world.T3().Net().Capture()
	closing.Plant(capture, "the shop's order", order)
	for _, entry := range checkout.entries {
		closing.Plant(capture, "a saved password", entry.GetPassword())
		closing.Plant(capture, "a site's note", entry.GetNotes())
		for _, password := range entry.GetPasswordHistory() {
			closing.Plant(capture, replaced, password)
		}
	}
	leaveOutUserMailReads(closing)
}

const (
	userMail2AfterCheckout = "after the native checkout"
	userMail2AfterVault    = "after the SDK vault read"
	userMail2AfterSearch   = "after the SDK order search"
	userMail2ReceiptTitle  = "Your notebook shop recovery receipt"
)

type userMail2StockRun struct {
	seed       uint64
	chaos      bool
	checkpoint string

	privacy   *sidecartest.PrivacyCapture
	pending   *userMail2RecoveryDelivery
	faults    int
	completed bool
}

type userMail2RecoveryDelivery struct {
	delivery  *WorldMailDelivery
	messageId string
	body      string
}

func readUserMail2StockRun(t *testing.T) *userMail2StockRun {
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
		t.Fatal("MAIL-2 scheduling requires the hosted stack variant, an explicit chaos mode, and a canonical decimal seed")
	}
	checkpoints := [...]string{userMail2AfterCheckout, userMail2AfterVault, userMail2AfterSearch}
	return &userMail2StockRun{seed: seed, chaos: chaos == "1", checkpoint: checkpoints[seed%uint64(len(checkpoints))]}
}

func (run *userMail2StockRun) start(t testing.TB, world *World) {
	t.Helper()
	run.privacy = sidecartest.NewPrivacyCapture()
	run.pending = nil
	run.faults, run.completed = 0, false
	userFindCaptureEvs(t, world, run.privacy)
}

// The stock runner accepts a marker only after the whole journey and its teardown pass.
func (run *userMail2StockRun) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	want := 0
	if run.chaos {
		want = 1
	}
	if !run.completed || run.faults != want {
		t.Fatalf("MAIL-2 completed=%t and verified %d MX interruptions, want %d", run.completed, run.faults, want)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MAIL-2","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(run.seed, 10), run.chaos, run.faults)
}

// The sender sees the MX interruption and retains the undelivered receipt for retry.
func (run *userMail2StockRun) interruptMxAt(t testing.TB, ctx context.Context, world *World, mailbox *worldSmokeMailbox, address, checkpoint string) {
	t.Helper()
	if run == nil || !run.chaos || run.checkpoint != checkpoint {
		return
	}
	if run.pending != nil {
		t.Fatal("MAIL-2 already interrupted the recovery receipt's delivery")
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	settings := DefaultWorldMailSettings()
	_, domain, ok := strings.Cut(address, "@")
	if !ok {
		t.Fatal("the delivered order did not name the burner domain")
	}
	receiver := mailbox.Network.Clients[1]
	key, err := receiver.Sidecar().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	dns, err := world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
	if err != nil {
		t.Fatalf("resolve the original burner's private MX and TLSA: %v", err)
	}
	const sender = "receipts@notebook-shop.example"
	messageId := "mx-recovery-" + strconv.FormatUint(run.seed, 10) + "@notebook-shop.example"
	body := "Your pickup reference is " + run.privacy.CanaryText("recovery receipt body") + "."
	delivery := &WorldMailDelivery{Dns: dns, From: sender, To: []string{address},
		Message: worldMailMessageBytes(sender, address, userMail2ReceiptTitle, messageId, body)}
	requireUserMail2RecoveryCount(t, ctx, mailbox, address, messageId, nil)

	block := world.Block(WorldBlockMxedge)
	if block.RunCount() != 1 {
		t.Fatal("the private MX edge was restarted before the scheduled interruption")
	}
	target := netip.AddrPortFrom(world.settings.LbAddress, worldMailPort)
	listener, err := netip.ParseAddrPort(block.DirectAddress(worldMailPort))
	if err != nil || !listener.Addr().IsLoopback() {
		t.Fatal("the private MX edge has no loopback SMTP listener")
	}
	requireUserMail1MxGreeting(t, ctx, world, target, dns.MxHost, settings)
	if err := world.Stop(WorldBlockMxedge); err != nil {
		t.Fatalf("stop the private MX edge: %v", err)
	}
	probeCtx, stopProbe := context.WithTimeout(ctx, 5*time.Second)
	conn, err := (&net.Dialer{}).DialContext(probeCtx, "tcp", listener.String())
	stopProbe()
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("the stopped private MX listener did not refuse fresh TCP: %v", err)
	}
	if err := world.DeliverMail(ctx, delivery, settings); err == nil || err.Error() != WorldBlockMxedge+" is stopped behind the lb" {
		t.Fatalf("the synthetic delivery did not observe the stopped MX edge: %v", err)
	}
	requireUserMail2RecoveryCount(t, ctx, mailbox, address, messageId, nil)
	t.Logf("MAIL-2 seed %d observed TCP refusal and no delivered receipt while the private MX edge was stopped %s", run.seed, checkpoint)

	if err := world.Start(WorldBlockMxedge); err != nil {
		t.Fatalf("restart the private MX edge on its original stores: %v", err)
	}
	if block.RunCount() != 2 {
		t.Fatal("the private MX edge did not start exactly one replacement")
	}
	requireUserMail1MxGreeting(t, ctx, world, target, dns.MxHost, settings)
	run.pending = &userMail2RecoveryDelivery{delivery: delivery, messageId: messageId, body: body}
}

// The successful retry follows the original order search, preserving its mailbox corpus.
func (pending *userMail2RecoveryDelivery) verify(t testing.TB, ctx context.Context, world *World, mailbox *worldSmokeMailbox,
	phoneEvs *sidecar.EvsClient, acl *sidecar.AclState) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	settings := DefaultWorldMailSettings()
	delivery := pending.delivery
	address := delivery.To[0]
	requireUserMail2RecoveryCount(t, ctx, mailbox, address, pending.messageId, nil)
	if err := world.DeliverMail(ctx, delivery, settings); err != nil {
		t.Fatalf("the same synthetic receipt did not secure SMTP 250 after MX recovery: %v", err)
	}
	received, err := world.AwaitMailMessage(ctx, mailbox.Reader, mailbox.Mail, userMail2ReceiptTitle, nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	worldSmokeMailCheck(t, mailbox.Reader, received, delivery.From, pending.messageId, pending.body, sidecar.MailTrustUntrusted)
	requireUserMail2RecoveryCount(t, ctx, mailbox, address, pending.messageId, received)
	id, err := sidecar.IdFromBytes(received.Read.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	path := sidecar.MailMessagePath(sidecar.MailYearMonthOf(received.Read.Entry.GetTime()), id)
	expected := readUserMail2Recovery(t, ctx, mailbox.Reader.Sidecar().EvsClient(), mailbox.MailboxId, path, delivery.Message)
	independent := readUserMail2Recovery(t, ctx, phoneEvs, mailbox.MailboxId, path, delivery.Message)
	if independent.RefId != expected.RefId || independent.PushId != expected.PushId || independent.Version != expected.Version ||
		independent.CommitVersion != expected.CommitVersion || independent.SignerSidecarId != expected.SignerSidecarId ||
		!acl.ConsentedFor(independent.SignerSidecarId, mailbox.Reader.MemberId) {
		t.Fatal("the enrolled SDK phone did not verify the same consented writer's signed recovery receipt")
	}
}

func requireUserMail2RecoveryCount(t testing.TB, ctx context.Context, mailbox *worldSmokeMailbox, address, messageId string, received *WorldMailMessage) {
	t.Helper()
	page, err := mailbox.Mail.ListAddress(ctx, address, &sidecar.MailListArgs{Folder: sidecar.MailFolderAll})
	if err != nil || page == nil || page.Next != nil || page.Unreadable != 0 {
		t.Fatalf("list the complete burner mailbox during MX recovery: %v", err)
	}
	count := 0
	for _, entry := range page.Entries {
		if entry.Entry.GetMessageId() != messageId && entry.Entry.GetSubject() != userMail2ReceiptTitle {
			continue
		}
		if received == nil || entry.RepoId != mailbox.MailboxId || entry.Entry.GetAddress() != address ||
			entry.Entry.GetMessageId() != messageId || !bytes.Equal(entry.Entry.GetId(), received.Read.Entry.GetId()) {
			t.Fatal("the burner mailbox listed a premature or different recovery receipt")
		}
		count++
	}
	if received != nil && count != 1 {
		t.Fatalf("the successful receipt retry left %d copies in the burner mailbox, want one", count)
	}
}

func readUserMail2Recovery(t testing.TB, ctx context.Context, evs *sidecar.EvsClient, mailboxId sidecar.Id, path string, payload []byte) *sidecar.EvsFileInfo {
	t.Helper()
	if evs == nil {
		t.Fatal("the recovery reader has no authenticated EVS client")
	}
	var wire bytes.Buffer
	file, err := evs.Repo(mailboxId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: 64 << 10}, &wire)
	if err != nil || file == nil || file.Path != path || file.RefId == (sidecar.Id{}) || file.PushId == (sidecar.Id{}) ||
		file.SignerSidecarId == (sidecar.Id{}) || file.Version == 0 || file.CommitVersion == 0 || !bytes.HasSuffix(wire.Bytes(), payload) {
		t.Fatalf("the signed recovery file did not contain the original SMTP payload: %v", err)
	}
	return file
}

func (run *userMail2StockRun) verify(t testing.TB, ctx context.Context, world *World, mailbox *worldSmokeMailbox,
	phoneEvs *sidecar.EvsClient, acl *sidecar.AclState, checkout *userMailShopResult, hit *sdk.SidecarSearchHit) {
	t.Helper()
	if hit.By != "" || !strings.Contains(checkout.order.Read.Text, checkout.orderWord) || strings.Contains(hit.Title, checkout.orderWord) {
		t.Fatal("the SDK hit did not come from this phone's search for a body-only word")
	}
	if run.chaos {
		if run.pending == nil || world.Block(WorldBlockMxedge).RunCount() != 2 {
			t.Fatal("the full run missed the scheduled MX interruption and restart")
		}
		run.pending.verify(t, ctx, world, mailbox, phoneEvs, acl)
		run.faults++
		t.Logf("MAIL-2 seed %d independently verified the signed receipt sent after its MX interruption %s", run.seed, run.checkpoint)
	} else if run.pending != nil || world.Block(WorldBlockMxedge).RunCount() != 1 {
		t.Fatal("the nightly run interrupted the private MX edge")
	}

	run.privacy.Forbid("order body word and search text", []byte(checkout.orderWord))
	run.privacy.Forbid("order body", []byte(strings.TrimSpace(checkout.order.Read.Text)))
	for _, entry := range checkout.entries {
		run.privacy.Forbid("saved password", []byte(entry.GetPassword()))
		for _, password := range entry.GetPasswordHistory() {
			run.privacy.Forbid("prior password", []byte(password))
		}
		run.privacy.Forbid("site note", []byte(entry.GetNotes()))
		run.privacy.AddSecret("site TOTP secret", entry.GetTotp().GetSecret())
	}
	if run.privacy.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
		t.Fatal("the EVS privacy capture had no requests or responses")
	}
	for _, finding := range run.privacy.Scan() {
		t.Errorf("private EVS exposed %s as %s in %s", finding.Needle, finding.Form, finding.Class)
	}
	run.completed = true
}

// Indexed body matches can be possible hits until the phone opens the signed message.
func requireUserMailShopOrderHit(t testing.TB, ctx context.Context, core *sidecar.Sidecar, mailboxId sidecar.Id,
	order *WorldMailMessage, hits []*sdk.SidecarSearchHit) {
	t.Helper()
	if len(hits) != 1 {
		t.Fatalf("the order word found %d local hits, want one", len(hits))
	}
	hit := hits[0]
	if hit.RepoId == nil || hit.RepoId.String() != mailboxId.String() || order.Read.RepoId != mailboxId {
		t.Fatal("the order hit did not name Sam's mailbox")
	}
	entry := order.Entry.Entry
	month, messageId, ok := sidecar.ParseMailMessagePath(hit.Path)
	if !ok || month != sidecar.MailYearMonthOf(entry.GetTime()) || !bytes.Equal(messageId.Bytes(), entry.GetId()) || hit.Title != entry.GetSubject() || hit.Version <= 0 {
		t.Fatalf("the order hit did not identify the exact received message, path %q, title %q, version %d", hit.Path, hit.Title, hit.Version)
	}
	switch hit.State {
	case sdk.SidecarSearchHitPossible:
		if hit.Snippet != "" {
			t.Fatal("the possible hit showed a snippet from a body it had not opened")
		}
	case sdk.SidecarSearchHitConfirmed, sdk.SidecarSearchHitVerified:
	default:
		t.Fatalf("the order's local hit had unexpected state %q", hit.State)
	}
	mail, err := core.Mail()
	if err != nil {
		t.Fatalf("open the consented phone's mailbox: %v", err)
	}
	read, err := mail.Read(ctx, &sidecar.MailReadArgs{Month: month, Id: messageId})
	if err != nil {
		t.Fatalf("open the search hit through the phone's native mail reader: %v", err)
	}
	opened := &WorldMailMessage{Read: read}
	if read.RepoId != mailboxId || !bytes.Equal(read.Entry.GetId(), entry.GetId()) || read.Entry.GetAddress() != entry.GetAddress() ||
		read.Entry.GetSubject() != entry.GetSubject() || read.Text != order.Read.Text || read.Trust != sidecar.MailTrustUntrusted ||
		opened.Header("Message-ID") != order.Header("Message-ID") || opened.Header("From") != order.Header("From") {
		t.Fatal("the phone's search hit did not open the original order with its exact message identity, burner address and body")
	}
	t.Logf("the phone opened the exact received order from its %s local search hit", hit.State)
}

// The same enrolled app must learn its device consent and mailbox rights from the signed ACL.
func requireUserMailShopConsent(t testing.TB, core *sidecar.Sidecar, mailbox *worldSmokeMailbox) *sidecar.AclState {
	t.Helper()
	identity := core.Identity()
	follower := core.ConfigFollower()
	if identity == nil || !core.Admitted() || follower == nil {
		t.Fatal("the phone is missing verified admission")
	}
	state := follower.VerifiedState()
	if state == nil {
		t.Fatal("the admitted phone has no verified configuration")
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatalf("read the phone's signed vault authorization: %v", err)
	}
	access := acl.EvsAccess(sidecar.AclSidecarSubject(identity.SidecarId), mailbox.MailboxId, sidecar.AclTokenAudienceEvs, time.Now())
	if !acl.ConsentedFor(identity.SidecarId, mailbox.Reader.MemberId) || !access.Rights.Has(sidecar.AclEvsRead) {
		t.Fatal("the admitted phone did not verify consent to read Sam's mailbox")
	}
	return acl
}

// The foreground mail component retries its first unbound pass at the native interval.
func awaitUserMailShopSdkMail(t testing.TB, ctx context.Context, core *sidecar.Sidecar) {
	t.Helper()
	mail, err := core.Mail()
	if err != nil {
		t.Fatalf("open the enrolled phone's native mail component: %v", err)
	}
	settings := DefaultWorldMailSettings()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		if _, err := mail.Vault(); !errors.Is(err, sidecar.ErrMailUnbound) {
			if err != nil {
				t.Fatalf("bind the phone's native mail vault: %v", err)
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wait for the native mail component's own post-admission bind: %v", ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Reads the known entries as the phone's own vault opens them, and their files' versions through its authenticated EVS
// replica, before asking the SDK to list them.
func requireUserMailShopSignedEntries(t testing.TB, ctx context.Context, core *sidecar.Sidecar, evs *sidecar.EvsClient, mailbox *worldSmokeMailbox,
	acl *sidecar.AclState, entries []*protocol.VaultEntry) {
	t.Helper()
	if evs == nil {
		t.Fatal("no admitted EVS replica is available to the phone")
	}
	repo := evs.Repo(mailbox.MailboxId)
	for _, expected := range entries {
		entryId, err := sidecar.IdFromBytes(expected.GetEntryId())
		if err != nil {
			t.Fatal(err)
		}
		path := sidecar.MailVaultPath(entryId)
		actual := &protocol.VaultEntry{}
		// a member's other device wraps the repo's key to the phone a moment after its admission
		awaitPassiveVaultT3(t, ctx, "the mailbox's key on the phone", func(ctx context.Context) (bool, error) {
			client, err := core.Mail()
			if err != nil {
				return false, err
			}
			actual, err = client.VaultEntry(ctx, entryId)
			if errors.Is(err, sidecar.ErrGkmUnavailable) {
				return false, nil
			}
			return err == nil, err
		})
		history, err := repo.History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
		if err != nil || history.Path != path || len(history.Versions) == 0 || history.Versions[0].Removed ||
			!acl.ConsentedFor(history.Versions[0].SignerSidecarId, mailbox.Reader.MemberId) {
			t.Fatalf("the phone found no verified site record signed by a consented device: %+v, %v", history, err)
		}
		// the vault's own code alone opens a saved login: a read of its file by path is refused on this device too (DESIGN 11.12)
		var content bytes.Buffer
		args := &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: int64(sidecar.DefaultMailVaultSettings().EntryMaxByteCount)}
		if _, err := repo.ReadHead(ctx, args, &content); !errors.Is(err, sidecar.ErrMailVaultClosed) || content.Len() != 0 {
			t.Fatalf("a read of a saved login's file by its path gave %d bytes: %v", content.Len(), err)
		}
		// The order can update sender-use times after the checkout first read the site.
		want := proto.CloneOf(expected)
		want.UsedAt, actual.UsedAt = nil, nil
		if !proto.Equal(actual, want) {
			t.Fatal("the signed site record did not preserve the saved credential, notes, code secret and history")
		}
	}
}

// Delivers the public SDK vault callback to the test's waiting loop.
type userMailShopVaultCallback func(*sdk.SidecarVaultEntries, error)

// Hands the one completion to the caller's buffered channel.
func (self userMailShopVaultCallback) Result(result *sdk.SidecarVaultEntries, err error) {
	self(result, err)
}

// Reads through the SDK's mail binding with the test's deadline.
func userMailShopSdkVault(t testing.TB, ctx context.Context, mail *sdk.SidecarMail) *sdk.SidecarVaultEntries {
	t.Helper()
	results := make(chan *sdk.SidecarVaultEntries, 1)
	mail.GetVaultEntries(userMailShopVaultCallback(func(result *sdk.SidecarVaultEntries, err error) {
		if err != nil {
			result = nil
		}
		results <- result
	}))
	select {
	case result := <-results:
		if result == nil {
			t.Fatal("the SDK phone returned no vault result")
		}
		return result
	case <-ctx.Done():
		t.Fatalf("wait for the SDK vault: %v", ctx.Err())
		return nil
	}
}

// Every allowed entry belongs to its own site and carries only the app-visible fields.
func requireUserMailShopSdkVault(t testing.TB, entries *sdk.SidecarVaultEntryList, expected []*protocol.VaultEntry) {
	t.Helper()
	sites := make(map[string]*protocol.VaultEntry, len(expected))
	for _, entry := range expected {
		id, err := sidecar.IdFromBytes(entry.GetEntryId())
		if err != nil {
			t.Fatal(err)
		}
		sites[id.String()] = entry
	}
	for index := 0; index < entries.Len(); index++ {
		entry := entries.Get(index)
		if entry == nil || entry.EntryId == nil {
			t.Fatal("the SDK returned a vault row with no id")
		}
		stored := sites[entry.EntryId.String()]
		if stored == nil || entry.Title != stored.GetTitle() || entry.Address != stored.GetAddress() || entry.Password != stored.GetPassword() ||
			entry.Notes != stored.GetNotes() || !entry.HasTotp || entry.UpdatedMillis != int64(stored.GetUpdated()) ||
			entry.Urls == nil || entry.Urls.Len() != 1 || entry.Urls.Get(0) != stored.GetUrls()[0] {
			t.Fatal("the SDK did not preserve each site's saved credential, note and code availability")
		}
		delete(sites, entry.EntryId.String())
	}
	if len(sites) != 0 {
		t.Fatal("the SDK omitted one of the sites sharing the burner")
	}
}
