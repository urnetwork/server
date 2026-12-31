//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// MAIL-4 through the hosted mail stack, with private MX peers, DNS, MTA-STS
// policies and the existing scripted SMTP proof pair.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/netip"
	"net/textproto"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

func TestE2eUserMail4(t *testing.T) {
	stock := readUserMail4StockRun(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	closing := newCaseClose(t, "MAIL-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const daneDomain = "studio-mail.example"
		const stsDomain = "print-mail.example"
		const looseDomain = "paper-mail.example"
		const dataCap = 4096
		fixture, err := sidecartest.NewMxWorld(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer fixture.Wait()
		newMx := func(domain string, script *sidecartest.MxScript) *sidecartest.ScriptedMx {
			t.Helper()
			mx, err := sidecartest.NewScriptedMx("mx."+domain, script, nil)
			if err != nil {
				t.Fatal(err)
			}
			return mx
		}
		register := func(domain string, address string, mx sidecartest.MxServer, tlsa ...*sidecar.SmtpTlsaRecord) {
			t.Helper()
			host := "mx." + domain
			if err := fixture.AddZone(domain, nil); err != nil {
				t.Fatal(err)
			}
			if err := fixture.SetMx(domain, &sidecar.SmtpMxHost{Preference: 10, Host: host}); err != nil {
				t.Fatal(err)
			}
			if err := fixture.AddMx(host, netip.MustParseAddr(address), mx, tlsa...); err != nil {
				t.Fatal(err)
			}
		}
		daneScript := sidecartest.DefaultMxScript()
		daneScript.RcptReplies["departed"] = "550 5.1.1 The studio account has closed"
		dane := newMx(daneDomain, daneScript)
		temporaryScript := sidecartest.DefaultMxScript()
		temporaryScript.Banner = "421 4.3.2 The studio server will be back shortly"
		retryingDane := &userMail4RetryMx{available: dane, unavailable: newMx(daneDomain, temporaryScript)}
		register(daneDomain, "192.0.2.90", retryingDane, sidecartest.MxTlsaFor(dane.Certificate()))
		sts := newMx(stsDomain, sidecartest.SmtpDataOnlyMxScript())
		register(stsDomain, "192.0.2.91", sts)
		const stsPolicyId = "studioV1"
		stsPolicy := "version: STSv1\nmode: enforce\nmx: mx." + stsDomain + "\nmax_age: 3600\n"
		if err := fixture.SetMtaStsPolicy(stsDomain, stsPolicyId, stsPolicy); err != nil {
			t.Fatal(err)
		}
		// Validate the fixture through the real discovery and policy parser without
		// sharing a cache with the hosted sender, which must discover it itself.
		stsProbe := sidecar.NewSmtpMtaSts(worldFixtureMxDoh{mx: fixture}, fixture.MtaStsTransport(),
			sidecartest.NewFakeStore().Root(), sidecar.DefaultSmtpSenderSettings(), sidecar.RealClock{})
		policy, err := stsProbe.Policy(t.Context(), stsDomain)
		if err != nil || policy == nil || policy.Id != stsPolicyId || !policy.Enforced() || !policy.MatchesMx("mx."+stsDomain) {
			t.Fatalf("the private print MX's enforced MTA-STS policy could not be discovered: %+v, %v", policy, err)
		}
		roots := x509.NewCertPool()
		roots.AddCert(sts.Certificate())
		loose := newMx(looseDomain, nil)
		register(looseDomain, "192.0.2.92", loose)

		envelopeHeld := make(chan struct{})
		proofReached := make(chan string, 1)
		onEnvelopeHeld := sync.OnceFunc(func() { close(envelopeHeld) })
		proofScript := &sidecartest.FakeSmtpProofScript{
			HoldAfterClientRecords: 3, MailForwardedAtClientRecord: userMail4EnvelopeRecord, OnRecordHeld: onEnvelopeHeld,
		}
		resumedVerifier := sidecartest.NewFakeSmtpProofVerifier(proofScript)
		var startedEdge atomic.Bool
		var firstEnvelope sync.Once
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockSmtpedge, WorldBlockDns, WorldBlockDnsedge}
		worldSettings.SmtpFixtureMx = fixture
		worldSettings.SmtpFixtureVerifier = func(ctx context.Context) sidecar.SmtpProofVerifier {
			if startedEdge.Swap(true) {
				return resumedVerifier
			}
			verifier := sidecartest.NewFakeSmtpProofVerifier(proofScript)
			return &mailRestartVerifier{SmtpProofVerifier: verifier, edgeCtx: ctx, onEnvelope: func(messageId string) {
				firstEnvelope.Do(func() { proofReached <- messageId })
			}}
		}
		joinUserMailWorld(closing, worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		settings := defaultWorldSmokeMailSettings()
		network, err := world.AddNetwork(ctx, "dana-mail-variants", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		owner, phone := network.Owner(), network.Clients[1]
		if err := worldAgeNetwork(ctx, network.NetworkId, settings.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		// The transport matrix needs six or more MAIL connections, including the
		// final SMTP refusal. Use the normal paid Pro tier with limits enforced.
		if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
			t.Fatal(err)
		}
		status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/smtp/status", owner.Bearer(), nil)
		var smtpStatus model.SmtpStatusResult
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &smtpStatus) != nil ||
			smtpStatus.Tier != string(model.NetworkTierPro) || !smtpStatus.Enforced {
			t.Fatalf("the sender did not see the verified Pro SMTP limits: HTTP %d, tier %q, enforced %t, %v", status, smtpStatus.Tier, smtpStatus.Enforced, err)
		}
		caps := []string{smtpedgeservice.SmtpLimitConnectionsPerDay, smtpedgeservice.SmtpLimitBurst, smtpedgeservice.SmtpLimitBurstWindow,
			smtpedgeservice.SmtpLimitConcurrentConnections, smtpedgeservice.SmtpLimitRecipientsPerDay, smtpedgeservice.SmtpLimitRecipientsPerMessage,
			smtpedgeservice.SmtpLimitMessageBytes}
		for _, key := range caps {
			want := worldSettings.ProSidecarLimits[key]
			if got := smtpStatus.Limits[key]; got != want || want <= 0 {
				t.Fatalf("the verified Pro SMTP limit %s was %d, want %d", key, got, want)
			}
		}
		t.Logf("SMTP status reports tier %s, %d connections/day, %d per burst window, and %d concurrent connections",
			smtpStatus.Tier, smtpStatus.Limits[smtpedgeservice.SmtpLimitConnectionsPerDay], smtpStatus.Limits[smtpedgeservice.SmtpLimitBurst],
			smtpStatus.Limits[smtpedgeservice.SmtpLimitConcurrentConnections])
		if _, err := world.SaveAclPolicy(ctx, network, owner, worldAclPolicy(settings.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallDeviceGate(ctx, owner, sidecar.SidecarActionAliasCreate); err != nil {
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
		if _, err := world.StartMail(ctx, phone, false, settings.Mail); err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		writer := bindUserMailApprovalRecord(ctx, t, owner, vaultId)
		approverRecord := bindUserMailApprovalRecord(ctx, t, phone, vaultId)
		approver, err := phone.Sidecar().ApprovalApprover()
		if err != nil {
			t.Fatal(err)
		}
		approver = approver.ForHost(sidecar.ApprovalHostAppLocal)
		alias, err := ownerMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "dana"})
		if err != nil || alias == nil || !alias.Known {
			t.Fatalf("creating Dana's sender address: %v", err)
		}
		_, senderDomain, _ := strings.Cut(alias.Address, "@")
		settings.Prover.DataProofByteCount = dataCap
		settings.Prover.FixtureRoots = roots
		settings.Prover.Sender = func(sender *sidecar.SmtpSenderSettings) {
			sender.RetryFirstTimeout = time.Second
			sender.RetryMaxTimeout = 5 * time.Second
			sender.OutboxPollInterval = time.Second
		}
		settings.Prover.Prover = func(prover *sidecartest.FakeSmtpProverSettings) {
			prover.AwaitHeldEnvelope = func(ctx context.Context) error {
				select {
				case <-envelopeHeld:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		sender, err := world.StartMailSender(ctx, owner, ownerMail, settings.Prover)
		if err != nil {
			t.Fatal(err)
		}
		defer sender.Stop()
		// The fixture composes the sender as a separate host. Its real TLS
		// policy supplies the allowance effect's lookup to the owner's gate.
		removeAllowanceLookup := owner.Sidecar().RegisterEffectLookup(sidecar.SidecarActionMailTlsUnauthenticated, sender.Policy.Lookup)
		defer removeAllowanceLookup()
		mailbox, err := ownerMail.SmtpMailbox()
		if err != nil {
			t.Fatal(err)
		}
		approve := func(pending *sidecar.ApprovalPendingError, kind sidecar.SidecarActionKind,
			matches func(*sidecar.SidecarRequestItem) bool) *sidecar.StoredApprovalDecision {
			t.Helper()
			approveCtx, cancel := context.WithTimeout(ctx, settings.Mail.Timeout)
			defer cancel()
			if err := flushCaseRecord(approveCtx, writer); err != nil {
				t.Fatalf("filing the sender's signed approval request for %v: %v", kind, err)
			}
			for {
				items, err := approver.Pending(approveCtx)
				if err == nil {
					for _, item := range items {
						if item.ApprovalId != pending.ApprovalId {
							continue
						}
						if item.Channel != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE || item.Render == nil ||
							item.Render.Kind != kind || item.Render.RequesterSidecarId != owner.Sidecar().Identity().SidecarId ||
							!slices.Contains(item.Decisions, sidecar.SidecarDecisionApprove) || !matches(item) {
							t.Fatalf("the phone displayed a different request for %v: %+v", kind, item)
						}
						if err := approver.Decide(approveCtx, pending.ApprovalId, &sidecar.SidecarRequestDecision{
							Decision: sidecar.SidecarDecisionApprove, RequestSha256: item.RequestSha256,
						}, sidecar.SidecarActConfirmed, nil); err != nil {
							t.Fatalf("approve the phone's displayed request for %v: %v", kind, err)
						}
						if err := flushCaseRecord(approveCtx, approverRecord); err != nil {
							t.Fatalf("file the phone's signed decision for %v: %v", kind, err)
						}
						decision, err := writer.Approvals().Decision(approveCtx, pending.ApprovalId)
						if err != nil || decision == nil || decision.Signed == nil ||
							decision.Decision.GetDecision() != uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE) {
							t.Fatalf("Dana did not independently read the signed approval for %v: %v", kind, err)
						}
						return decision
					}
				}
				select {
				case <-approveCtx.Done():
					t.Fatalf("waiting for the phone's signed approval request for %v: %v (%v)", kind, approveCtx.Err(), err)
				case <-time.After(settings.Mail.RetryInterval):
				}
			}
		}
		queue := func(subject string, recipients []string, submit func(context.Context) (*sidecar.MailSendResult, error)) *sidecar.MailSendResult {
			t.Helper()
			before, err := mailbox.ListOutbox(ctx)
			if err != nil {
				t.Fatal(err)
			}
			queued, err := submit(ctx)
			var pending *sidecar.ApprovalPendingError
			if queued != nil || !errors.As(err, &pending) {
				t.Fatalf("%q did not await a signed approval: %v", subject, err)
			}
			outbox, err := mailbox.ListOutbox(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range outbox {
				if !slices.ContainsFunc(before, func(previous []byte) bool { return bytes.Equal(previous, key) }) {
					t.Fatalf("the unapproved draft %q already reached the outbox", subject)
				}
			}
			approve(pending, sidecar.SidecarActionMail, func(item *sidecar.SidecarRequestItem) bool {
				want := slices.Clone(recipients)
				slices.Sort(want)
				for _, field := range item.Render.Fields {
					if field.Name == "recipients" {
						got := strings.Split(field.Value, ", ")
						slices.Sort(got)
						return strings.Contains(item.Render.Preview, subject) && slices.Equal(got, want)
					}
				}
				return false
			})
			resumeCtx, cancel := context.WithTimeout(ctx, settings.Mail.Timeout)
			defer cancel()
			for {
				queued, err = submit(resumeCtx)
				var waiting *sidecar.ApprovalPendingError
				if !errors.As(err, &waiting) {
					break
				}
				if waiting.ApprovalId != pending.ApprovalId {
					t.Fatalf("the signed draft %q filed a new approval", subject)
				}
				select {
				case <-resumeCtx.Done():
					t.Fatalf("waiting for the sender to apply the signed decision for %q: %v", subject, resumeCtx.Err())
				case <-time.After(settings.Mail.RetryInterval):
				}
			}
			if err != nil || queued == nil || queued.SendId == (sidecar.Id{}) || !queued.SentCopy || len(queued.Recipients) != len(recipients) {
				t.Fatalf("the approved draft %q did not queue its exact recipients: %+v, %v", subject, queued, err)
			}
			for index, recipient := range queued.Recipients {
				if recipient.Address != recipients[index] || recipient.Outcome != sidecar.MailSendQueued {
					t.Fatalf("%q returned a different queued recipient: %+v", subject, recipient)
				}
			}
			return queued
		}
		capture := world.T3().Net().Capture()
		orderText := "Please confirm the rehearsal order. " + capture.CanaryText("the text of Dana's message")
		draft := func(subject, recipient string) *sidecar.MailSendArgs {
			return &sidecar.MailSendArgs{From: alias.Address, To: []string{recipient}, Subject: subject, Text: orderText}
		}
		sendDraft := func(args *sidecar.MailSendArgs) *sidecar.MailSendResult {
			return queue(args.Subject, args.To, func(ctx context.Context) (*sidecar.MailSendResult, error) { return ownerMail.Send(ctx, args) })
		}
		await := func(phase string, sendId sidecar.Id, done func(*sidecar.SmtpSendResult) bool) *sidecar.SmtpSendResult {
			t.Helper()
			result, err := world.AwaitMailSendResult(ctx, sender, ownerMail, sendId, done, settings.Mail)
			if err != nil {
				diagnosticsCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				latest, readErr := ownerMail.SendResult(diagnosticsCtx, sendId)
				if latest != nil {
					result = latest
				}
				t.Fatalf("%s: %s (wait %v, last read %v); private MX connections/accepted DANE %d/%d, temporary DANE %d, MTA-STS %d/%d, allowed TLS %d/%d",
					phase, describeUserMail4Outcomes(result), errors.Unwrap(err), readErr,
					dane.Connections(), len(dane.Transactions()), retryingDane.unavailable.Connections(), sts.Connections(), len(sts.Transactions()),
					loose.Connections(), len(loose.Transactions()))
			}
			return result
		}
		awaitFinal := func(phase string, sendId sidecar.Id, domainCount int) *sidecar.SmtpSendResult {
			return await(phase, sendId, func(result *sidecar.SmtpSendResult) bool {
				return len(result.Domains) == domainCount && !slices.ContainsFunc(result.Domains, func(domain *sidecar.SmtpDomainOutcome) bool {
					return domain.Outcome == sidecar.SmtpOutcomeQueued || domain.Outcome == sidecar.SmtpOutcomeDeferred
				})
			})
		}
		sendAtCheckpoint := func(checkpoint string, mx *sidecartest.ScriptedMx, args *sidecar.MailSendArgs) *sidecar.MailSendResult {
			t.Helper()
			if !stock.cutsAt(checkpoint) {
				return sendDraft(args)
			}
			edge := world.Block(WorldBlockSmtpedge)
			if edge.RunCount() != 2 || stock.cutSendId != (sidecar.Id{}) {
				t.Fatal("the additional MAIL-4 outage must follow the prescribed edge restart and occur once")
			}
			api := world.T3().Api()
			observer := &http.Client{Transport: api.Transport(), Timeout: 3 * time.Second}
			statusURL := api.ServiceOrigin(WorldBlockSmtpedge) + "/status"
			requireUserMail4EdgeStatus(ctx, t, observer, statusURL, http.StatusOK)
			if err := world.Stop(WorldBlockSmtpedge); err != nil {
				t.Fatalf("stop the private SMTP edge at %s: %v", checkpoint, err)
			}
			requireUserMail4EdgeStatus(ctx, t, observer, statusURL, http.StatusServiceUnavailable)
			connections, transactions := mx.Connections(), len(mx.Transactions())
			queued := sendDraft(args)
			_, domain, valid := sidecar.SplitSmtpEnvelopeAddress(args.To[0])
			if !valid {
				t.Fatalf("the selected %s recipient has no SMTP domain", checkpoint)
			}
			readCtx, cancelRead := context.WithTimeout(ctx, 5*time.Second)
			defer cancelRead()
			pending, err := world.AwaitMailSendResult(readCtx, sender, ownerMail, queued.SendId, func(result *sidecar.SmtpSendResult) bool {
				if len(result.Domains) != 1 || result.Domains[0].Domain != domain {
					return false
				}
				state := result.Domains[0].Outcome
				return state == sidecar.SmtpOutcomeQueued || state == sidecar.SmtpOutcomeDeferred
			}, settings.Mail)
			if err != nil || pending == nil || len(pending.EffectKey) != sha256.Size {
				t.Fatalf("the approved %s draft had no readable pending outbox effect during the outage: %v", checkpoint, err)
			}
			requireUserMail4EdgeStatus(ctx, t, observer, statusURL, http.StatusServiceUnavailable)
			messageId := sidecar.MailOutboxMessageId(queued.SendId, senderDomain)
			if mx.Connections() != connections || len(mx.Transactions()) != transactions || slices.ContainsFunc(resumedVerifier.Sessions(),
				func(session *sidecartest.FakeSmtpProofSession) bool { return session.Preamble().MessageId == messageId }) {
				t.Fatalf("the private MX or the verifier saw the %s draft while the edge was stopped", checkpoint)
			}
			if err := world.Start(WorldBlockSmtpedge); err != nil {
				t.Fatalf("start the private SMTP edge after %s: %v", checkpoint, err)
			}
			requireUserMail4EdgeStatus(ctx, t, observer, statusURL, http.StatusOK)
			if edge.RunCount() != 3 {
				t.Fatal("the private SMTP edge did not start a new host run")
			}
			stock.cutSendId = queued.SendId
			stock.cutEffect = bytes.Clone(pending.EffectKey)
			t.Logf("MAIL-4 seed %d queued the signed %s draft during a private SMTP edge HTTP 503 with no MX connection or proof session",
				stock.seed, checkpoint)
			return queued
		}
		checkSingle := func(sendId sidecar.Id, domain string, kind sidecar.SmtpOutcomeKind, mode sidecar.SmtpMode, level sidecar.SmtpTlsLevel) *sidecar.SmtpDomainOutcome {
			t.Helper()
			result := awaitFinal(domain+" terminal outcome", sendId, 1)
			outcome := result.Domains[0]
			if outcome.Domain != domain || outcome.Outcome != kind || outcome.Mode != mode || outcome.TlsLevel != level {
				t.Fatalf("the %s outcome was %+v, wanted outcome %d, mode %d and TLS level %d", domain, outcome, kind, mode, level)
			}
			if stock != nil && stock.cutSendId == sendId {
				if !bytes.Equal(result.EffectKey, stock.cutEffect) {
					t.Fatal("the recovered SMTP edge completed a different outbox effect")
				}
				stock.verifiedCuts++
				t.Logf("MAIL-4 seed %d completed the original %s outbox effect after edge recovery", stock.seed, stock.checkpoint)
			}
			return outcome
		}

		first := draft("Rehearsal invoice", "accounts@"+daneDomain)
		check, err := ownerMail.CheckSend(ctx, first)
		if err != nil || check == nil || len(check.Domains) != 1 || check.Domains[0].Domain != daneDomain ||
			check.Domains[0].Prediction != sidecar.SmtpCheckOk || check.Domains[0].CapByteCount != dataCap || dane.Connections() != 0 {
			t.Fatalf("the native composer did not price the single draft without contacting the MX: %+v, %v", check, err)
		}
		initial := sendDraft(first)
		proofCtx, cancelProof := context.WithTimeout(ctx, settings.Mail.Timeout)
		defer cancelProof()
		select {
		case messageId := <-proofReached:
			if messageId != sidecar.MailOutboxMessageId(initial.SendId, senderDomain) {
				t.Fatal("the proof reached the edge for a different draft")
			}
		case <-proofCtx.Done():
			t.Fatalf("the first envelope proof did not reach the edge: %v", proofCtx.Err())
		}
		if !slices.ContainsFunc(dane.Events(), func(event *sidecartest.MxEvent) bool {
			return event.Secure && strings.HasPrefix(event.Command, "EHLO ")
		}) || len(dane.Transactions()) != 0 {
			t.Fatal("the DANE peer did not stop at secure EHLO for the held proof")
		}
		requireUserMail4NoEnvelope(t, dane.Events())
		if err := world.Restart(WorldBlockSmtpedge); err != nil {
			t.Fatal(err)
		}
		checkSingle(initial.SendId, daneDomain, sidecar.SmtpOutcomeSent, sidecar.SmtpModeBdat, sidecar.SmtpTlsLevelDane)
		checkUserMail4VerifiedEnvelope(t, resumedVerifier, sidecar.MailOutboxMessageId(initial.SendId, senderDomain), daneDomain, sidecar.SmtpModeBdat, 1)
		firstWire := checkUserMail4Transaction(ctx, t, world, dane.Transactions(), 1, first.To, first.Subject, alias.Address, senderDomain,
			sidecar.MailOutboxMessageId(initial.SendId, senderDomain), sidecar.SmtpModeBdat)
		if encoding := firstWire.Header.Get("Content-Transfer-Encoding"); encoding != "quoted-printable" {
			t.Fatalf("the first MX copy's text is encoded as %q", encoding)
		}
		firstBody, err := io.ReadAll(quotedprintable.NewReader(firstWire.Body))
		if err != nil || strings.TrimSpace(string(firstBody)) != first.Text {
			t.Fatalf("the first MX copy did not carry the approved text: %v", err)
		}
		t.Log("The real edge restarted after the held envelope proof and the DANE peer received the first draft once")

		stsWarm := draft("Small print order", "desk@"+stsDomain)
		stsSend := sendAtCheckpoint(userMail4StsCheckpoint, sts, stsWarm)
		checkSingle(stsSend.SendId, stsDomain, sidecar.SmtpOutcomeSent, sidecar.SmtpModeData, sidecar.SmtpTlsLevelMtaSts)
		checkUserMail4VerifiedEnvelope(t, resumedVerifier, sidecar.MailOutboxMessageId(stsSend.SendId, senderDomain), stsDomain, sidecar.SmtpModeData, 1)
		checkUserMail4Transaction(ctx, t, world, sts.Transactions(), 1, stsWarm.To, stsWarm.Subject, alias.Address, senderDomain,
			sidecar.MailOutboxMessageId(stsSend.SendId, senderDomain), sidecar.SmtpModeData)
		t.Log("The MTA-STS peer accepted one verified secure DATA transaction and the sender recorded an MTA-STS outcome")
		blocked := sendDraft(draft("Unapproved transport", "desk@"+looseDomain))
		blockedOutcome := awaitFinal("unauthenticated peer prior to signed allowance", blocked.SendId, 1).Domains[0]
		if blockedOutcome.Domain != looseDomain || blockedOutcome.Outcome != sidecar.SmtpOutcomeTlsRefused {
			t.Fatalf("the unauthenticated peer was not refused before the person's allowance: %+v", blockedOutcome)
		}
		requireUserMail4NoEnvelope(t, loose.Events())
		t.Log("The unauthenticated peer received no envelope before its domain allowance")
		var allowancePending *sidecar.ApprovalPendingError
		if err := sender.Policy.AllowUnauthenticated(ctx, looseDomain, time.Time{}, nil); !errors.As(err, &allowancePending) {
			t.Fatalf("the domain's TLS allowance did not need separate approval: %v", err)
		}
		allowanceDecision := approve(allowancePending, sidecar.SidecarActionMailTlsUnauthenticated, func(item *sidecar.SidecarRequestItem) bool {
			return strings.Contains(item.Render.Meaning, looseDomain) && slices.ContainsFunc(item.Render.Fields, func(field *sidecar.ApprovalRenderField) bool {
				return field.Name == "host" && field.Value == looseDomain
			})
		})
		// The record can expose the decision before the gate's background poll reads it.
		// Hand the independently read signature to the ordinary gate for intake and spend.
		if err := sender.Policy.AllowUnauthenticated(ctx, looseDomain, time.Time{}, allowanceDecision.Signed); err != nil {
			t.Fatalf("apply the phone's signed TLS allowance for %s: %v", looseDomain, err)
		}
		allowance, err := sender.Policy.UnauthenticatedAllowance(looseDomain)
		if err != nil || allowance == nil || allowance.RecipientDomain != looseDomain || !allowance.ExpireTime.IsZero() || allowance.ApprovalId == nil ||
			*allowance.ApprovalId != allowancePending.ApprovalId {
			t.Fatalf("the TLS allowance did not match the approved recipient domain, expiry and decision: %+v, %v", allowance, err)
		}
		ledger, err := owner.Sidecar().ApprovalLedger()
		if err != nil {
			t.Fatal(err)
		}
		spend, err := ledger.State(allowancePending.ApprovalId)
		if err != nil || spend == nil || len(spend.Reserves) != 1 || spend.Reserves[0].UseIndex != 0 {
			t.Fatalf("the signed TLS allowance did not reserve exactly one approval use: %v", err)
		}
		reserved := spend.Reserves[0]
		action, err := sidecar.ParseStoredCanonicalAction(reserved.Canonical)
		if err != nil || sidecar.SidecarActionKind(action.Action.GetKind()) != sidecar.SidecarActionMailTlsUnauthenticated ||
			action.Action.GetHost() != looseDomain || action.Action.GetExpiresMillis() != 0 {
			t.Fatalf("the real gate reserved a different TLS allowance action: %v", err)
		}
		outcome := spend.Outcome(reserved.ActionId)
		if len(spend.Outcomes) != 1 || outcome == nil || outcome.State != sidecar.ApprovalOutcomeDone || len(outcome.EffectRef) == 0 {
			t.Fatalf("the signed TLS allowance use did not complete: %+v", outcome)
		}
		persistedEffect, err := sender.Policy.Lookup(ctx, reserved.Canonical, reserved.EffectKey)
		if err != nil || persistedEffect == nil || persistedEffect.State != sidecar.ApprovalOutcomeDone || !bytes.Equal(persistedEffect.EffectRef, outcome.EffectRef) {
			t.Fatalf("the TLS policy lookup did not recover the ledger's completed allowance effect: %v", err)
		}
		for _, other := range []string{daneDomain, stsDomain} {
			if allowance, err := sender.Policy.UnauthenticatedAllowance(other); err != nil || allowance != nil {
				t.Fatalf("the signed allowance also reached %s: %+v, %v", other, allowance, err)
			}
		}
		// Use a new recipient at the same MX so this checks the signed domain allowance
		// independently of the mail approval history for the first recipient.
		looseWarm := draft("Paper order after approval", "orders@"+looseDomain)
		looseSend := sendAtCheckpoint(userMail4AllowanceCheckpoint, loose, looseWarm)
		checkSingle(looseSend.SendId, looseDomain, sidecar.SmtpOutcomeSent, sidecar.SmtpModeBdat, sidecar.SmtpTlsLevelUnauthenticated)
		checkUserMail4VerifiedEnvelope(t, resumedVerifier, sidecar.MailOutboxMessageId(looseSend.SendId, senderDomain), looseDomain, sidecar.SmtpModeBdat, 1)
		checkUserMail4Transaction(ctx, t, world, loose.Transactions(), 1, looseWarm.To, looseWarm.Subject, alias.Address, senderDomain,
			sidecar.MailOutboxMessageId(looseSend.SendId, senderDomain), sidecar.SmtpModeBdat)
		t.Log("Independent peers proved DANE and enforced MTA-STS; the third peer received mail only after its signed domain allowance")

		recipients := []string{"stage@" + daneDomain, "sound@" + daneDomain, "proof@" + stsDomain, "stock@" + looseDomain, "desk@" + looseDomain}
		const subject = "Rehearsal plan with attachment"
		pricedId := sidecar.Id(sidecar.NewEvsRandomToken())
		pricedMessageId := sidecar.MailOutboxMessageId(pricedId, senderDomain)
		const attachedFile = "a file Dana attached"
		attachment := append([]byte(capture.CanaryText(attachedFile)+"\n"), bytes.Repeat([]byte("Rehearsal room layout and cue sheet.\n"), 256)...)
		closing.settings.Privacy.UnshownKindReasons[attachedFile] = "a message shows its file's name and size, and the case reads the file at the recipients' servers"
		priced := userMail4MimeMessage(t, alias.Address, recipients, subject, pricedMessageId, attachment)
		effectKey := sha256.Sum256(priced)
		price, err := sender.Sender.Check(ctx, &sidecar.SmtpOutboundMessage{
			EffectKey: effectKey[:], SendId: pricedId, Sender: alias.Address, Recipients: recipients, Message: priced, CreateTime: time.Now(),
		})
		if err != nil || price == nil || len(price.Domains) != 3 {
			t.Fatalf("pricing the native MIME submission per domain: %+v, %v", price, err)
		}
		for index, want := range []struct {
			domain     string
			mode       sidecar.SmtpMode
			prediction sidecar.SmtpCheckPrediction
		}{
			{daneDomain, sidecar.SmtpModeBdat, sidecar.SmtpCheckOk},
			{stsDomain, sidecar.SmtpModeData, sidecar.SmtpCheckTooLarge},
			{looseDomain, sidecar.SmtpModeBdat, sidecar.SmtpCheckOk},
		} {
			got := price.Domains[index]
			if got.Domain != want.domain || got.Mode != want.mode || got.Prediction != want.prediction ||
				got.CapByteCount != dataCap || got.ByteCount <= dataCap {
				t.Fatalf("pricing the large attachment for %s: %+v", want.domain, got)
			}
		}
		stsEvents := len(sts.Events())
		retryingDane.held.Store(true)
		// Dana's mail program names its message its own way, and the message leaves under its send's name (DESIGN.md 15.10)
		raw := bytes.Replace(priced, []byte(pricedMessageId), []byte(userMail4ProgramMessageId), 1)
		large := queue(subject, recipients, func(ctx context.Context) (*sidecar.MailSendResult, error) {
			return ownerMail.SubmitMessage(ctx, &sidecar.MailSubmitArgs{Message: raw, Recipients: recipients})
		})
		messageId := sidecar.MailOutboxMessageId(large.SendId, senderDomain)
		partial := await("attachment partial results while DANE is unavailable", large.SendId, func(result *sidecar.SmtpSendResult) bool {
			return len(result.Domains) == 3 && result.Domains[0].Domain == daneDomain && result.Domains[0].Outcome == sidecar.SmtpOutcomeDeferred &&
				result.Domains[1].Domain == stsDomain && result.Domains[1].Outcome == sidecar.SmtpOutcomeTooLarge &&
				result.Domains[2].Domain == looseDomain && result.Domains[2].Outcome == sidecar.SmtpOutcomeSent
		})
		if partial.Domains[0].RetryAfter <= 0 || retryingDane.unavailable.Connections() == 0 ||
			len(dane.Transactions()) != 1 || len(sts.Transactions()) != 1 || len(loose.Transactions()) != 2 {
			t.Fatalf("the temporary SMTP refusal did not isolate the deferred domain: %s", describeUserMail4Outcomes(partial))
		}
		t.Logf("Attachment outcomes before DANE recovery were %s", describeUserMail4Outcomes(partial))
		retryingDane.held.Store(false)
		finished := awaitFinal("attachment terminal results after DANE recovery", large.SendId, 3)
		if finished.Domains[0].Domain != daneDomain || finished.Domains[0].Outcome != sidecar.SmtpOutcomeSent ||
			finished.Domains[0].Mode != sidecar.SmtpModeBdat || finished.Domains[0].TlsLevel != sidecar.SmtpTlsLevelDane ||
			finished.Domains[1].Domain != stsDomain || finished.Domains[1].Outcome != sidecar.SmtpOutcomeTooLarge ||
			finished.Domains[1].Mode != sidecar.SmtpModeData || finished.Domains[1].TlsLevel != sidecar.SmtpTlsLevelMtaSts ||
			finished.Domains[1].CapByteCount != price.Domains[1].CapByteCount ||
			finished.Domains[1].ByteCount != price.Domains[1].ByteCount || finished.Domains[2].Domain != looseDomain ||
			finished.Domains[2].Outcome != sidecar.SmtpOutcomeSent || finished.Domains[2].Mode != sidecar.SmtpModeBdat ||
			finished.Domains[2].TlsLevel != sidecar.SmtpTlsLevelUnauthenticated {
			t.Fatalf("the attachment's final outcomes disagreed with its priced modes, caps and TLS policies: %s", describeUserMail4Outcomes(finished))
		}
		requireUserMail4NoEnvelope(t, sts.Events()[stsEvents:])
		requireUserMail4NoEnvelope(t, retryingDane.unavailable.Events())
		readDane := checkUserMail4Transaction(ctx, t, world, dane.Transactions(), 2, recipients[:2], subject, alias.Address, senderDomain, messageId, sidecar.SmtpModeBdat)
		readLoose := checkUserMail4Transaction(ctx, t, world, loose.Transactions(), 2, recipients[3:], subject, alias.Address, senderDomain, messageId, sidecar.SmtpModeBdat)
		checkUserMail4VerifiedEnvelope(t, resumedVerifier, messageId, daneDomain, sidecar.SmtpModeBdat, 2)
		checkUserMail4VerifiedEnvelope(t, resumedVerifier, messageId, looseDomain, sidecar.SmtpModeBdat, 2)
		checkUserMail4Attachment(t, readDane, attachment)
		checkUserMail4Attachment(t, readLoose, attachment)
		t.Log("Four recipients received the exact attachment over TLS; the DATA peer refused its size before MAIL and the deferred DANE delivery landed once")

		closedAddress := "departed@" + daneDomain
		failed := sendAtCheckpoint(userMail4BounceCheckpoint, dane, draft("Message to the closed studio account", closedAddress))
		if outcome := checkSingle(failed.SendId, daneDomain, sidecar.SmtpOutcomeRefused, sidecar.SmtpModeBdat, sidecar.SmtpTlsLevelDane); outcome.ReplyCode != 550 {
			t.Fatalf("the closed account's SMTP refusal did not preserve its reply code: %+v", outcome)
		}
		if stock.cutsAt(userMail4BounceCheckpoint) && !slices.ContainsFunc(dane.Events(), func(event *sidecartest.MxEvent) bool {
			command := strings.ToLower(event.Command)
			path, found := strings.CutPrefix(command, "rcpt to:")
			return event.Secure && found && strings.HasPrefix(strings.TrimSpace(path), "<"+closedAddress+">") && strings.HasPrefix(event.Reply, "550 ")
		}) {
			t.Fatal("the DANE peer did not independently witness the recovered draft's secure recipient refusal")
		}
		inbox, err := ownerMail.ImapStore()
		if err != nil {
			t.Fatalf("opening Dana's IMAP mailbox store for the delivery notices: %v", err)
		}
		reportingDomain := sidecar.SmtpEnvelopeDomain(senderDomain, "")
		for _, failure := range []userMail4DeliveryFailure{
			{
				domain: stsDomain, recipient: recipients[2], status: "5.3.4", originalMessageId: messageId,
				explanation: fmt.Sprintf("The message is %d bytes, over the %d bytes this device can prove to the mail server for %s, "+
					"which takes mail only by DATA, so it was not sent there. Recipients at other domains are not affected.",
					finished.Domains[1].ByteCount, finished.Domains[1].CapByteCount, stsDomain),
			},
			{
				domain: daneDomain, recipient: closedAddress, status: "5.0.0", diagnostic: "smtp; 550",
				originalMessageId: sidecar.MailOutboxMessageId(failed.SendId, senderDomain),
				explanation:       fmt.Sprintf("The mail server for %s refused the message.", daneDomain),
			},
		} {
			dsnSubject := "Undelivered mail to " + failure.domain
			message, err := world.AwaitMailMessage(ctx, owner, ownerMail, dsnSubject, nil, settings.Mail)
			if err != nil {
				t.Fatalf("Dana did not read the delivery notice for %s: %v", failure.recipient, err)
			}
			body := strings.ReplaceAll(message.Read.Text, "\r\n", "\n")
			explanation, recipientsText, found := strings.Cut(body, "\nRecipients:\n")
			if !found || strings.TrimSpace(explanation) != failure.explanation || strings.TrimSpace(recipientsText) != failure.recipient {
				t.Fatalf("Dana's delivery notice for %s showed a different explanation or recipient", failure.recipient)
			}
			if message.Read.RepoId != alias.MailboxRepoId || message.Read.Entry.GetAddress() != alias.Address ||
				message.Read.Trust != sidecar.MailTrustUntrusted {
				t.Fatalf("the delivery notice for %s had a different mailbox, recipient or trust level", failure.recipient)
			}
			checkUserMail4DeliveryNotice(ctx, t, inbox, message, reportingDomain, failure)
			closing.Screens().Showed("Dana's laptop", dsnSubject, body)
			closing.Screens().Says("Dana's laptop", dsnSubject, failure.explanation, failure.recipient)
		}
		t.Log("Dana read both delivery notices once in her inbox, with the exact recipients, original Message-IDs and machine statuses")
		if len(dane.Transactions()) != 2 || len(sts.Transactions()) != 1 || len(loose.Transactions()) != 2 {
			t.Fatal("a refused or retried recipient caused an extra accepted transaction")
		}
		for _, mx := range []*sidecartest.ScriptedMx{dane, sts, loose} {
			for _, event := range mx.Events() {
				if !event.Secure && userMail4EnvelopeCommand(event.Command) {
					t.Fatalf("the MX saw an envelope command before TLS: %q", event.Command)
				}
			}
		}

		sentCopy, err := world.AwaitMailMessage(ctx, owner, ownerMail, first.Subject, nil, settings.Mail)
		if err != nil {
			t.Fatalf("Dana's own copy of her first message: %v", err)
		}
		closing.Screens().Showed("Dana's laptop", first.Subject, sentCopy.Read.Text)
		closing.Screens().Says("Dana's laptop", first.Subject, "Please confirm the rehearsal order.")
		effects := closing.Effects()
		for _, key := range []string{
			userMailTakenKey(first.Subject, daneDomain), userMailTakenKey(stsWarm.Subject, stsDomain), userMailTakenKey(looseWarm.Subject, looseDomain),
			userMailTakenKey(subject, daneDomain), userMailTakenKey(subject, looseDomain),
		} {
			effects.Did(userMail4TakenEffect, key)
		}
		effects.Read(userMail4TakenEffect, userMailTaken(dane, sts, loose))
		expectUserMailSent(closing, network.T3Network, dane, sts, loose)
		closing.leaveOut("the case reads each request, decision and spend from the record as it is made", sidecartest.CaseCheckRecord)
		closing.finish(ctx, t)
	})
}

const (
	userMail4StsCheckpoint       = "mta-sts-data"
	userMail4AllowanceCheckpoint = "allowed-tls-bdat"
	userMail4BounceCheckpoint    = "closed-recipient"
)

type userMail4StockRun struct {
	seed         uint64
	chaos        bool
	checkpoint   string
	cutSendId    sidecar.Id
	cutEffect    []byte
	verifiedCuts int
}

func readUserMail4StockRun(t testing.TB) *userMail4StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("the MAIL-4 schedule requires the hosted stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	checkpoints := [...]string{userMail4StsCheckpoint, userMail4AllowanceCheckpoint, userMail4BounceCheckpoint}
	return &userMail4StockRun{seed: seed, chaos: chaos == "1", checkpoint: checkpoints[seed%uint64(len(checkpoints))]}
}

func (run *userMail4StockRun) cutsAt(checkpoint string) bool {
	return run != nil && run.chaos && run.checkpoint == checkpoint
}

func (run *userMail4StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if run.chaos {
		wantCuts = 1
	}
	if run.verifiedCuts != wantCuts {
		t.Fatalf("MAIL-4 verified %d additional edge outages, want %d", run.verifiedCuts, wantCuts)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MAIL-4","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(run.seed, 10), run.chaos, run.verifiedCuts)
}

func requireUserMail4EdgeStatus(ctx context.Context, t testing.TB, observer *http.Client, statusURL string, want int) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := observer.Do(request)
	if err != nil {
		t.Fatalf("the private ingress did not observe SMTP edge status HTTP %d: %v", want, err)
	}
	defer response.Body.Close()
	if response.StatusCode != want {
		t.Fatalf("the private ingress observed SMTP edge status HTTP %d, want %d", response.StatusCode, want)
	}
}

type userMail4DeliveryFailure struct {
	domain            string
	recipient         string
	status            string
	diagnostic        string
	originalMessageId string
	explanation       string
}

// The native reader exposes selected headers. Read the same authenticated
// mailbox entry through the IMAP store to check the automatic report's MIME.
func checkUserMail4DeliveryNotice(ctx context.Context, t testing.TB, inbox *sidecar.MailImapStore, native *WorldMailMessage,
	reportingDomain string, failure userMail4DeliveryFailure) {
	t.Helper()
	entry := native.Read.Entry
	id, err := sidecar.IdFromBytes(entry.GetId())
	if err != nil {
		t.Fatalf("invalid mailbox entry ID for the delivery notice to %s: %v", failure.recipient, err)
	}
	snapshot, err := inbox.Select(ctx, sidecar.MailImapFolderInbox)
	if err != nil {
		t.Fatalf("selecting the inbox with the delivery notice for %s: %v", failure.recipient, err)
	}
	var imapMessage *sidecar.MailImapMessage
	for _, message := range snapshot.Messages {
		if message.Entry.GetSubject() != entry.GetSubject() {
			continue
		}
		if imapMessage != nil {
			t.Fatalf("the inbox held more than one delivery notice for %s", failure.recipient)
		}
		imapMessage = message
	}
	key := sidecar.MailImapKey{RepoId: native.Read.RepoId, Month: sidecar.MailYearMonthOf(entry.GetTime()), Id: id}
	if imapMessage == nil || imapMessage.Uid == 0 || imapMessage.Key != key ||
		entry.GetMessageId() == "" || imapMessage.Entry.GetMessageId() != entry.GetMessageId() {
		t.Fatalf("the inbox held no matching UID and Message-ID for the delivery notice for %s", failure.recipient)
	}
	blob, err := inbox.Body(ctx, imapMessage)
	if err != nil {
		t.Fatalf("reading the mailbox bytes for the delivery notice for %s: %v", failure.recipient, err)
	}
	defer blob.Close()
	reader := blob.Reader()
	defer reader.Close()
	raw, err := mail.ReadMessage(reader)
	if err != nil {
		t.Fatalf("the delivery notice for %s could not be parsed as a mail message", failure.recipient)
	}
	from, fromErr := raw.Header.AddressList("From")
	to, toErr := raw.Header.AddressList("To")
	if fromErr != nil || len(from) != 1 || from[0].Address != "mailer-daemon@"+reportingDomain ||
		toErr != nil || len(to) != 1 || to[0].Address != entry.GetAddress() ||
		raw.Header.Get("Message-ID") != "<"+entry.GetMessageId()+">" || raw.Header.Get("Subject") != entry.GetSubject() ||
		raw.Header.Get("Auto-Submitted") != "auto-replied" {
		t.Fatalf("the stored delivery notice for %s did not have the expected identity and automatic-reply headers", failure.recipient)
	}
	mediaType, params, err := mime.ParseMediaType(raw.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/report" || params["report-type"] != "delivery-status" || params["boundary"] == "" {
		t.Fatalf("the delivery notice for %s was not a delivery-status MIME report", failure.recipient)
	}
	parts := multipart.NewReader(raw.Body, params["boundary"])
	readPart := func(wantType string) *multipart.Part {
		t.Helper()
		part, err := parts.NextPart()
		if err != nil {
			t.Fatalf("the delivery notice for %s lacked its %s MIME part", failure.recipient, wantType)
		}
		mediaType, _, err := mime.ParseMediaType(part.Header.Get("Content-Type"))
		if err != nil || mediaType != wantType {
			t.Fatalf("the delivery notice for %s did not have the %s MIME part in order", failure.recipient, wantType)
		}
		return part
	}
	readPart("text/plain")
	statusPart := readPart("message/delivery-status")
	// The multipart boundary can consume the final CRLF after the last field.
	fields := textproto.NewReader(bufio.NewReader(io.MultiReader(statusPart, strings.NewReader("\r\n"))))
	report, reportErr := fields.ReadMIMEHeader()
	recipient, recipientErr := fields.ReadMIMEHeader()
	if reportErr != nil || report.Get("Reporting-MTA") != "dns; "+reportingDomain ||
		recipientErr != nil || recipient.Get("Final-Recipient") != "rfc822; "+failure.recipient ||
		recipient.Get("Action") != "failed" || recipient.Get("Status") != failure.status ||
		recipient.Get("Diagnostic-Code") != failure.diagnostic {
		t.Fatalf("the delivery notice for %s did not report the expected recipient, status or SMTP diagnostic", failure.recipient)
	}
	if extra, err := fields.ReadMIMEHeader(); err != io.EOF || len(extra) != 0 {
		t.Fatalf("the delivery notice for %s carried extra delivery status data", failure.recipient)
	}
	originalPart := readPart("text/rfc822-headers")
	original, err := textproto.NewReader(bufio.NewReader(io.MultiReader(originalPart, strings.NewReader("\r\n")))).ReadMIMEHeader()
	if err != nil || original.Get("Message-ID") != "<"+failure.originalMessageId+">" {
		t.Fatalf("the delivery notice for %s did not identify the original message", failure.recipient)
	}
	if _, err := parts.NextPart(); err != io.EOF {
		t.Fatalf("the delivery notice for %s did not close after the original headers", failure.recipient)
	}
}

// Print the durable result's public values without message bytes or outbox keys.
func describeUserMail4Outcomes(result *sidecar.SmtpSendResult) string {
	if result == nil || len(result.Domains) == 0 {
		return "no durable outcome"
	}
	domains := make([]string, 0, len(result.Domains))
	for _, outcome := range result.Domains {
		domains = append(domains, fmt.Sprintf("%s %s mode=%d tls=%d bytes=%d cap=%d reply=%d retry=%s updated=%s",
			outcome.Domain, mailOutcomeName(outcome.Outcome), outcome.Mode, outcome.TlsLevel, outcome.ByteCount,
			outcome.CapByteCount, outcome.ReplyCode, outcome.RetryAfter, outcome.UpdateTime.UTC().Format(time.RFC3339Nano)))
	}
	return strings.Join(domains, "; ")
}

type userMail4RetryMx struct {
	held        atomic.Bool
	available   *sidecartest.ScriptedMx
	unavailable *sidecartest.ScriptedMx
}

func (self *userMail4RetryMx) ServeMx(conn net.Conn) {
	if self.held.Load() {
		self.unavailable.ServeMx(conn)
		return
	}
	self.available.ServeMx(conn)
}

func requireUserMail4NoEnvelope(t testing.TB, events []*sidecartest.MxEvent) {
	t.Helper()
	for _, event := range events {
		if userMail4EnvelopeCommand(event.Command) {
			t.Fatalf("the private MX saw %q before the envelope was allowed", event.Command)
		}
	}
}

func userMail4EnvelopeCommand(command string) bool {
	verb, _, _ := strings.Cut(command, " ")
	return verb == "MAIL" || verb == "RCPT" || verb == "DATA" || verb == "BDAT"
}

// The scripted TLS handshake uses this client record for the MAIL command.
const userMail4EnvelopeRecord = 5

// Check the resumed verifier for the exact recipient domain and Message-ID the MX accepted.
// A part can authorize its record before that record arrives, so the trace checks the
// release order rather than requiring VerifyPart itself to return buffered records.
func checkUserMail4VerifiedEnvelope(t testing.TB, verifier *sidecartest.FakeSmtpProofVerifier, messageId string, domain string, mode sidecar.SmtpMode, recipients uint32) {
	t.Helper()
	var completed bool
	for _, session := range verifier.Sessions() {
		preamble := session.Preamble()
		if preamble.MessageId != messageId || preamble.RecipientDomain != domain || !session.MailForwarded() {
			continue
		}
		if preamble.RecipientCount != recipients {
			t.Fatalf("the verifier cleared an envelope with %d recipients for %s, want %d", preamble.RecipientCount, domain, recipients)
		}
		var envelopeVerified, finalPart bool
		released := 0
		for _, call := range session.Calls() {
			if call.Method == "VerifyPart" && call.Err == nil && call.Part != nil {
				if call.Part.Index == 2 && call.Part.Mode == uint32(mode) && call.Part.FirstRecord <= call.Part.LastRecord {
					envelopeVerified = true
				}
				finalPart = finalPart || call.Part.Last
			}
			released += len(call.Released)
			if userMail4EnvelopeRecord <= released && !envelopeVerified {
				t.Fatalf("the verifier released the envelope record for %s before its matching proof", domain)
			}
		}
		completed = completed || envelopeVerified && finalPart && userMail4EnvelopeRecord <= released
	}
	if !completed {
		t.Fatalf("the resumed verifier did not clear both the envelope and message proofs for %s at %s", messageId, domain)
	}
}

func checkUserMail4Transaction(ctx context.Context, t testing.TB, world *World, transactions []*sidecartest.MxTransaction, wantCount int,
	recipients []string, subject string, from string, senderDomain string, messageId string, mode sidecar.SmtpMode) *mail.Message {
	t.Helper()
	if len(transactions) != wantCount {
		t.Fatalf("the MX accepted %d transactions after %q, want %d", len(transactions), subject, wantCount)
	}
	transaction := transactions[wantCount-1]
	want := make([]string, 0, len(recipients))
	for _, recipient := range recipients {
		want = append(want, "<"+recipient+">")
	}
	if !transaction.Secure || transaction.Mode != mode || !slices.Equal(transaction.Recipients, want) {
		t.Fatalf("the MX read a different TLS transaction for %q: recipients %q, mode %d, secure %t", subject, transaction.Recipients, transaction.Mode, transaction.Secure)
	}
	message, err := mail.ReadMessage(bytes.NewReader(transaction.Message))
	if err != nil {
		t.Fatal(err)
	}
	address, err := mail.ParseAddress(message.Header.Get("From"))
	if err != nil || address.Address != from || message.Header.Get("Subject") != subject || message.Header.Get("Message-ID") != "<"+messageId+">" {
		t.Fatalf("the private MX saw a different signed message for %q: %v", subject, err)
	}
	if err := mailCheckMxDkim(ctx, world, &mailExpected{Token: subject, Network: &mailNetwork{Domain: senderDomain}}, &mailMxMessage{Transaction: transaction}); err != nil {
		t.Fatal(err)
	}
	return message
}

const (
	userMail4AttachmentName = "rehearsal-plan.txt"
	// what Dana's mail program calls the message it writes
	userMail4ProgramMessageId = "rehearsal-plan.1@mail-program.example"
)

func userMail4MimeMessage(t testing.TB, from string, to []string, subject string, messageId string, attachment []byte) []byte {
	t.Helper()
	var message bytes.Buffer
	writer := multipart.NewWriter(&message)
	if _, err := fmt.Fprintf(&message, "From: <%s>\r\nTo: %s\r\nSubject: %s\r\nMessage-ID: <%s>\r\nDate: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=%q\r\n\r\n",
		from, strings.Join(to, ", "), subject, messageId, time.Now().UTC().Format(time.RFC1123Z), writer.Boundary()); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"text/plain; charset=utf-8"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "The production plan is attached."); err != nil {
		t.Fatal(err)
	}
	part, err = writer.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {"text/plain; charset=utf-8"},
		"Content-Disposition":       {`attachment; filename="` + userMail4AttachmentName + `"`},
		"Content-Transfer-Encoding": {"base64"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for encoded := base64.StdEncoding.EncodeToString(attachment); len(encoded) != 0; {
		count := min(len(encoded), 76)
		if _, err := io.WriteString(part, encoded[:count]+"\r\n"); err != nil {
			t.Fatal(err)
		}
		encoded = encoded[count:]
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return message.Bytes()
}

func checkUserMail4Attachment(t testing.TB, message *mail.Message, want []byte) {
	t.Helper()
	mediaType, parameters, err := mime.ParseMediaType(message.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/mixed" || parameters["boundary"] == "" {
		t.Fatalf("the wire MIME type changed: %q, %v", mediaType, err)
	}
	reader := multipart.NewReader(message.Body, parameters["boundary"])
	text, err := reader.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(text)
	if err != nil || string(body) != "The production plan is attached." {
		t.Fatalf("the attached message's text changed: %v", err)
	}
	part, err := reader.NextPart()
	if err != nil || part.FileName() != userMail4AttachmentName || part.Header.Get("Content-Transfer-Encoding") != "base64" {
		t.Fatalf("the MX did not read the exact attachment part: %v", err)
	}
	decoded, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, part))
	if err != nil || !bytes.Equal(decoded, want) {
		t.Fatalf("the MX did not read the original attachment bytes: %v", err)
	}
	if _, err := reader.NextPart(); err != io.EOF {
		t.Fatalf("the MX read more than the two submitted MIME parts: %v", err)
	}
}
