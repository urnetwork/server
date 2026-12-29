//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HELP-1's support service by itself (INTEGRATION.md): the feedback service as its block runs it, over the world's own
// stores, where the journey has a stand-in.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/feedback"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The block's own attachment bucket, which no other service opens (feedbackhost/bucket.go): its objects by key.
type help1Bucket struct {
	stateLock sync.Mutex
	objects   map[string][]byte
}

// Keeps a copy of data under its key.
func (self *help1Bucket) Put(_ context.Context, key string, data []byte, _ string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.objects[key] = bytes.Clone(data)
	return nil
}

// A key that isn't there is no error, as in the real bucket.
func (self *help1Bucket) Delete(_ context.Context, key string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.objects, key)
	return nil
}

// The objects of the item entry, as the service names them.
func (self *help1Bucket) of(entry string) [][]byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	held := [][]byte{}
	for key, data := range self.objects {
		if strings.HasPrefix(key, "feedback/"+entry+"/") {
			held = append(held, data)
		}
	}
	return held
}

// URnetwork's feedback service itself in the workspace's place, as its block runs it (server/feedbackhost): on the
// world's Postgres and Redis, waking devices through the world's push by the member's own rows, and honoring the
// feedback tokens the world's api signs. A person answers through its triage routes with the mounted credential.
type help1Service struct {
	ctx    context.Context
	deps   *feedback.FeedbackServiceDeps
	bucket *help1Bucket
	party  *sidecartest.OutsideParty
	human  *sidecartest.SupportDesk

	stateLock sync.Mutex
	// nil while no instance of it runs
	running *feedback.FeedbackService
}

// Starts the service on the world's stores, with a desk's credential of its own and an empty bucket.
func openHelp1Service(ctx context.Context, t testing.TB, world *World) *help1Service {
	t.Helper()
	if !server.SidecarFeedbackTriageLinked() {
		t.Fatal("this build links no feedback service")
	}
	credential, digest, err := sidecartest.NewSupportDeskCredential()
	if err != nil {
		t.Fatal(err)
	}
	self := &help1Service{ctx: ctx, bucket: &help1Bucket{objects: map[string][]byte{}}}
	self.deps = &feedback.FeedbackServiceDeps{
		Authenticator: sidecarhost.NewAuthenticatorWithVerifier(world.T3().ServiceTokens()),
		TriageDigest:  digest, Blobs: self.bucket, Redis: world.T3().Host().Redis, Push: newWorldSupportPush(t, world, nil),
		Ready: server.SidecarFeedbackTriageLinked,
		// the address the lb names, which a loopback caller has none of
		SourceAddress: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.0.2.77"), true },
	}
	self.deploy(t)
	settings := sidecartest.DefaultOutsidePartySettings()
	settings.Hosts = []string{help1Host}
	self.party, err = sidecartest.NewOutsideParty("the support service", nil, self, settings)
	if err != nil {
		t.Fatal(err)
	}
	self.human = sidecartest.NewSupportDesk(&sidecartest.SupportDeskArgs{
		HttpClient: self.party.HttpClient(), Origin: "https://" + help1Host, Credential: credential, Author: help1Author,
	})
	return self
}

// Replaces the running instance, as a release does: the old one drains and ends, the new one has only the stores.
func (self *help1Service) deploy(t testing.TB) {
	t.Helper()
	self.end()
	running, err := feedback.NewFeedbackService(self.ctx, nil, self.deps)
	if err != nil {
		t.Fatalf("start the support service: %v", err)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.running = running
}

// Ends the running instance, if one runs.
func (self *help1Service) end() {
	self.stateLock.Lock()
	running := self.running
	self.running = nil
	self.stateLock.Unlock()
	if running != nil {
		running.Drain()
		running.Close()
	}
}

// Ends the service before the stores it stands on.
func (self *help1Service) close() {
	self.party.Close()
	self.end()
}

// Answers as the lb does: 503 while no instance runs.
func (self *help1Service) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	self.stateLock.Lock()
	running := self.running
	self.stateLock.Unlock()
	if running == nil {
		http.Error(writer, "", http.StatusServiceUnavailable)
		return
	}
	running.Handler().ServeHTTP(writer, request)
}

// The item entry as the person at the workspace opens it, and its first message.
func (self *help1Service) shown(ctx context.Context, t testing.TB, entry string) (*sidecartest.SupportDeskEntry, *sidecar.SupportBody) {
	t.Helper()
	item, err := self.human.Show(ctx, entry)
	if err != nil {
		t.Fatalf("open #%s at the workspace: %v", entry, err)
	}
	body := &sidecar.SupportBody{}
	if len(item.Body) != 0 {
		if err := json.Unmarshal(item.Body, body); err != nil {
			t.Fatal(err)
		}
	}
	return item, body
}

// The one attachment of the item entry, once the service holds it: what its row says of it is what the bucket holds.
func (self *help1Service) attachment(ctx context.Context, t testing.TB, entry string) []byte {
	t.Helper()
	var attached *sidecartest.SupportDeskEvent
	help1Await(ctx, t, "the attachment of #"+entry, func() (bool, error) {
		item, err := self.human.Show(ctx, entry)
		if err != nil {
			return false, err
		}
		index := slices.IndexFunc(item.Events, func(event *sidecartest.SupportDeskEvent) bool { return event.Attachment != "" })
		if index < 0 {
			return false, nil
		}
		attached = item.Events[index]
		return true, nil
	})
	held := self.bucket.of(entry)
	if len(held) != 1 {
		t.Fatalf("the bucket holds %d objects of #%s", len(held), entry)
	}
	if digest := sha256.Sum256(held[0]); attached.Sha256 != hex.EncodeToString(digest[:]) || attached.ByteCount != int64(len(held[0])) {
		t.Fatalf("the row of #%s's attachment says %+v of the %d bytes the bucket holds", entry, attached, len(held[0]))
	}
	return held[0]
}

// Waits until app shows line in an item the workspace filed, with nothing of the message ref left to send; the item.
// While ref waits Sam taps Resend on it. A ref of "" is a message another of his devices sent.
func help1Filed(ctx context.Context, t testing.TB, app *sdk.Sidecar, ref string, line string) string {
	t.Helper()
	entry := ""
	help1Await(ctx, t, "the workspace to file "+line, func() (bool, error) {
		items, _ := help1Conversation(t, app)
		for _, item := range items {
			if ref != "" && slices.ContainsFunc(item.Outbox, func(waiting *sidecar.SupportPageOutbox) bool { return waiting.ClientRef == ref }) {
				_, err := app.Support().Resend(ref)
				return false, err
			}
			if item.Stub != nil && slices.Contains(item.lines(), line) {
				entry = item.Stub.Entry
			}
		}
		return entry != "", nil
	})
	return entry
}

// HELP-1, the support service by itself. What the journey sends a stand-in goes here to the feedback service, over the
// world's own stores: each message is one row under its sender's name however often it is sent, attachments are the
// bytes the device declared, a person's answer wakes each of Sam's devices and reaches his agent, a release of the
// service in between loses nothing, nobody else reads or removes his items, and what he takes back is gone there.
func TestE2eUserHelp1Service(t *testing.T) {
	const (
		fileText  = "This is what the panel shows."
		fixedText = "The build is repaired in the next release."
		fixedIn   = "1.4.0"
	)
	run := newSafeQualification(t, "HELP-1", "default", 1)
	t.Cleanup(func() { run.report(t) })
	withHelp1Desk(t, &help1DeskArgs{Name: "sam-service", StepTimeout: 6 * time.Minute, Service: true}, func(t testing.TB, ctx context.Context, desk *help1Desk) {
		privacy := watchSafePrivacy(t, desk.world, append([]string{help1Token()}, help1Corpus...)...)
		phone, service := desk.phone.app, desk.service
		desk.accept(ctx, t, 1, help1Provider)

		// filed once, though the answer to its first post is lost
		lost := service.party.AddFault(sidecartest.OutsidePartyFaultArgs{Kind: sidecartest.OutsidePartyFaultLoseAnswer, Method: http.MethodPost, Count: 1})
		first := help1Queued(t, userHelpPersonSend(t, phone, userHelpPersonText))
		samEntry := help1Filed(ctx, t, phone, first, "you: "+userHelpPersonText)
		listed, err := desk.human.List(ctx, "")
		if err != nil || len(listed) != 1 || listed[0].Id != samEntry || lost.ActedCount() != 1 {
			t.Fatalf("the workspace lists %d items after %d lost answers: %v", len(listed), lost.ActedCount(), err)
		}
		item, body := service.shown(ctx, t, samEntry)
		if item.Tier != string(sidecar.SupportTierHuman) || item.Network != desk.network.NetworkId.String() || item.Disclosure != 1 ||
			body.ClientRef != first || body.Text != userHelpPersonText || !body.Sender.Person {
			t.Fatalf("the workspace holds Sam's message as %+v from %+v", item, body)
		}

		// his agent's report comes with its log, and his own message from a terminal with the file he names
		for _, planted := range append([]string{help1Token()}, help1Corpus...) {
			desk.ring(t, 0).Event(sidecar.SupportLogCodeDaemonStarted, sidecar.SupportLogFieldRelease(planted), sidecar.SupportLogFieldAutoSpawned(false))
		}
		builder := desk.agent(t, "builder")
		results := builder.work(ctx, t, "The panel's build failed: tell support, with sidecar's log.",
			safeUserTurn("tell support, with sidecar's log", "s-report", "support_send", map[string]any{"text": userHelpBuildText, "kind": "bug", "logs": true}),
			safeDeskSay("s-report", "Support has it."))
		report := help1SentOf(t, builder.ran(t, results, "s-report").Text).queued(t)
		buildEntry := help1Filed(ctx, t, desk.desktop, "", "builder: "+userHelpBuildText)
		help1Bundle(t, "the log the workspace was sent", service.attachment(ctx, t, buildEntry), "daemon.started")
		if item, body := service.shown(ctx, t, buildEntry); item.Tier != string(sidecar.SupportTierAgent) || body.ClientRef != report ||
			body.Text != userHelpBuildText || body.Sender.Agent != "builder" || body.Sender.Where != "this device" || body.Sender.Tainted {
			t.Fatalf("the workspace holds the agent's report as %+v from %+v", item, body.Sender)
		}
		panel := filepath.Join(t.TempDir(), "panel.txt")
		if err := os.WriteFile(panel, []byte(userHelpFile), 0o600); err != nil {
			t.Fatal(err)
		}
		help1Ur(ctx, t, desk.sparecli, []userFlAnswer{{question: "send this to URnetwork's support", reply: "y"}},
			"support", "send", fileText, "--re="+samEntry, "--attach="+panel)
		if entry := help1Filed(ctx, t, phone, "", "you: "+fileText); entry != samEntry {
			t.Fatalf("Sam's second message is in #%s, not #%s", entry, samEntry)
		}
		if data := service.attachment(ctx, t, samEntry); string(data) != userHelpFile {
			t.Fatalf("the workspace holds Sam's file as %q", data)
		}

		// a failure of sidecar's own, once Sam turned automatic reports on: the service takes its closed fields and nothing
		// else, and his phone, which did not send it, says what it was
		if _, err := phone.Support().SetAutomaticReports(`{"on":true}`); err != nil {
			t.Fatalf("turn automatic reports on at the phone: %v", err)
		}
		desk.ring(t, 0).Event(sidecar.SupportLogCodeStorageOpenFailed)
		failedEntry, failedLine := help1Reported(ctx, t, phone, sidecar.SupportLogCodeStorageOpenFailed)
		if item, _ := service.shown(ctx, t, failedEntry); item.Tier != string(sidecar.SupportTierAuto) || len(item.Body) != 0 || !strings.Contains(string(item.Report), "open_failed") {
			t.Fatalf("the workspace holds the automatic report as %+v, %s", item, item.Report)
		}

		// a release of the service, and of evs in a chaos run, before a person answers
		service.deploy(t)
		run.pass(t, desk.world, 0)
		answered, err := desk.human.Reply(ctx, samEntry, userHelpReply)
		if err != nil {
			t.Fatalf("answer #%s: %v", samEntry, err)
		}
		for _, core := range []*sidecar.Sidecar{phone.Core(), desk.laptop.Sidecar(), desk.spare.Sidecar()} {
			desk.awaitHint(ctx, t, core.Identity().ClientId, samEntry, uint32(answered.Seq))
		}
		// what support does to an item starts no turn of the agent that reported it: the notice waits in its inbox, and the
		// agent hears of it as Sam next speaks to it (DESIGN-COMPUTE 20.7, 28.9, owner decision 1477)
		calls := len(desk.model.Calls())
		if _, err := desk.human.MarkFixed(ctx, buildEntry, fixedIn, fixedText); err != nil {
			t.Fatalf("mark #%s fixed: %v", buildEntry, err)
		}
		agents := userBotAgentsClient(t, desk.laptop)
		untaken := func() ([]*sidecar.AgentMessageRead, error) {
			return agents.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: "builder"})
		}
		help1Await(ctx, t, "support's notice in the inbox of the agent that reported", func() (bool, error) {
			waiting, err := untaken()
			return len(waiting) == 1 && waiting[0].Message.Support != nil && waiting[0].Message.Support.Entry == buildEntry, err
		})
		if woken := len(desk.model.Calls()) - calls; woken != 0 {
			t.Fatalf("support's answer started %d requests of an idle agent, whose person asked for none", woken)
		}
		// a notice that the run hears of only after a turn's last request is read in the turn of Sam's next word
		for word, waits := 1, true; waits; word++ {
			text := fmt.Sprintf("Good morning, for the %d. time.", word)
			builder.work(ctx, t, text, safeUserSay(text, "Good morning."))
			waiting, err := untaken()
			if err != nil {
				t.Fatal(err)
			}
			waits = len(waiting) != 0
		}
		const asked = "What became of the build you reported?"
		results = builder.work(ctx, t, asked, safeUserTurn(asked, "s-read", "support_read", map[string]any{"entry": buildEntry}),
			safeDeskSay("s-read", "It is repaired."))
		if notices, want := help1NoticesBefore(t, desk.model, "s-read"), []string{"support item " + buildEntry + ": status, status fixed"}; !slices.Equal(notices, want) {
			t.Fatalf("the agent was told %q of support, want %q", notices, want)
		}
		if read := builder.ran(t, results, "s-read").Text; !strings.Contains(read, fixedText) || !strings.Contains(read, fixedIn) || strings.Contains(read, userHelpReply) {
			t.Fatalf("the agent read its item as %q", read)
		}

		want := map[string][]string{
			samEntry:   {"you: " + userHelpPersonText, "you: " + fileText, "reply of support: " + userHelpReply},
			buildEntry: {"builder: " + userHelpBuildText, "reply of support: " + fixedText},
			// the same line on each of his devices, sent or not
			failedEntry: {failedLine},
		}
		for name, app := range map[string]*sdk.Sidecar{"phone": phone, "laptop": desk.desktop} {
			desk.checkConversation(ctx, t, name, app, want)
			if item := help1ItemOf(t, app, buildEntry); item.Stub.Status != "fixed" || item.Stub.FixedIn != fixedIn {
				t.Fatalf("Sam's %s shows the fixed item as %+v", name, item.Stub)
			}
		}
		if fixed, err := desk.human.List(ctx, "fixed"); err != nil || len(fixed) != 1 || fixed[0].Id != buildEntry {
			t.Fatalf("the workspace lists %d fixed items: %v", len(fixed), err)
		}
		desk.checkStranger(ctx, t, samEntry)

		// what Sam takes back is gone at the workspace, its file with it, and from each device's conversation
		if err := phone.Support().Delete(samEntry); err != nil {
			t.Fatalf("take #%s back: %v", samEntry, err)
		}
		item, _ = service.shown(ctx, t, samEntry)
		if len(item.Body) != 0 || slices.ContainsFunc(item.Events, func(event *sidecartest.SupportDeskEvent) bool { return len(event.Body) != 0 || event.Attachment != "" }) ||
			len(service.bucket.of(samEntry)) != 0 || len(service.bucket.of(buildEntry)) != 1 {
			t.Fatalf("the workspace still holds of what Sam took back %+v and %d files", item, len(service.bucket.of(samEntry)))
		}
		for name, app := range map[string]*sdk.Sidecar{"phone": phone, "laptop": desk.desktop} {
			help1Await(ctx, t, "the item to leave Sam's "+name, func() (bool, error) { return help1ItemOf(t, app, samEntry) == nil, nil })
			if help1ItemOf(t, app, buildEntry) == nil {
				t.Fatalf("Sam's %s lost the item he kept", name)
			}
		}
		if err := service.party.Check(); err != nil {
			t.Fatal(err)
		}
		privacy.check(t)
	})
}
