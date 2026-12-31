//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// A draft submitted through the application's daemon API. The private MX and
// fixture proofs let the test stop the real SMTP edge just before it writes an envelope.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Dana's devices, as the close of MAIL-4's restart names them.
const (
	userMail4Laptop = "Dana's laptop"
	userMail4Phone  = "Dana's phone"
)

// MAIL-4's first internet send and a restart before the edge writes its cleared envelope. With chaos evs takes the approved
// draft into the outbox and its answer is lost.
func TestE2eUserMail4SendAcrossEdgeRestart(t *testing.T) {
	run := newUserVariantRun(t, "MAIL-4", userVariantHosted)
	closing := newCaseClose(t, run.Case, nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		proofReached := make(chan string, 1)
		envelopeHeld := make(chan struct{})
		onEnvelopeHeld := sync.OnceFunc(func() { close(envelopeHeld) })
		var startedEdge atomic.Bool
		var firstEnvelope sync.Once
		worldSettings := DefaultWorldSettings()
		closing.join(worldSettings)
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockSmtpedge, WorldBlockDns, WorldBlockDnsedge}
		worldSettings.SmtpFixtureVerifier = func(ctx context.Context) sidecar.SmtpProofVerifier {
			verifier := sidecartest.NewFakeSmtpProofVerifier(&sidecartest.FakeSmtpProofScript{
				HoldAfterClientRecords: 3, MailForwardedAtClientRecord: 5, OnRecordHeld: onEnvelopeHeld,
			})
			if startedEdge.Swap(true) {
				return verifier
			}
			return &mailRestartVerifier{SmtpProofVerifier: verifier, edgeCtx: ctx, onEnvelope: func(messageId string) {
				firstEnvelope.Do(func() { proofReached <- messageId })
			}}
		}
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		settings := defaultWorldSmokeMailSettings()
		prover := settings.Prover
		network, err := world.AddNetwork(ctx, "dana-mail", 2, func(_ string, deviceSettings *sidecar.SidecarSettings) {
			proverSettings := sidecartest.SmtpSendWorldProver(prover.DataProofByteCount)
			proverSettings.Measure = &sidecar.SmtpProverMeasure{
				DataProofBytes: prover.DataProofByteCount, DataBytesPerSecond: prover.DataBytesPerSecond,
				MeasureTime: time.Now(), UnitTime: prover.UnitTime, HeadByteCount: prover.HeadByteCount,
				HeaderRecordByteCount: prover.HeaderRecordByteCount, EnvelopeGroupCount: prover.EnvelopeGroupCount,
			}
			proverSettings.AwaitHeldEnvelope = func(ctx context.Context) error {
				select {
				case <-envelopeHeld:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			deviceSettings.Connect.SmtpProver = sidecartest.NewFakeSmtpProver(proverSettings)
			deviceSettings.Connect.SmtpSender.OutboxPollInterval = time.Second
			deviceSettings.Connect.SmtpSender.RetryFirstTimeout = time.Second
			deviceSettings.Connect.SmtpSender.RetryMaxTimeout = 5 * time.Second
		})
		if err != nil {
			t.Fatal(err)
		}
		owner, approverDevice := network.Owner(), network.Clients[1]
		if err := worldAgeNetwork(ctx, network.NetworkId, settings.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, owner, worldAclPolicy(settings.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallDeviceGate(ctx, owner, sidecar.SidecarActionAliasCreate); err != nil {
			t.Fatal(err)
		}
		anchors, err := world.dnssec.Anchors()
		if err != nil {
			t.Fatal(err)
		}
		senderSettings := sidecar.DefaultMailSettings()
		senderSettings.CheckInterval = settings.Mail.CheckInterval
		senderSettings.UnboundCheckInterval = settings.Mail.UnboundCheckInterval
		senderSettings.Receive.Enabled = false
		senderSettings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
			return &sidecar.MailSenderResolver{Doh: world.dnssec, Anchors: anchors, DialAuthority: world.dnssec.DialAuthority}, nil
		}
		if _, err := owner.Sidecar().MailWith(senderSettings); err != nil {
			t.Fatal(err)
		}
		ownerMail, err := world.StartMail(ctx, owner, false, settings.Mail)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, owner, ownerMail, settings.Mail); err != nil {
			t.Fatal(err)
		}
		if err := worldAgeMailEnable(ctx, network.NetworkId, settings.SenderMailAge); err != nil {
			t.Fatal(err)
		}
		if err := world.AwaitSockets(ctx, owner, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := world.StartMail(ctx, approverDevice, false, settings.Mail); err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatalf("registering the member's approval vault: %v", err)
		}
		senderRecord := bindUserMailApprovalRecord(ctx, t, owner, vaultId)
		approverRecord := bindUserMailApprovalRecord(ctx, t, approverDevice, vaultId)
		alias, err := ownerMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "dana"})
		if err != nil || !alias.Known {
			t.Fatalf("creating Dana's sender address: %v", err)
		}
		control, closeControl := openMailSendControl(ctx, t, owner.Sidecar())
		defer closeControl()
		shop := world.dnssec.sender
		draft := &sidecar.DaemonMailDraftParams{
			From: alias.Address, To: []string{shop.Address("accounts")},
			Subject: "Rehearsal room payment", Text: "Please send the invoice for the rehearsal room.",
		}
		capture := world.T3().Net().Capture()
		closing.Plant(capture, "a draft's subject", draft.Subject)
		closing.Plant(capture, "a draft's text", draft.Text)
		check := checkUserMailDraft(ctx, t, control, draft, shop.Domain(), settings.Mail)
		if sidecar.SmtpCheckPrediction(check.Prediction) != sidecar.SmtpCheckOk || check.ByteCount == 0 || check.ByteCount > check.CapByteCount {
			t.Fatalf("the composer's initial prediction for this small draft: %+v", check)
		}
		mailbox, err := ownerMail.SmtpMailbox()
		if err != nil {
			t.Fatal(err)
		}
		pending := &sidecar.DaemonMailSendReply{}
		if err := control.Call(ctx, sidecar.DaemonMethodMailSend, draft, false, pending); err != nil || pending.ApprovalId == nil || pending.SendId != nil || pending.SentCopy {
			t.Fatalf("the draft did not wait for a person's approval: %+v, %v", pending, err)
		}
		if entries, err := mailbox.ListOutbox(ctx); err != nil || len(entries) != 0 || shop.Mx().Connections() != 0 {
			t.Fatalf("the approval hold already queued mail or opened an SMTP connection: %v, %v", entries, err)
		}
		if err := flushCaseRecord(ctx, senderRecord); err != nil {
			t.Fatalf("filing the sender's approval request in the vault: %v", err)
		}
		filed, err := senderRecord.Approvals().Pending(ctx)
		if err != nil || !slices.ContainsFunc(filed, func(request *sidecar.RecordPendingApproval) bool {
			return request.LogId == vaultId && request.Request != nil && request.Request.ApprovalId() == *pending.ApprovalId
		}) {
			t.Fatalf("the sender's exact request did not land in the shared vault: %d pending, %v", len(filed), err)
		}
		preview := approveUserMailDraft(ctx, t, approverDevice.Sidecar(), owner.Sidecar().Identity().SidecarId, *pending.ApprovalId, draft, settings.Mail)
		showUserNet(closing, userMail4Phone, "the card of the draft", preview, draft.Subject, draft.Text, draft.To[0])
		if err := flushCaseRecord(ctx, approverRecord); err != nil {
			t.Fatalf("filing the other device's signed decision in the vault: %v", err)
		}
		if _, err := senderRecord.Approvals().Decision(ctx, *pending.ApprovalId); err != nil {
			t.Fatalf("reading the other device's signed decision from the vault: %v", err)
		}
		mailboxId, ok := worldMemberMailboxId(owner)
		if !ok {
			t.Fatal("Dana's laptop has no mailbox")
		}
		over := run.Disturb(t, world, 0, 1, userLostPush(1, mailboxId))
		queued := submitApprovedUserMail(ctx, t, control, draft, *pending.ApprovalId, settings.Mail)
		if !queued.SentCopy || len(queued.Recipients) != 1 || queued.Recipients[0].Address != draft.To[0] || queued.Recipients[0].Outcome != string(sidecar.MailSendQueued) {
			t.Fatalf("the approved draft did not queue exactly one recipient: %+v", queued)
		}
		over()

		var provedMessageId string
		proofCtx, cancelProof := context.WithTimeout(ctx, settings.Mail.Timeout)
		defer cancelProof()
		select {
		case provedMessageId = <-proofReached:
		case <-proofCtx.Done():
			t.Fatalf("the approved draft did not reach its envelope proof: %v", proofCtx.Err())
		}
		entries, err := mailbox.ListOutbox(ctx)
		if err != nil || len(entries) != 1 {
			t.Fatalf("the held SMTP connection's outbox: %v, %v", entries, err)
		}
		file, err := mailbox.ReadOutbox(ctx, entries[0])
		if err != nil {
			t.Fatal(err)
		}
		signed, err := sidecar.VerifySmtpOutboxEntry(file, func(sidecarId sidecar.Id) []byte {
			return worldConsentedMemberKey(owner, sidecarId)
		})
		if err != nil || signed.SignerId != owner.Sidecar().Identity().SidecarId || signed.Message.SendId != *queued.SendId ||
			!slices.Equal(signed.Message.Recipients, draft.To) {
			t.Fatalf("the enrolled device did not sign the queued draft: %v", err)
		}
		mx := shop.Mx()
		var sawEhlo bool
		for _, event := range mx.Events() {
			sawEhlo = sawEhlo || (event.Secure && strings.HasPrefix(event.Command, "EHLO "))
			if strings.HasPrefix(event.Command, "MAIL ") || strings.HasPrefix(event.Command, "RCPT ") ||
				strings.HasPrefix(event.Command, "DATA") || strings.HasPrefix(event.Command, "BDAT ") {
				t.Fatalf("the edge wrote %q to the MX while the envelope was held", event.Command)
			}
		}
		if !sawEhlo || len(mx.Transactions()) != 0 {
			t.Fatal("the authenticated MX did not remain between EHLO and MAIL while the envelope was held")
		}
		if err := world.Restart(WorldBlockSmtpedge); err != nil {
			t.Fatalf("restarting the SMTP edge before it writes the envelope: %v", err)
		}
		result := awaitUserMailControlSend(ctx, t, world, owner, control, *queued.SendId, settings.Mail)
		if result.Domain != shop.Domain() || sidecar.SmtpTlsLevel(result.TlsLevel) != sidecar.SmtpTlsLevelDane {
			t.Fatalf("the restarted edge did not deliver to the authenticated MX: %+v", result)
		}
		transactions := mx.Transactions()
		if len(transactions) != 1 || !transactions[0].Secure || !slices.Equal(transactions[0].Recipients, []string{"<" + draft.To[0] + ">"}) ||
			uint32(transactions[0].Mode) != result.Mode || mx.Connections() < 2 {
			t.Fatalf("expected one TLS transaction after the restart, got %d deliveries across %d connections", len(transactions), mx.Connections())
		}
		wire := transactions[0]
		message, err := mail.ReadMessage(bytes.NewReader(wire.Message))
		if err != nil {
			t.Fatal(err)
		}
		from, err := mail.ParseAddress(message.Header.Get("From"))
		if err != nil || from.Address != draft.From || message.Header.Get("Subject") != draft.Subject || message.Header.Get("Message-ID") != "<"+provedMessageId+">" {
			t.Fatalf("the MX did not read the same approved draft after restart: %v", err)
		}
		body, err := io.ReadAll(io.LimitReader(message.Body, 1024))
		if err != nil || strings.TrimSpace(string(body)) != draft.Text {
			t.Fatalf("the message text changed on retry: %v", err)
		}
		_, senderDomain, _ := strings.Cut(draft.From, "@")
		if err := mailCheckMxDkim(ctx, world, &mailExpected{Token: draft.Subject, Network: &mailNetwork{Domain: senderDomain}}, &mailMxMessage{Transaction: wire}); err != nil {
			t.Fatal(err)
		}
		check = checkUserMailDraft(ctx, t, control, draft, shop.Domain(), settings.Mail)
		if check.Mode != result.Mode || sidecar.SmtpCheckPrediction(check.Prediction) != sidecar.SmtpCheckOk {
			t.Fatalf("the composer did not learn the recipient's mode from its result: %+v, %+v", check, result)
		}
		replayed := &sidecar.DaemonMailSendReply{}
		if err := control.Call(ctx, sidecar.DaemonMethodMailSend, draft, false, replayed); err != nil || replayed.SendId == nil || *replayed.SendId != *queued.SendId || replayed.ApprovalId != nil {
			t.Fatalf("retrying the approved draft did not return the original send: %+v, %v", replayed, err)
		}
		if count := len(mx.Transactions()); count != 1 {
			t.Fatalf("the MX accepted the prepared draft %d times", count)
		}
		shown, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		showUserNet(closing, userMail4Laptop, "what became of the send", string(shown), shop.Domain(), fmt.Sprintf(`"outcome":%d`, sidecar.SmtpOutcomeSent))
		// the edge fell before the envelope and Dana sent the draft twice, and the shop took it once
		const delivery = "a message at the shop"
		closing.Effects().Did(delivery, provedMessageId)
		closing.Effects().Read(delivery, func(context.Context) ([]string, error) {
			ids := []string{}
			for _, transaction := range mx.Transactions() {
				taken, err := mail.ReadMessage(bytes.NewReader(transaction.Message))
				if err != nil {
					return nil, err
				}
				ids = append(ids, strings.Trim(taken.Header.Get("Message-ID"), "<>"))
			}
			return ids, nil
		})
		closing.expect(&caseNetwork{
			network: network.T3Network, client: owner.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				owner.Sidecar().Identity().SidecarId: userMail4Laptop, approverDevice.Sidecar().Identity().SidecarId: userMail4Phone,
			},
			draws:      map[string]int64{sidecar.QuotaMeterEvs: 1, sidecar.QuotaMeterSmtp: int64(len(draft.Text))},
			statements: []string{"sidecar_admit by " + userMail4Laptop, "repo_create(mailcfg) by " + userMail4Laptop, "repo_create(mailbox) by " + userMail4Laptop},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Each connection uses the existing scripted proof gate. Every cleared envelope stays at the old edge until it stops.
type mailRestartVerifier struct {
	sidecar.SmtpProofVerifier
	edgeCtx    context.Context
	onEnvelope func(string)
}

func (self *mailRestartVerifier) NewSmtpProofSession(preamble *sidecar.SmtpProofPreamble) (sidecar.SmtpProofSession, error) {
	session, err := self.SmtpProofVerifier.NewSmtpProofSession(preamble)
	if err != nil {
		return nil, err
	}
	return &mailRestartProofSession{SmtpProofSession: session, verifier: self, messageId: preamble.MessageId}, nil
}

type mailRestartProofSession struct {
	sidecar.SmtpProofSession
	verifier  *mailRestartVerifier
	messageId string
}

func (self *mailRestartProofSession) VerifyPart(ctx context.Context, part *sidecar.SmtpProofPart) ([][]byte, error) {
	cleared, err := self.SmtpProofSession.VerifyPart(ctx, part)
	if err != nil || part.Index != 2 || len(cleared) == 0 {
		return cleared, err
	}
	self.verifier.onEnvelope(self.messageId)
	select {
	case <-self.verifier.edgeCtx.Done():
		return nil, sidecar.ErrSmtpRecordCut
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Opens the ordinary member Record on the device's verified EVS replica and prepares its own stream in each of its logs. A
// device new to a Team waits there for the keys of the Team's logs, which the Team's devices wrap to it one after another.
func bindUserMailApprovalRecord(ctx context.Context, t testing.TB, device *sidecart3.T3Device, vaultId sidecar.Id) *sidecar.SidecarRecord {
	t.Helper()
	if _, err := worldKeysAwaitGeneration(ctx, device, vaultId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("opening the approval vault on an enrolled device: %v", err)
	}
	record, err := device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(device.Follower().Client(), device.Sidecar().EvsClient()); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, device.Name+"'s own streams in its logs", func(ctx context.Context) (bool, error) {
		err := record.PrepareDirectWrites(ctx)
		if errors.Is(err, sidecar.ErrGkmUnavailable) || errors.Is(err, sidecar.ErrGkmKeyMissing) {
			return false, nil
		}
		return err == nil, err
	})
	return record
}

// Opens the daemon's ordinary same-user control socket with its stock mail methods and the enrolled device.
func openMailSendControl(ctx context.Context, t testing.TB, device *sidecar.Sidecar) (*sidecar.DaemonClient, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ur-send-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: "mail-send", StateDirectory: dir, SocketPath: path, Version: sidecar.Version,
		Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	closeDaemon := sync.OnceFunc(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("closing the mail control daemon: %v", err)
		}
	})
	t.Cleanup(closeDaemon)
	for _, method := range sidecar.DaemonMailSendMethods(nil) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	if err := daemon.AddSidecar(device.Identity().NetworkId, device); err != nil {
		t.Fatal(err)
	}
	control, err := sidecar.DialDaemon(ctx, path, &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl, Version: sidecar.Version, Pid: int64(os.Getpid())})
	if err != nil {
		t.Fatal(err)
	}
	closeControl := sync.OnceFunc(func() {
		control.Close()
		closeDaemon()
	})
	t.Cleanup(closeControl)
	return control, closeControl
}

// Verifies that the application's preflight returns the sending host's prediction and measured DATA cap.
func checkUserMailDraft(ctx context.Context, t testing.TB, control *sidecar.DaemonClient, draft *sidecar.DaemonMailDraftParams, domain string, settings *WorldMailSettings) *sidecar.DaemonMailDomainCheck {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		reply := &sidecar.DaemonMailSendCheckReply{}
		err := control.Call(ctx, sidecar.DaemonMethodMailCheckSend, draft, false, reply)
		if err == nil && len(reply.Domains) == 1 && reply.Domains[0].Domain == domain && reply.Domains[0].CapByteCount != 0 {
			return reply.Domains[0]
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for the application's preflight: %+v, %v (%v)", reply, err, ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Lets the other enrolled device render the live request and sign the decision on its own device channel.
func approveUserMailDraft(ctx context.Context, t testing.TB, device *sidecar.Sidecar, requesterId, approvalId sidecar.Id, draft *sidecar.DaemonMailDraftParams, settings *WorldMailSettings) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	approver, err := device.ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	approver = approver.ForHost(sidecar.ApprovalHostAppLocal)
	for {
		requests, err := approver.Pending(ctx)
		if err == nil {
			for _, request := range requests {
				if request.ApprovalId != approvalId {
					continue
				}
				if request.Render == nil || request.Channel != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE || !slices.Contains(request.Decisions, sidecar.SidecarDecisionApprove) {
					t.Fatalf("the other device did not show a decision it could sign: %+v", request)
				}
				if request.Render.Kind != sidecar.SidecarActionMail || request.Render.RequesterSidecarId != requesterId || !strings.Contains(request.Render.Preview, draft.Subject) {
					t.Fatalf("the other device did not show the sender's draft: %+v", request.Render)
				}
				if err := approver.Decide(ctx, approvalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: request.RequestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
					t.Fatal(err)
				}
				said := []string{request.Render.Preview}
				for _, field := range request.Render.Fields {
					said = append(said, field.Name+": "+field.Value)
				}
				return strings.Join(said, "\n")
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the other device never showed the draft's request: %v (%v)", err, ctx.Err())
			return ""
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Submits the same draft again once its signed decision reaches the sender.
func submitApprovedUserMail(ctx context.Context, t testing.TB, control *sidecar.DaemonClient, draft *sidecar.DaemonMailDraftParams, approvalId sidecar.Id, settings *WorldMailSettings) *sidecar.DaemonMailSendReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		reply := &sidecar.DaemonMailSendReply{}
		if err := control.Call(ctx, sidecar.DaemonMethodMailSend, draft, false, reply); err != nil {
			t.Fatal(err)
		}
		if reply.SendId != nil && reply.ApprovalId == nil {
			return reply
		}
		if reply.ApprovalId == nil || *reply.ApprovalId != approvalId {
			t.Fatalf("resubmitting the same draft changed its approval: %+v", reply)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the sender never used the signed approval: %v", ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Polls the application's durable per-domain result across the edge restart.
func awaitUserMailControlSend(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, control *sidecar.DaemonClient, sendId sidecar.Id, settings *WorldMailSettings) *sidecar.DaemonMailDomainOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	// what the device last answered, which the call the deadline cuts off does not replace
	last := &sidecar.DaemonMailSendResultReply{}
	for {
		reply := &sidecar.DaemonMailSendResultReply{}
		err := control.Call(ctx, sidecar.DaemonMethodMailSendResult, &sidecar.DaemonMailSendResultParams{SendId: &sendId}, false, reply)
		if err == nil {
			last = reply
		}
		if err == nil && len(reply.Domains) == 1 {
			outcome := reply.Domains[0]
			switch sidecar.SmtpOutcomeKind(outcome.Outcome) {
			case sidecar.SmtpOutcomeSent:
				return outcome
			case sidecar.SmtpOutcomeQueued, sidecar.SmtpOutcomeDeferred:
			default:
				t.Fatalf("the resumed SMTP send failed: %+v", outcome)
			}
		}
		select {
		case <-ctx.Done():
			lines := slices.DeleteFunc(world.SidecarLogLines(device.Name), func(line string) bool {
				return !strings.Contains(line, "smtp") && !strings.Contains(line, "mail")
			})
			answered, _ := json.Marshal(last)
			t.Fatalf("the application's send result did not become sent: %s, %v (%v); %s's mail lines:\n%s",
				answered, err, ctx.Err(), device.Name, strings.Join(lines, "\n"))
		case <-time.After(settings.RetryInterval):
		}
	}
}
