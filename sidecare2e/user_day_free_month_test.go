//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// DAY-3: Sam's month on the free plan. The network's store is a computer at home, Sam's NAS, and no server holds any of
// it: burners made and answered on the phone, spam judged there, a local model on the NAS that reviews the mail, a file
// shared from it, a week the NAS is away, and a lost phone whose 12 words bring everything to a new one.
//
// The devices are bwHome's (bw_home_test.go): the NAS its receiver, which holds the store and takes the network's mail,
// and the phone its handset. TestE2eUserDay3PrivateMailAndNasRecovery is the same month of a network made before the
// free plan's store moved home.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userDay3KeptSite    = "seed-shelf.example"
	userDay3BurnedSite  = "notebook-shelf.example"
	userDay3ThirdSite   = "paper-shelf.example"
	userDay3Code        = "583902"
	userDay3NotePath    = "notebook.txt"
	userDay3QueuedPath  = "written-while-away.txt"
	userDay3RecoverStep = 2 * time.Minute
)

// Sam's home and what the month keeps between its steps.
type userDay3Month struct {
	*bwHome
	run     *userVariantRun
	closing *caseClose
	person  *casePerson
	privacy *userVariantPrivacy
	// the store log's clock, which passes the recovery's window; every device keeps real time
	clock *caseWorldClock
	// each device's core settings as its app last opened with them, by its name
	cores    map[string]*sidecar.SidecarSettings
	schedule *userDay3MailSchedule
	// the notebook and what it says now
	repoId *sdk.Id
	note   string
	// what Sam wrote on the phone while the NAS was away
	written string
}

// One burner of Sam's, and what the world's DNS answers a sender of its MX.
type userDay3Burner struct {
	*sdk.SidecarBurner
	Dns *WorldMailDns
}

// What one device shows of the month, which the new phone must show the same.
type userDay3View struct {
	messages []string
	vault    []string
	notebook string
	queued   string
}

// New text of Sam's that no server may hold, and that a device shows.
func (self *userDay3Month) private(kind string) string {
	return self.privacy.Canary(kind)
}

// Makes a burner on the phone for a site, and waits until the network takes mail at it.
func (self *userDay3Month) createBurner(ctx context.Context, t testing.TB, site string) *userDay3Burner {
	t.Helper()
	page := "https://" + site + "/" + self.private("sign-up page at "+site)
	made := bwAnswer(ctx, t, "make a burner for "+site, func(callback connect.ApiCallback[*sdk.SidecarBurner]) {
		self.Handset.app.GetMail().CreateBurner(page, callback)
	})
	if made == nil || !made.Ok || made.NoVaultEntry || made.EntryId == nil || made.Address == "" || made.Label == "" {
		t.Fatalf("the phone made no burner for %s: %+v", site, made)
	}
	self.closing.Effects().Did("burner", made.Label)
	_, domain, _ := strings.Cut(made.Address, "@")
	answer, err := self.World.AwaitMailDns(ctx, domain, self.Dns.TlsaSpkiSha256s, nil)
	if err != nil {
		t.Fatalf("the MX of %s's burner: %v", site, err)
	}
	burner := &userDay3Burner{SidecarBurner: made, Dns: answer}
	awaitBw13Address(ctx, t, self.bwCase(), answer, made.Address)
	return burner
}

func (self *userDay3Month) bwCase() *bwCase {
	return &bwCase{bwHome: self.bwHome, run: self.run, closing: self.closing, draws: map[string]int64{}}
}

// A site's own server mails one message to a burner, and the phone shows it in folder.
func (self *userDay3Month) receive(ctx context.Context, t testing.TB, burner *userDay3Burner, folder string, delivery *bwDelivery) *sidecar.MailInboxMessage {
	t.Helper()
	if err := deliverBwMail(ctx, self.World, burner.Dns, self.settings.Sender, delivery); err != nil {
		t.Fatal(err)
	}
	message := self.awaitShown(ctx, t, self.Handset, folder, delivery)
	self.closing.Effects().Did("message", userDay3Read(t, message).Id.String())
	return message
}

// Waits until device shows delivery in folder, once.
func (self *userDay3Month) awaitShown(ctx context.Context, t testing.TB, device *bwApp, folder string, delivery *bwDelivery) *sidecar.MailInboxMessage {
	t.Helper()
	message := device.awaitBw9Messages(ctx, t, folder, delivery.Message.Subject, 1)[0]
	read, err := device.Mail(ctx, t).Read(ctx, userDay3Read(t, message))
	if err != nil || strings.TrimSpace(read.Text) != delivery.Message.Body || message.Address != delivery.To[0] {
		t.Fatalf("the %s does not read %q at %s: %v", device.Name, delivery.Message.Subject, delivery.To[0], err)
	}
	self.closing.Screens().Showed(device.Name, folder, message.Subject+"\n"+read.Text)
	self.closing.Screens().Says(device.Name, folder, delivery.Message.Subject)
	return message
}

// The name a read takes of a message the app lists.
func userDay3Read(t testing.TB, message *sidecar.MailInboxMessage) *sidecar.MailReadArgs {
	t.Helper()
	month, id, ok := strings.Cut(message.Id, "/")
	messageId, err := sidecar.ParseId(id)
	read := &sidecar.MailReadArgs{Id: messageId}
	if _, scanErr := fmt.Sscanf(month, "%d", &read.Month); !ok || err != nil || scanErr != nil {
		t.Fatalf("the app's message id %q: %v, %v", message.Id, err, scanErr)
	}
	return read
}

// Signs up at the site Sam keeps: its code comes to the burner, and the phone's vault keeps the address.
func (self *userDay3Month) verifySignUp(ctx context.Context, t testing.TB, burner *userDay3Burner) {
	t.Helper()
	self.receive(ctx, t, burner, "inbox", newBw9Letter(self.Domains.Get(t, userDay3KeptSite), "accounts", burner.Address,
		"Verify the seed shelf account "+self.private("sign-up subject"),
		"Your verification code is "+userDay3Code+". "+self.private("sign-up message")))
	codes := bwAnswer(ctx, t, "the phone's one-time codes", func(callback connect.ApiCallback[*sdk.SidecarOneTimeCodes]) {
		self.Handset.app.GetMail().GetOneTimeCodes(0, callback)
	})
	found := 0
	if codes != nil && codes.Ok {
		for index := range codes.Codes.Len() {
			if code := codes.Codes.Get(index); code.Code == userDay3Code && code.Address == burner.Address {
				found++
			}
		}
	}
	if found != 1 {
		t.Fatalf("the phone shows the site's code %d times: %+v", found, codes)
	}
	if entries := self.vault(ctx, t, self.Handset); !slices.ContainsFunc(entries, func(entry string) bool {
		return strings.HasPrefix(entry, burner.Address+" live") && strings.Contains(entry, userDay3KeptSite)
	}) {
		t.Fatalf("the phone's vault keeps no entry for %s", burner.Address)
	}
}

// The device's vault as its app lists it, by address.
func (self *userDay3Month) vault(ctx context.Context, t testing.TB, device *bwApp) []string {
	t.Helper()
	vault := bwAnswer(ctx, t, "the "+device.Name+"'s vault", func(callback connect.ApiCallback[*sdk.SidecarVaultEntries]) {
		device.app.GetMail().GetVaultEntries(callback)
	})
	if vault == nil || !vault.Ok || vault.Entries == nil {
		t.Fatalf("the %s's vault did not open: %+v", device.Name, vault)
	}
	entries := []string{}
	for index := range vault.Entries.Len() {
		entry := vault.Entries.Get(index)
		urls := []string{}
		for url := range entry.Urls.Len() {
			urls = append(urls, entry.Urls.Get(url))
		}
		entries = append(entries, strings.Join(append([]string{entry.Address, entry.State, entry.EntryId.String(), entry.Title}, urls...), " "))
	}
	slices.Sort(entries)
	self.closing.Screens().Showed(device.Name, "vault", strings.Join(entries, "\n"))
	return entries
}

// Sam answers the shop from the burner, says yes to that one message on the phone, and the NAS sends it.
func (self *userDay3Month) reply(ctx context.Context, t testing.TB, burner *userDay3Burner, message *sidecar.MailInboxMessage) {
	t.Helper()
	mail := self.Handset.Mail(ctx, t)
	read, err := mail.Read(ctx, userDay3Read(t, message))
	if err != nil {
		t.Fatal(err)
	}
	to := message.From
	if start, end := strings.LastIndex(to, "<"), strings.LastIndex(to, ">"); 0 <= start && start < end {
		to = to[start+1 : end]
	}
	args := &sidecar.MailReplyArgs{From: burner.Address, To: []string{to}, Subject: "Re: " + message.Subject, Text: "The order is right, thank you."}
	for _, header := range read.Headers {
		if strings.EqualFold(header.Name, "Message-ID") {
			args.InReplyTo = strings.Trim(header.Value, "<> ")
		}
	}
	var pending *sidecar.ApprovalPendingError
	if sent, err := mail.Reply(ctx, args); sent != nil || !errors.As(err, &pending) {
		t.Fatalf("the reply to %s did not wait for Sam's yes: %+v, %v", to, sent, err)
	}
	self.person.approve(ctx, t, "phone", self.Handset.app, &casePersonCard{
		Kind: sdk.SidecarApprovalKindRequest, Action: "mail_send", Reads: []string{to},
	})
	self.await(ctx, t, "the approved reply to go out", func() error {
		_, err := mail.Reply(ctx, args)
		return err
	})
	taken := self.awaitBw9Taken(ctx, t, 1)
	if !taken.Secure || !slices.Equal(taken.Recipients, []string{"<" + to + ">"}) || !strings.Contains(string(taken.Message), "From: "+burner.Address) &&
		!strings.Contains(string(taken.Message), "<"+burner.Address+">") || strings.Contains(string(taken.Message), self.Address) {
		t.Fatalf("the shop took a reply for %q that is not the burner's alone", taken.Recipients)
	}
	self.closing.Effects().Did("reply from a burner", burner.Label)
}

// Sam burns the address on the phone, and the site's next message is refused at RCPT.
func (self *userDay3Month) burn(ctx context.Context, t testing.TB, burner *userDay3Burner) {
	t.Helper()
	userVariantResult(ctx, t, "burn "+burner.Label, func(callback sdk.SidecarResultCallback) {
		self.Handset.app.GetMail().Burn(burner.Address, callback)
	})
	mta, err := openBwMta(ctx, self.World, burner.Dns, self.settings.Sender.SourceAddresses[0], self.settings.Sender)
	if err != nil {
		t.Fatal(err)
	}
	defer mta.Close()
	self.await(ctx, t, "the NAS to refuse the burned address", func() error {
		replies, err := mta.Begin(self.Domains.Get(t, userDay3BurnedSite).Address("orders"), burner.Address)
		if err != nil {
			return err
		}
		if err := mta.Abandon(); err != nil {
			return err
		}
		if !strings.HasPrefix(replies[0].String(), "550 5.1.1") {
			return errors.New("RCPT was answered " + replies[0].String())
		}
		return nil
	})
}

// Sam saves text at path of the notebook on the phone, which answers "queued" for a change that waits.
func (self *userDay3Month) save(ctx context.Context, t testing.TB, path string, text string) string {
	t.Helper()
	defer func() {
		if t.Failed() {
			t.Logf("what the NAS holds of the notebook as %s was not saved:\n%s", path, self.versions(ctx, self.Receiver))
		}
	}()
	return userVariantResult(ctx, t, "save "+path+" on the phone", func(callback sdk.SidecarResultCallback) {
		self.Handset.app.GetEvs().Write(self.repoId, path, []byte(text), "", callback)
	})
}

// What the notebook's repo holds as device's core reads it, for a failure's message: each file, the search index's own
// included, with every version's number, commit, signer, setting and state, and what a read of it comes to.
func (self *userDay3Month) versions(ctx context.Context, device *bwApp) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	repo := device.app.Core().EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	lines, directories := []string{}, []string{""}
	for 0 < len(directories) {
		directory := directories[0]
		directories = directories[1:]
		listing, err := repo.List(ctx, &sidecar.EvsReadArgs{Path: directory, IndexFiles: true, NoWait: true})
		if err != nil {
			lines = append(lines, fmt.Sprintf("list %q: %v", directory, err))
			continue
		}
		for _, child := range listing.Entries {
			filePath := path.Join(directory, string(child.Name))
			if child.Kind != protocol.EvsEntryKind_EVS_ENTRY_FILE {
				directories = append(directories, filePath)
				continue
			}
			history, err := repo.History(ctx, &sidecar.EvsReadArgs{Path: filePath, Fresh: true, NoWait: true})
			if err != nil {
				lines = append(lines, fmt.Sprintf("the history of %s: %v", filePath, err))
				continue
			}
			for _, version := range history.Versions {
				content := &bytes.Buffer{}
				_, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: filePath, Version: version.Version, NoWait: true}, content)
				lines = append(lines, fmt.Sprintf("%s version %d at commit %d by %s, versioning %d, %s: %d bytes, %v", filePath, version.Version,
					version.CommitVersion, version.SignerSidecarId, version.Versioning, version.State, content.Len(), err))
			}
		}
	}
	return strings.Join(lines, "\n")
}

// What device's app shows at path of the notebook now, or why it does not.
func (self *userDay3Month) open(ctx context.Context, t testing.TB, device *bwApp, path string) (string, error) {
	t.Helper()
	file := bwAnswer(ctx, t, "open "+path+" on the "+device.Name, func(callback connect.ApiCallback[*sdk.SidecarBytes]) {
		device.app.GetEvs().ReadHead(self.repoId, path, callback)
	})
	if file == nil || !file.Ok {
		return "", fmt.Errorf("the %s answers %+v", device.Name, file)
	}
	return string(file.Data), nil
}

func (self *userDay3Month) awaitOpen(ctx context.Context, t testing.TB, device *bwApp, path string, text string) {
	t.Helper()
	self.await(ctx, t, path+" on the "+device.Name, func() error {
		got, err := self.open(ctx, t, device, path)
		if err == nil && got != text {
			err = fmt.Errorf("it holds other text of %d bytes", len(got))
		}
		return err
	})
	self.closing.Screens().Showed(device.Name, path, text)
}

// The NAS's record, which signs the local reviews, once the app the NAS runs now can write it.
func (self *userDay3Month) standRecord(ctx context.Context, t testing.TB, device *bwApp) *sidecar.SidecarRecord {
	t.Helper()
	return bindUserFlRecord(t, ctx, &userFlDevice{
		Name: device.Name, MemberId: self.Network.MemberId(), core: device.app.Core(), settings: self.cores[device.Name],
	})
}

// The month's reviews by the model on the NAS, which the phone reads in Sam's vault.
func (self *userDay3Month) openSchedule(ctx context.Context, t testing.TB, reviews []*userDay3Review) {
	t.Helper()
	vaults := self.Receiver.Repos(t, protocol.RepoKind_REPO_KIND_VAULT)
	if len(vaults) != 1 {
		t.Fatalf("Sam has %d vaults, not one", len(vaults))
	}
	self.standRecord(ctx, t, self.Receiver)
	witness := self.standRecord(ctx, t, self.Handset)
	self.schedule = newUserDay3MailScheduleOn(&userDay3Runner{
		Core:     func() *sidecar.Sidecar { return self.Receiver.app.Core() },
		Settings: func() *sidecar.SidecarSettings { return self.cores[self.Receiver.Name] },
		Follower: func() *sidecar.SidecarConfigFollower { return self.Receiver.app.Core().ConfigFollower() },
	}, witness.Reader(), self.Handset.sidecarId, vaults[0], self.Receiver.MailboxId(t), reviews)
	for _, review := range reviews {
		self.closing.Screens().Showed(self.Receiver.Name, "the bot's prompt", review.query)
	}
}

// What the NAS's own stops and starts leave in the services' log: it draws new provide keys at each start, so it
// refuses the contract a service's client still holds for its last run and ends that one sequence, after which the
// client opens another, as the messages that follow show; and a stop ends a session it was still opening.
func (self *userDay3Month) startsNasAgain(t testing.TB) {
	t.Helper()
	nas := regexp.QuoteMeta(self.Receiver.app.Core().Identity().ClientId.String())
	for line, reason := range map[string]string{
		`\] \[r\]` + nas + `<-` + caseRedisId + ` s\([0-9a-f-]+\) exit contract verification failed \(Service\)$`:                     "the NAS, started again, refuses a contract made for its last run",
		`\] \[r\]` + nas + `<-` + caseRedisId + ` s\([0-9a-f-]+\) ack could not register contracts = Contract verification failed\.$`: "the NAS, started again, does not answer a sequence of its last run",
		`\] \[r\]` + nas + `<-` + caseRedisId + ` s\([0-9a-f-]+\) exit could not receive ack = Contract verification failed\.$`:       "the NAS, started again, ends a sequence of its last run",
		`\] \[tls\]` + nas + ` client c=false ` + caseRedisId + ` completeHandshake failed: context canceled$`:                        "the NAS stops while it opens a session with a service",
	} {
		if err := self.closing.Surprises().Expect(reason, sidecartest.CaseSurpriseError, line, 0, 4); err != nil {
			t.Fatal(err)
		}
	}
}

// The NAS is off for the week of the second review: the site's server keeps its message, no review runs, and the phone
// shows what it had, also after its app was closed and opened again, and keeps what Sam writes. Once the NAS is back
// nothing of it is lost.
func (self *userDay3Month) spendWeekWithoutNas(ctx context.Context, t testing.TB, burner *userDay3Burner, kept *bwDelivery, next *bwDelivery) {
	t.Helper()
	self.startsNasAgain(t)
	self.Receiver.Stop(ctx, t)
	self.await(ctx, t, "the MX to have no receiver for the message", func() error {
		mta, err := dialBwMta(ctx, self.World, burner.Dns, self.settings.Sender.SourceAddresses[0], self.settings.Sender)
		if err == nil {
			mta.Close()
			return errors.New("the MX still reached the NAS")
		}
		return nil
	})
	self.schedule.away(ctx, t, true)
	if got, err := self.open(ctx, t, self.Handset, userDay3NotePath); err != nil || got != self.note {
		t.Fatalf("the phone does not show the notebook it had opened: %v", err)
	}
	self.awaitShown(ctx, t, self.Handset, "inbox", kept)
	// what the phone read is on its disk, and so is what was erased, without which it would list no mail
	self.Handset.Stop(ctx, t)
	self.Handset.Start(ctx, t)
	reopened := self.Handset.Mail(ctx, t)
	self.await(ctx, t, "the reopened phone's mail to have its configuration", func() error {
		// only that: a list its holder's absence keeps from him fails below
		_, err := reopened.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderAll, Limit: 1})
		if errors.Is(err, sidecar.ErrMailUnbound) {
			return err
		}
		return nil
	})
	self.awaitShown(ctx, t, self.Handset, "inbox", kept)
	if got, err := self.open(ctx, t, self.Handset, userDay3NotePath); err != nil || got != self.note {
		t.Fatalf("the phone, opened again, does not show the notebook it had opened: %v", err)
	}
	self.written = "Water the beans. " + self.private("a note written while the NAS was away")
	if value := self.save(ctx, t, userDay3QueuedPath, self.written); value != "queued" {
		t.Fatalf("the phone answered %q to a change its store could not take", value)
	}

	self.Receiver.Start(ctx, t)
	self.standRecord(ctx, t, self.Receiver)
	self.awaitOpen(ctx, t, self.Receiver, userDay3QueuedPath, self.written)
	// the reopened phone reaches its store again, as what it delivered shows
	self.schedule.witness = self.standRecord(ctx, t, self.Handset).Reader()
	message := self.receive(ctx, t, burner, "inbox", next)
	self.awaitShown(ctx, t, self.Receiver, "inbox", next)
	self.schedule.reviews[1].message = userDay3Read(t, message)
	self.schedule.resume(ctx, t, self.Handset.Mail(ctx, t), self.Receiver.Mail(ctx, t))
}

// What device shows of the month, by the surfaces its app has.
func (self *userDay3Month) view(ctx context.Context, t testing.TB, device *bwApp) (*userDay3View, error) {
	t.Helper()
	view := &userDay3View{vault: self.vault(ctx, t, device)}
	for _, folder := range []string{"inbox", "spam"} {
		for _, message := range device.Messages(ctx, t, folder) {
			view.messages = append(view.messages, fmt.Sprintf("%s %s to %s, spam %t %s, flagged %t, seen %t: %s",
				folder, message.Id, message.Address, message.Spam, message.SpamReason, message.Flagged, message.Seen, message.Subject))
		}
	}
	slices.Sort(view.messages)
	var err error
	if view.notebook, err = self.open(ctx, t, device, userDay3NotePath); err != nil {
		return nil, err
	}
	if view.queued, err = self.open(ctx, t, device, userDay3QueuedPath); err != nil {
		return nil, err
	}
	return view, nil
}

func (self *userDay3View) same(other *userDay3View) error {
	switch {
	case !slices.Equal(self.messages, other.messages):
		return fmt.Errorf("it shows %d messages, not the same %d", len(other.messages), len(self.messages))
	case !slices.Equal(self.vault, other.vault):
		return fmt.Errorf("its vault lists %d entries, not the same %d", len(other.vault), len(self.vault))
	case self.notebook != other.notebook || self.queued != other.queued:
		return errors.New("the notebook reads otherwise")
	}
	return nil
}

// The phone is gone. A new one signs in, shows the NAS's safety number, and takes the 12 words, which nothing else but
// the 72 h window follows: no other device of Sam's admits it.
func (self *userDay3Month) recoverPhone(ctx context.Context, t testing.TB, words []byte) *bwApp {
	t.Helper()
	fresh := self.openApp(ctx, t, "new phone", sdk.SidecarHostClassIos, false)
	core, nas := fresh.app.Core(), self.Receiver.app.Core()
	holderId := nas.Identity().SidecarId
	if fresh.sidecarId == self.Handset.sidecarId {
		t.Fatal("the new phone took the lost one's identity")
	}
	var candidate *sidecar.StorageJoinCandidate
	self.await(ctx, t, "the new phone to find the NAS's store", func() error {
		core.RefreshStoreJoin()
		listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		status, err := core.WaitStoreJoin(listCtx, func(status *sidecar.StorageJoinStatus) bool {
			listed := status.Candidate(holderId)
			return listed != nil && listed.SafetyNumber != ""
		})
		if err != nil {
			return err
		}
		candidate = status.Candidate(holderId)
		return nil
	})
	preview, err := nas.PreviewDeviceAdmission(ctx, fresh.sidecarId)
	if err != nil || preview.SafetyNumber != candidate.SafetyNumber {
		t.Fatalf("the NAS and the new phone show different numbers: %v", err)
	}
	if err := core.ConfirmStoreJoin(holderId, candidate.SafetyNumber, sidecar.SidecarActConfirmed); err != nil {
		t.Fatalf("confirm the NAS's store on the new phone: %v", err)
	}

	capture := self.World.T3().Net().Capture()
	filed := self.clock.Now()
	pending := submitUserStart5RecoveryInput(ctx, t, capture, fresh.app, words)
	deadline := time.UnixMilli(pending.ActivatesAfterMillis)
	if pending.Phase != sdk.SidecarRecoveryPhasePending || pending.Ok || pending.Code != "" || !pending.Proposal || len(pending.StatementId) != sha256.Size ||
		deadline.Before(filed.Add(72*time.Hour-time.Minute)) || deadline.After(self.clock.Now().Add(72*time.Hour+time.Minute)) {
		t.Fatalf("the words started no 72 h window: %+v", pending)
	}
	if mode := core.StorageMode(); mode != sidecar.StorageModeIsland || nas.ConfigFollower().Client().VerifiedState().Sidecar(fresh.sidecarId) != nil {
		t.Fatalf("the new phone stood in the network before its window ran: %s", mode)
	}

	// Sam's other devices, the NAS and the lost phone, each warn of a phone that none of his own signed
	for kind, reason := range map[sidecar.SidecarEventKind]string{
		sidecar.SidecarEventAdmissionAlarm: "each of Sam's devices warns of a device under his name that none of them signed (§5.6)",
		sidecar.SidecarEventRecoveryUnseen: "the 72 h window passes on the store's log clock alone, so by its own clock each device sees it activate too soon (§7.9)",
	} {
		if err := self.closing.Surprises().Expect(reason, sidecartest.CaseSurpriseAlarm, "^"+string(kind)+"\\b", 2, 2); err != nil {
			t.Fatal(err)
		}
	}

	// the NAS's timers run on real time, so what the window leaves due runs as its app next opens
	self.clock.advanceTo(deadline)
	self.Receiver.Stop(ctx, t)
	self.Receiver.Start(ctx, t)
	joining, cancel := context.WithTimeout(ctx, userDay3RecoverStep)
	defer cancel()
	// the admission moves the phone to the NAS's store, and only the words, typed again, open that store's keys to it
	// (sidecar/storage_join_recover.go's anchor row): the phone stands in the store after that and not before
	if err := s5Wait(joining, func() error {
		core.RefreshStoreJoin()
		if mode := core.StorageMode(); mode != sidecar.StorageModeNetwork {
			return fmt.Errorf("the new phone uses the store of mode %q", mode)
		}
		return nil
	}); err != nil {
		t.Fatalf("the new phone did not move to the store its words opened: %v (%+v)", err, core.StoreJoinStatus())
	}
	var anchored *sdk.SidecarRecoveryResult
	self.await(ctx, t, "the new phone's recovery to end", func() error {
		anchored = submitUserStart5RecoveryInput(ctx, t, capture, fresh.app, words)
		if anchored.Phase != sdk.SidecarRecoveryPhaseAnchored || !anchored.Ok {
			return fmt.Errorf("it stands at %q (%s)", anchored.Phase, anchored.Code)
		}
		return nil
	})
	self.await(ctx, t, "the new phone to stand in the store its words opened", func() error {
		core.RefreshStoreJoin()
		listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, err := core.WaitStoreJoin(listCtx, func(status *sidecar.StorageJoinStatus) bool { return status.Joined != nil })
		return err
	})
	self.closing.Screens().Showed("new phone", "recovery", anchored.Phase)
	self.closing.Screens().Says("new phone", "recovery", sdk.SidecarRecoveryPhaseAnchored)
	self.standApp(ctx, t, fresh.userSdkPhone)
	fresh.takeActs(ctx, t)
	return fresh
}

// DAY-3.
func TestE2eUserDay3(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "DAY-3", "default")
	closing := newCaseClose(t, "DAY-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		month := &userDay3Month{run: run, closing: closing, person: newCasePerson(closing, "sam", nil), privacy: newUserVariantPrivacy(t),
			clock: newCaseWorldClock(t, closing), cores: map[string]*sidecar.SidecarSettings{}}
		settings := defaultBwHomeSettings(userVariantStore, userDay3KeptSite, userDay3BurnedSite, userDay3ThirdSite)
		settings.LocalPart = "sam"
		prover := bw9Sends(settings, &atomic.Bool{})
		prover.ready.Store(true)
		sends := settings.AdjustCore
		settings.AdjustCore = func(name string, core *sidecar.SidecarSettings) {
			sends(name, core)
			month.cores[name] = core
			if name == "laptop" {
				core.Storage.SetLogClockForTest(month.clock)
			}
		}
		settings.Configure = append(settings.Configure, closing.join)
		world := newBwWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		month.bwHome = openBwHome(ctx, t, world, settings)
		if err := worldAgeMailEnable(ctx, month.Network.NetworkId, defaultWorldSmokeMailSettings().SenderMailAge); err != nil {
			t.Fatal(err)
		}
		phone, nas := month.Handset, month.Receiver
		phone.awaitMailKeys(ctx, t)
		words := readUserStart5PrivateBindingInput(ctx, t, phone.app)
		defer clear(words)
		world.World.T3().Net().Capture().Forbid("recovery words", words)

		// 1. Sam signs up at three sites and answers one of them. The free plan makes no fourth that day.
		burned, kept := month.createBurner(ctx, t, userDay3BurnedSite), month.createBurner(ctx, t, userDay3KeptSite)
		month.verifySignUp(ctx, t, kept)
		orders := month.Domains.Get(t, userDay3BurnedSite)
		receipt := newBw9Letter(orders, "orders", burned.Address, "An order at the notebook shelf "+month.private("order subject"),
			"The notebook shelf's receipt. "+month.private("order message"))
		receiptShown := month.receive(ctx, t, burned, "inbox", receipt)
		month.reply(ctx, t, burned, receiptShown)
		third := month.createBurner(ctx, t, userDay3ThirdSite)
		month.burn(ctx, t, burned)
		fourth := bwAnswer(ctx, t, "make a fourth burner", func(callback connect.ApiCallback[*sdk.SidecarBurner]) {
			phone.app.GetMail().CreateBurner("https://fourth-shelf.example/", callback)
		})
		if fourth == nil || fourth.Ok || !strings.Contains(fourth.Message, "mail_burner_creates_per_day") {
			t.Fatalf("the fourth burner of the day was answered %+v", fourth)
		}
		closing.Effects().Refused("burner", "a fourth of one day")
		label := func(burner *userDay3Burner) *sidecar.MailBurnerCreated {
			return &sidecar.MailBurnerCreated{Address: burner.Address, Label: burner.Label}
		}
		requireUserDay3BurnerQuota(ctx, t, phone.Mail(ctx, t), label(burned), label(kept), label(third))

		// 2. A forgery in the kept site's name is spam by the phone's own judgment, and the NAS's model reviews it.
		forged := newBw9Forgery(month.Domains.Get(t, userDay3KeptSite), settings.Sender, "offers", kept.Address,
			"A free shelf "+month.private("spam subject"), "Claim the free shelf today. "+month.private("spam message"))
		spam := month.receive(ctx, t, kept, "spam", forged)
		if !spam.Spam || spam.SpamReason == "" {
			t.Fatalf("the phone files a forgery without saying why: %+v", spam)
		}
		next := newBw9Letter(month.Domains.Get(t, userDay3KeptSite), "accounts", kept.Address, "The seed shelf's next mailing "+month.private("mailing subject"),
			"The seed shelf will send the next mailing soon. "+month.private("mailing message"))
		month.openSchedule(ctx, t, []*userDay3Review{
			{day: 1, message: userDay3Read(t, spam), body: forged.Message.Body, spam: true,
				decision: "The solicitation stays in Spam.", canary: month.private("first local review"), query: month.private("first review query")},
			{day: 8, body: next.Message.Body,
				decision: "Flag the mailing update for follow-up.", canary: month.private("resumed local review"), query: month.private("resumed review query")},
			{day: 30, message: userDay3Read(t, receiptShown), body: receipt.Message.Body,
				decision: "Keep the receipt from the burned address.", canary: month.private("last local review"), query: month.private("last review query")},
		})
		month.schedule.start(ctx, t)

		// 3. A notebook from the phone, which the NAS holds and shares by a link good for one copy.
		month.note = strings.Repeat("Sam's shared notebook "+month.private("file body")+"\n", 400)
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "make a notebook on the phone", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().CreateRepo("general", "notebook", false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		month.repoId = repoId
		if value := month.save(ctx, t, userDay3NotePath, month.note); value == "" || value == "queued" {
			t.Fatalf("the notebook did not reach the NAS: %q", value)
		}
		month.awaitOpen(ctx, t, phone, userDay3NotePath, month.note)
		month.awaitOpen(ctx, t, nas, userDay3NotePath, month.note)
		shareUserDay3Cores(ctx, t, world.World, nas.app.Core(), phone.app.Core(), "notebook-copy.txt", []byte(month.note))

		// Also: the NAS is away for a week, and the bot catches up once it is back.
		month.spendWeekWithoutNas(ctx, t, kept, receipt, next)
		month.schedule.finish(ctx, t)
		if run.Chaos {
			// the MX's edge goes away once more before the phone is lost
			restartBwEdge(t, run, world.World)
		}

		// 4. The phone is lost, and the 12 words bring a new one everything it had.
		had, err := month.view(ctx, t, phone)
		if err != nil {
			t.Fatal(err)
		}
		fresh := month.recoverPhone(ctx, t, words)
		freshMail := fresh.Mail(ctx, t)
		month.await(ctx, t, "the new phone to show everything the lost one had", func() error {
			has, err := month.view(ctx, t, fresh)
			if err != nil {
				return err
			}
			return had.same(has)
		})
		month.schedule.verifyRecovered(ctx, t, fresh.app.Core(), freshMail)
		for _, review := range month.schedule.reviews {
			closing.Screens().Showed(fresh.Name, "the bot's note", review.note())
		}

		// The lost phone is out, still open in somebody's hand, and reads nothing that comes after.
		month.Phone = fresh.userSdkPhone
		month.AllowPhoneApprovals(ctx, t)
		month.awaitWarned(ctx, t, fresh, nas, phone)
		oldMail := phone.Mail(ctx, t)
		removeUserDay3Phone(ctx, t, fresh.app, phone.sidecarId)
		late := newBw9Letter(month.Domains.Get(t, userDay3KeptSite), "accounts", kept.Address, "Only the new phone opens this "+month.private("late subject"),
			"A new seed shelf receipt. "+month.private("late message"))
		// it comes the moment the phone is out: while the mailbox's keys move on, its write gate is closed and the NAS
		// answers 451 4.3.0, on which the site's server keeps the message and sends it again (§15.5)
		month.await(ctx, t, "the site's server to hand over its message", func() error {
			answer := sendBw5Mail(ctx, t, world.World, kept.Dns, settings.Sender, late)
			if !answer.taken() && (answer.AtEnvelope || !strings.HasPrefix(answer.Reply, "451 4.3.0")) {
				t.Fatalf("the NAS answered a message to a standing burner %s (at the envelope %t)", answer.Reply, answer.AtEnvelope)
			}
			if !answer.taken() {
				return fmt.Errorf("the NAS answered %s", answer.Reply)
			}
			return nil
		})
		lateShown := month.awaitShown(ctx, t, fresh, "inbox", late)
		closing.Effects().Did("message", userDay3Read(t, lateShown).Id.String())
		if read, err := oldMail.Read(ctx, userDay3Read(t, lateShown)); err == nil || read != nil {
			t.Error("the lost phone reads a message that came after it was removed")
		}
		after := "Written after the phone was lost. " + month.private("late note")
		month.Handset = fresh
		if value := month.save(ctx, t, userDay3NotePath, after); value == "" || value == "queued" {
			t.Fatalf("the new phone's change did not reach the NAS: %q", value)
		}
		month.awaitOpen(ctx, t, nas, userDay3NotePath, after)
		if text, err := month.open(ctx, t, phone, userDay3NotePath); err == nil && text == after {
			t.Error("the lost phone reads a change made after it was removed")
		}

		// No server ever held any of it.
		if tip := month.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log of Sam's network to %d", tip)
		}
		if content := slices.Concat(month.Ingress.Calls("", "evs", ""), month.Ingress.Calls("", "gkm", "")); len(content) != 0 {
			t.Errorf("evs and gkm were asked for Sam's network: %+v", content)
		}
		month.privacy.Check(ctx, t)
		month.close(ctx, t, fresh, burned, map[string][]*caseFileWrite{
			userDay3NotePath:   {{deviceName: "phone", byteCount: len(month.note)}, {deviceName: "new phone", byteCount: len(after)}},
			userDay3QueuedPath: {{deviceName: "phone", byteCount: len(month.written)}},
		})
		if !t.Failed() {
			run.Complete()
		}
	})
}

// Holds the close to the month: three devices admitted, one by a recovery code, each burner, message and reply once,
// each write of the notebook one version, and a store of Sam's own.
func (self *userDay3Month) close(ctx context.Context, t testing.TB, fresh *bwApp, burned *userDay3Burner, written map[string][]*caseFileWrite) {
	t.Helper()
	deviceNames := map[sidecar.Id]string{self.Receiver.sidecarId: "laptop", fresh.sidecarId: "new phone"}
	client := self.Receiver.app.Core().ConfigFollower().Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range client.State().SidecarIds() {
		if deviceNames[id] == "" {
			deviceNames[id] = "phone"
		}
	}
	effects, nas := self.closing.Effects(), self.Receiver
	effects.Read("reply from a burner", func(ctx context.Context) ([]string, error) {
		labels := []string{}
		for _, transaction := range self.bw9Taken() {
			if strings.Contains(string(transaction.Message), burned.Address) {
				labels = append(labels, burned.Label)
			}
		}
		return labels, nil
	})
	mail := nas.Mail(ctx, t)
	effects.Read("burner", func(ctx context.Context) ([]string, error) {
		burners, err := mail.Burners(ctx)
		if err != nil {
			return nil, err
		}
		labels := []string{}
		for _, burner := range burners {
			labels = append(labels, burner.Label)
		}
		return labels, nil
	})
	effects.Read("message", func(ctx context.Context) ([]string, error) {
		ids := []string{}
		for _, folder := range []sidecar.MailFolder{sidecar.MailFolderInbox, sidecar.MailFolderSpam} {
			entries, err := listBwMessages(ctx, mail, folder)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				id, err := sidecar.IdFromBytes(entry.Entry.GetId())
				if err != nil {
					return nil, err
				}
				ids = append(ids, id.String())
			}
		}
		return ids, nil
	})
	files := []*caseRepoFile{}
	repo := nas.app.Core().EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	for _, path := range slices.Sorted(maps.Keys(written)) {
		files = append(files, &caseRepoFile{repo: repo, path: path, versions: written[path]})
	}
	self.closing.expect(&caseNetwork{
		network: self.Network, client: client, deviceNames: deviceNames, files: files, community: true,
		// the messages to his burners, and his reply from one
		draws: map[string]int64{sidecar.QuotaMeterMx: 1, sidecar.QuotaMeterSmtp: 1},
		statements: []string{
			// the NAS's app makes Sam's vault as it decides his requests, before anything else of the network
			"repo_create(vault) by laptop",
			"indexer_set by laptop", "key_register by laptop", "repo_create(mailcfg) by laptop", "repo_create(mailbox) by laptop",
			"sidecar_admit by laptop", "key_register by phone", "recovery_bind by phone",
			// the NAS's model, registered as an agent for the reviews
			"repo_create(agents) by laptop", "repo_create(agent) by laptop", "repo_create by phone",
			"authority_proposal by " + caseRecoverySigner, "key_register by new phone", "sidecar_revoke by new phone",
		},
	})
	self.closing.finish(ctx, t)
}

// Waits until each of devices, which Sam had before the recovery, asks him about the phone that came in by his words: it
// is a device none of his own signed, and its window ran out too soon by their clocks (§5.6). A device removed before it
// reads the log that far never warns.
func (self *userDay3Month) awaitWarned(ctx context.Context, t testing.TB, fresh *bwApp, devices ...*bwApp) {
	t.Helper()
	for _, device := range devices {
		self.await(ctx, t, "the "+device.Name+" to warn of the new phone", func() error {
			items, err := device.app.Core().PendingApprovals()
			if err != nil {
				return err
			}
			for _, kind := range []string{sidecar.SidecarApprovalAdmissionAlarm, sidecar.SidecarApprovalRecoveryUnseen} {
				if !slices.ContainsFunc(items, func(item *sidecar.SidecarApprovalItem) bool {
					return item.Kind == kind && item.SidecarId != nil && *item.SidecarId == fresh.sidecarId
				}) {
					return fmt.Errorf("no %s among its %d questions", kind, len(items))
				}
			}
			return nil
		})
	}
}

// Sam removes the lost phone in the new one's device list: the preview names that phone, his yes signs the removal, and
// the list then shows it as revoked.
func removeUserDay3Phone(ctx context.Context, t testing.TB, app *sdk.Sidecar, lostId sidecar.Id) {
	t.Helper()
	approvals := app.GetApprovals()
	device := userStart2Device(app, lostId)
	if device == nil {
		t.Fatal("the new phone does not list the lost one")
	}
	callback, plans := connect.NewBlockingApiCallback[*sdk.SidecarRevokePlan](ctx)
	approvals.PreviewRevokeDevice(device.SidecarId, sdk.SidecarRevokeLost, 0, 0, callback)
	var plan *sdk.SidecarRevokePlan
	select {
	case result := <-plans:
		if plan = result.Result; result.Error != nil || plan == nil || plan.Code != "" || plan.SidecarId == nil || plan.SidecarId.String() != lostId.String() {
			t.Fatalf("preview the lost phone's removal: %v %+v", result.Error, plan)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	userVariantResult(ctx, t, "remove the lost phone", func(callback sdk.SidecarResultCallback) { approvals.RevokeDevice(plan.PlanId, nil, callback) })
	if err := s5Wait(ctx, func() error {
		listed := approvals.GetDevices()
		if listed == nil {
			return errors.New("the new phone has no device list")
		}
		for i := range listed.Len() {
			if device := listed.Get(i); device.SidecarId != nil && device.SidecarId.String() == lostId.String() && device.State == sdk.SidecarDeviceRevoked {
				return nil
			}
		}
		return errors.New("the new phone does not list the lost one as revoked")
	}); err != nil {
		t.Fatal(err)
	}
}
