//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

// The daily limit is Pro's one recipient, or with upgrade Community's one, which upgrade then lifts to Pro's two by
// buying the plan of the network name.
func runUserMailDailyQuota(t *testing.T, upgrade func(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, name string)) {
	runUserMailDailyQuotaWith(t, nil, upgrade, nil)
}

// runUserMailDailyQuota held to closing, with a step of the case's own once the day's limit is reached. Nil has none of
// either.
func runUserMailDailyQuotaWith(t *testing.T, closing *caseClose, upgrade func(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, name string),
	reached func(t testing.TB, world *World)) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		envelopeHeld := make(chan struct{})
		verifier := sidecartest.NewFakeSmtpProofVerifier(&sidecartest.FakeSmtpProofScript{
			HoldAfterClientRecords: 3, MailForwardedAtClientRecord: 5,
			OnRecordHeld: sync.OnceFunc(func() { close(envelopeHeld) }),
		})
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockSmtpedge, WorldBlockDns, WorldBlockDnsedge}
		worldSettings.ProSidecarLimits[smtpedgeservice.SmtpLimitRecipientsPerDay] = 1
		tier, limit := model.NetworkTierPro, int64(1)
		addNetwork := (*World).AddNetwork
		if upgrade != nil {
			worldSettings.T3 = sidecart3.DefaultT3WorldSettings()
			worldSettings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
			addNetwork = (*World).AddNetworkBeforeMove
			worldSettings.T3.SidecarLimits.LimitKeyValues[smtpedgeservice.SmtpLimitRecipientsPerDay] = 1
			worldSettings.ProSidecarLimits[smtpedgeservice.SmtpLimitRecipientsPerDay] = 2
			tier = model.NetworkTierFree
		}
		worldSettings.SmtpFixtureVerifier = func(context.Context) sidecar.SmtpProofVerifier { return verifier }
		if closing != nil {
			joinUserMailWorld(closing, worldSettings)
		}
		world := NewWorld(t, worldSettings)
		defer world.Close()
		setupCtx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		const networkName = "studio-mail-quota"
		settings := defaultWorldSmokeMailSettings()
		measure := settings.Prover
		network, err := addNetwork(world, setupCtx, networkName, 2, func(_ string, device *sidecar.SidecarSettings) {
			prover := sidecartest.SmtpSendWorldProver(measure.DataProofByteCount)
			prover.Measure = &sidecar.SmtpProverMeasure{
				DataProofBytes: measure.DataProofByteCount, DataBytesPerSecond: measure.DataBytesPerSecond,
				MeasureTime: time.Now(), UnitTime: measure.UnitTime, HeadByteCount: measure.HeadByteCount,
				HeaderRecordByteCount: measure.HeaderRecordByteCount, EnvelopeGroupCount: measure.EnvelopeGroupCount,
			}
			prover.AwaitHeldEnvelope = func(ctx context.Context) error {
				select {
				case <-envelopeHeld:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			device.Connect.SmtpProver = sidecartest.NewFakeSmtpProver(prover)
			device.Connect.SmtpSender.OutboxPollInterval = time.Second
			device.Connect.SmtpSender.RetryFirstTimeout = time.Second
			device.Connect.SmtpSender.RetryMaxTimeout = 5 * time.Second
		})
		if err != nil {
			t.Fatal(err)
		}
		owner, phone := network.Owner(), network.Clients[1]
		if err := worldAgeNetwork(setupCtx, network.NetworkId, settings.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(setupCtx, network, upgrade == nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(setupCtx, network, owner, worldAclPolicy(settings.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallDeviceGate(setupCtx, owner, sidecar.SidecarActionAliasCreate); err != nil {
			t.Fatal(err)
		}
		anchors, err := world.dnssec.Anchors()
		if err != nil {
			t.Fatal(err)
		}
		mailSettings := sidecar.DefaultMailSettings()
		mailSettings.CheckInterval = settings.Mail.CheckInterval
		mailSettings.UnboundCheckInterval = settings.Mail.UnboundCheckInterval
		mailSettings.Receive.Enabled = false
		mailSettings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
			return &sidecar.MailSenderResolver{Doh: world.dnssec, Anchors: anchors, DialAuthority: world.dnssec.DialAuthority}, nil
		}
		if _, err := owner.Sidecar().MailWith(mailSettings); err != nil {
			t.Fatal(err)
		}
		ownerMail, err := world.StartMail(setupCtx, owner, false, settings.Mail)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(setupCtx, owner, ownerMail, settings.Mail); err != nil {
			t.Fatal(err)
		}
		if err := worldAgeMailEnable(setupCtx, network.NetworkId, settings.SenderMailAge); err != nil {
			t.Fatal(err)
		}
		if err := world.AwaitSockets(setupCtx, owner, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := world.StartMail(setupCtx, phone, false, settings.Mail); err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(setupCtx, network)
		if err != nil {
			t.Fatal(err)
		}
		writer := bindUserMailApprovalRecord(setupCtx, t, owner, vaultId)
		phoneRecord := bindUserMailApprovalRecord(setupCtx, t, phone, vaultId)
		alias, err := ownerMail.CreateAlias(setupCtx, &sidecar.MailAliasCreateArgs{LocalPart: "dana"})
		if err != nil || alias == nil || !alias.Known {
			t.Fatalf("creating Dana's sender address: %v", err)
		}
		_, senderDomain, ok := strings.Cut(alias.Address, "@")
		if !ok || senderDomain == "" {
			t.Fatal("Dana's address has no sending domain")
		}
		control, closeControl := openMailSendControl(setupCtx, t, owner.Sidecar())
		defer closeControl()

		// Use the same private Redis clock as the edge's quota script. Both sends
		// must fit within one UTC day even when this case starts near midnight.
		redisTime := func(ctx context.Context) time.Time {
			t.Helper()
			var now time.Time
			var readErr error
			recovered := server.HandleError(func() {
				server.Redis(ctx, func(client server.RedisClient) {
					now, readErr = client.Time(ctx).Result()
				})
			})
			if recovered != nil || readErr != nil || now.IsZero() {
				t.Fatalf("reading the private quota clock: %v, %v", readErr, recovered)
			}
			return now.UTC()
		}
		const observationWindow = 3 * time.Minute
		const dayMargin = 5 * time.Second
		nextReset := func(now time.Time) time.Time {
			year, month, day := now.Date()
			return time.Date(year, month, day+1, 0, 0, 0, 0, time.UTC)
		}
		var resetAt time.Time
		for {
			requestAt := time.Now()
			now := redisTime(setupCtx)
			resetAt = nextReset(now)
			untilReset := resetAt.Sub(now)
			localCutoff := requestAt.Add(untilReset)
			if time.Until(localCutoff) > observationWindow+dayMargin {
				break
			}
			select {
			case <-time.After(untilReset + time.Second):
			case <-setupCtx.Done():
				t.Fatalf("waiting to exercise both sends in one UTC day: %v", setupCtx.Err())
			}
		}
		ctx, cancelObservation := context.WithTimeout(setupCtx, observationWindow)
		defer cancelObservation()
		quotaStatus := func() *model.SmtpStatusResult {
			t.Helper()
			status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/smtp/status", owner.Bearer(), nil)
			var result model.SmtpStatusResult
			if err != nil || status != http.StatusOK || json.Unmarshal(body, &result) != nil || result.Today == nil ||
				!result.Enforced || result.Limits[smtpedgeservice.SmtpLimitRecipientsPerDay] != limit || result.Tier != string(tier) {
				t.Fatalf("the app's SMTP status did not report the enforced daily limit: HTTP %d, %v, %+v", status, err, result)
			}
			return &result
		}
		if start := quotaStatus(); start.Today.RecipientCount != 0 || start.Today.ConnectionCount != 0 {
			t.Fatalf("the private sending network did not start with a fresh day: %+v", start.Today)
		}
		shop := world.dnssec.sender
		text := "Please send a copy of the rehearsal booking. " + world.T3().Net().Capture().CanaryText("the text of Dana's message")
		submit := func(localPart string, subject string) *sidecar.DaemonMailSendReply {
			t.Helper()
			draft := &sidecar.DaemonMailDraftParams{From: alias.Address, To: []string{shop.Address(localPart)}, Subject: subject,
				Text: text}
			pending := &sidecar.DaemonMailSendReply{}
			if err := control.Call(ctx, sidecar.DaemonMethodMailSend, draft, false, pending); err != nil ||
				pending.ApprovalId == nil || pending.SendId != nil || pending.SentCopy {
				t.Fatalf("%q did not wait for a signed decision: %+v, %v", subject, pending, err)
			}
			if err := writer.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			approveUserMailDraft(ctx, t, phone.Sidecar(), owner.Sidecar().Identity().SidecarId, *pending.ApprovalId, draft, settings.Mail)
			if err := phoneRecord.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Approvals().Decision(ctx, *pending.ApprovalId); err != nil {
				t.Fatalf("reading the phone's signed decision independently: %v", err)
			}
			queued := submitApprovedUserMail(ctx, t, control, draft, *pending.ApprovalId, settings.Mail)
			if !queued.SentCopy || len(queued.Recipients) != 1 || queued.Recipients[0].Address != draft.To[0] ||
				queued.Recipients[0].Outcome != string(sidecar.MailSendQueued) {
				t.Fatalf("%q did not queue the exact approved recipient: %+v", subject, queued)
			}
			return queued
		}
		first := submit("accounts", "Rehearsal booking receipt")
		if outcome := awaitUserMailControlSend(ctx, t, world, owner, control, *first.SendId, settings.Mail); outcome.Domain != shop.Domain() ||
			sidecar.SmtpTlsLevel(outcome.TlsLevel) != sidecar.SmtpTlsLevelDane {
			t.Fatalf("the first recipient did not receive authenticated mail: %+v", outcome)
		}
		mx := shop.Mx()
		transactions := mx.Transactions()
		if len(transactions) != 1 || !transactions[0].Secure || !slices.Equal(transactions[0].Recipients, []string{"<" + shop.Address("accounts") + ">"}) {
			t.Fatalf("the private MX took %d transactions, expected one for the first recipient", len(transactions))
		}
		firstMessageId := sidecar.MailOutboxMessageId(*first.SendId, senderDomain)
		if !slices.ContainsFunc(verifier.Sessions(), func(session *sidecartest.FakeSmtpProofSession) bool {
			return session.Preamble().MessageId == firstMessageId && session.MailForwarded()
		}) {
			t.Fatal("the first delivery's exact proof session did not forward MAIL")
		}
		var before *model.SmtpStatusResult
		for {
			before = quotaStatus()
			if before.Today.ConnectionCount == 1 && before.Today.RecipientCount == 1 {
				break
			}
			if before.Today.ConnectionCount > 1 || before.Today.RecipientCount > 1 {
				t.Fatalf("one authenticated delivery exceeded one quota debit: %+v", before.Today)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("waiting for the edge to debit the accepted recipient: %+v (%v)", before.Today, ctx.Err())
			case <-time.After(settings.Mail.RetryInterval):
			}
		}
		if reached != nil {
			reached(t, world)
		}
		connections := mx.Connections()
		second := submit("records", "Second rehearsal booking receipt")
		blockedMessageId := sidecar.MailOutboxMessageId(*second.SendId, senderDomain)
		for {
			reply := &sidecar.DaemonMailSendResultReply{}
			err := control.Call(ctx, sidecar.DaemonMethodMailSendResult, &sidecar.DaemonMailSendResultParams{SendId: second.SendId}, false, reply)
			if err == nil && len(reply.Domains) == 1 {
				outcome := reply.Domains[0]
				switch sidecar.SmtpOutcomeKind(outcome.Outcome) {
				case sidecar.SmtpOutcomeDeferred:
					retryAt := time.UnixMilli(outcome.UpdateTimeMillis).Add(time.Duration(outcome.RetryAfterMillis) * time.Millisecond)
					// The edge computes its wait on Redis's clock. The app's result is
					// stamped when the refusal arrives, leaving a small transit delay.
					const transit = 2 * time.Second
					if outcome.RetryAfterMillis > 0 && !retryAt.Before(resetAt.Add(-transit)) && !retryAt.After(resetAt.Add(transit)) {
						if outcome.Domain != shop.Domain() || sidecar.SmtpTlsLevel(outcome.TlsLevel) != sidecar.SmtpTlsLevelUnreached ||
							sidecar.SmtpMode(outcome.Mode) != sidecar.SmtpModeUnknown || outcome.ReplyCode != 0 {
							t.Fatalf("the quota refusal appeared to reach the private MX: %+v", outcome)
						}
						if after := quotaStatus(); after.Today.ConnectionCount != before.Today.ConnectionCount || after.Today.RecipientCount != before.Today.RecipientCount {
							t.Fatalf("the held second send changed today's quota: %+v -> %+v", before.Today, after.Today)
						}
						if mx.Connections() != connections || len(mx.Transactions()) != 1 {
							t.Fatal("the edge dialed the private MX for a recipient beyond the daily quota")
						}
						for _, session := range verifier.Sessions() {
							if session.Preamble().MessageId == blockedMessageId {
								t.Fatal("the quota-held message started an SMTP proof session")
							}
						}
						sentMessageIds := []string{firstMessageId}
						if upgrade != nil {
							upgrade(ctx, t, world, network, networkName)
							tier, limit = model.NetworkTierPro, 2
							third := submit("accounts", "Third rehearsal booking receipt")
							if outcome := awaitUserMailControlSend(ctx, t, world, owner, control, *third.SendId, settings.Mail); outcome.Domain != shop.Domain() {
								t.Fatalf("the send after the upgrade did not go out: %+v", outcome)
							}
							if taken := len(mx.Transactions()); taken != 2 {
								t.Fatalf("the private MX took %d transactions after the upgrade, want two", taken)
							}
							sentMessageIds = append(sentMessageIds, sidecar.MailOutboxMessageId(*third.SendId, senderDomain))
						}
						if reset := nextReset(redisTime(ctx)); !reset.Equal(resetAt) {
							t.Fatal("the quota observations crossed the selected UTC reset")
						}
						// Orderly shutdown joins SMTP connections and flushes their journal
						// before we check that the held message never made an attempt record.
						if err := world.Stop(WorldBlockSmtpedge); err != nil {
							t.Fatalf("draining and flushing the private SMTP edge: %v", err)
						}
						journalCtx, cancelJournal := context.WithTimeout(setupCtx, settings.Mail.Timeout)
						defer cancelJournal()
						findRows := func(messageId string) ([]*smtpedgeservice.SmtpSendRecord, error) {
							return model.FindSmtpSends(journalCtx, &smtpedgeservice.SmtpJoinKey{
								NetworkId: sidecar.Id(network.NetworkId), MessageIdHash: smtpedgeservice.SmtpMessageIdHash(messageId),
							})
						}
						for _, messageId := range sentMessageIds {
							acceptedRows, err := findRows(messageId)
							if err != nil || len(acceptedRows) != 1 {
								t.Fatalf("the flushed journal had %d rows for an accepted delivery, want one: %v", len(acceptedRows), err)
							}
							if row := acceptedRows[0]; row.Result != "sent" || row.RecipientDomain != shop.Domain() ||
								row.RecipientCount != 1 || row.TlsVersion == 0 || row.ByteCount == 0 || row.EndTime.IsZero() {
								t.Fatalf("a recorded attempt did not match its accepted TLS delivery: %+v", row)
							}
						}
						heldRows, err := findRows(blockedMessageId)
						if err != nil || len(heldRows) != 0 {
							t.Fatalf("the quota-held message had %d SMTP attempt records after shutdown: %v", len(heldRows), err)
						}
						if closing != nil {
							sentCopy, err := world.AwaitMailMessage(ctx, owner, ownerMail, "Second rehearsal booking receipt", nil, settings.Mail)
							if err != nil {
								t.Fatalf("Dana's own copy of the message that waits: %v", err)
							}
							closing.Screens().Showed("Dana's laptop", "the message that waits", sentCopy.Read.Text)
							closing.Screens().Says("Dana's laptop", "the message that waits", "Please send a copy of the rehearsal booking.")
							closing.Effects().Did(userMail4TakenEffect, userMailTakenKey("Rehearsal booking receipt", shop.Domain()))
							closing.Effects().Read(userMail4TakenEffect, userMailTaken(mx))
							expectUserMailSent(closing, network.T3Network, mx)
							closing.leaveOut("the case reads each request and decision from the record as it is made", sidecartest.CaseCheckRecord)
							closing.finish(ctx, t)
						}
						t.Logf("The app held the second approved recipient until the next UTC reset at %s", resetAt.Format(time.RFC3339))
						return
					}
				case sidecar.SmtpOutcomeQueued:
				default:
					t.Fatalf("the second approved send did not stay in the queue: %+v", outcome)
				}
			}
			select {
			case <-ctx.Done():
				t.Fatalf("the daily quota never surfaced its UTC reset in the app: %+v, %v (%v)", reply.Domains, err, ctx.Err())
			case <-time.After(settings.Mail.RetryInterval):
			}
		}
	})
}
