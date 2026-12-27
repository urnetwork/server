//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// TestE2eUserHome5HostedMailQuotaCustody follows sender custody across the
// recipient network's hosted EVS storage quota and actual storage reclamation. With chaos evs takes the delayed message
// and its answer to the receiver is lost.
func TestE2eUserHome5HostedMailQuotaCustody(t *testing.T) {
	run := newUserVariantRun(t, "HOME-5", userVariantHosted)
	closing := newCaseClose(t, run.Case, nil)
	requireUserHomeDowngradePrivateNetwork(t)
	settings := defaultMailConcurrencySettings()
	settings.NetworkCount, settings.ClientsPerNetwork = 2, 3
	settings.Aliases, settings.Groups = []string{"inbox"}, nil
	settings.SenderTiming.RetryFirstTimeout = 4 * time.Second
	settings.SenderTiming.RetryMaxTimeout = 8 * time.Second
	settings.SenderTiming.RetryUnitsPerMessagePerDay = 24
	settings.CaseTimeout = 8 * time.Minute
	settings.World = closing.join
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newMailWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		networks := setUpMailNetworks(ctx, t, world, settings, addMailNetworks(ctx, t, world, settings))
		from, target := networks[0], networks[1]
		if from.NetworkId == target.NetworkId || !strings.HasSuffix(target.Domain, ".example") {
			t.Fatal("the mail fixture requires independent networks and a reserved recipient domain")
		}
		ledger := newMailLedger()
		const before = "home5-hosted-before-full"
		const pending = "home5-hosted-retry"
		submit := func(token string) *sidecar.MailSendResult {
			t.Helper()
			if err := mailNetworkSend(ctx, world, settings, ledger, networks, from, 0, token, target.Addresses[:1]); err != nil {
				t.Fatal(err)
			}
			return ledger.get(token).Sent
		}
		seed := submit(before)
		awaitHome5HostedOutcome(ctx, t, from, target.Domain, seed, sidecar.SmtpOutcomeSent, settings.Mail)
		seedEntries := awaitHome5HostedMailbox(ctx, t, target.ReaderMail, 1, settings.Mail)
		mailCheckMailbox(ctx, t, world, target, ledger, seedEntries, map[string]int64{}, map[string]int64{})
		seedId := bytes.Clone(seedEntries[0].Entry.GetId())
		t.Logf("The first SMTP transaction was acknowledged and independently read under mailbox entry %x.", seedId)

		fillRepo, err := target.CreateRepo(ctx, target.Owner(), protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		nightly, err := newWorldNightlyCount(world)
		if err != nil {
			t.Fatal(err)
		}
		defer nightly.close()
		baseline, err := nightly.storedByteCount(ctx, target.NetworkId)
		if err != nil || baseline <= 0 {
			t.Fatalf("measure the recipient's initial hosted storage: %d, %v", baseline, err)
		}
		limit := baseline + 128*1024
		clearLimit, err := worldSetNetworkLimit(ctx, target.NetworkId, "storage", limit)
		if err != nil {
			t.Fatal(err)
		}
		defer clearLimit()
		if err := worldReconcileSidecarCounters(ctx, 500); err != nil {
			t.Fatal(err)
		}
		api, err := controlPlaneDeviceApi(ctx, target.Receiver)
		if err != nil {
			t.Fatal(err)
		}
		requireHome5HostedMailStatus(ctx, t, api, false)
		fill := make([]byte, 512*1024)
		if _, err := rand.Read(fill); err != nil {
			t.Fatal(err)
		}
		const fillPath = "disposable-quota-fill.bin"
		if err := worldKeysWrite(ctx, target.Owner(), fillRepo.RepoId(), fillPath, fill); err != nil {
			t.Fatalf("commit the disposable hosted fill: %v", err)
		}
		if err := worldKeysRead(ctx, target.Owner(), fillRepo.RepoId(), fillPath, fill); err != nil {
			t.Fatal(err)
		}
		var refusal *sidecar.QuotaRefusal
		err = controlPlaneAwait(ctx, 150*time.Second, time.Second, func() (bool, error) {
			var err error
			refusal, err = worldStorageOverLimit(ctx, target.NetworkId)
			return refusal != nil, err
		})
		if err != nil || refusal == nil || refusal.LimitKey != "storage" || refusal.Limit != limit || refusal.Used < limit {
			t.Fatalf("the metered EVS write did not cross the hosted storage quota: %+v, %v", refusal, err)
		}
		fullStored, err := nightly.storedByteCount(ctx, target.NetworkId)
		if err != nil || fullStored < limit {
			t.Fatalf("the real objects do not account for the storage pressure: %d, %v", fullStored, err)
		}
		requireHome5HostedMailStatus(ctx, t, api, true)
		t.Logf("The acknowledged EVS fill crossed the hosted storage limit of %d bytes. The quota service lists %d used bytes and the authenticated mail status reports full.", limit, refusal.Used)

		// Wait for the receiver's own cache to refresh. This probe always
		// stops before the body, even if the older status still admits RCPT.
		stopAfterRcpt := errors.New("the fixture probe ends before DATA")
		probe := &WorldMailDelivery{
			Dns: target.MailDns, From: world.dnssec.sender.Address("quota-probe"), To: target.Addresses[:1],
			AfterRcpt: func() error { return stopAfterRcpt },
		}
		var probeErr error
		err = controlPlaneAwait(ctx, 45*time.Second, time.Second, func() (bool, error) {
			probeErr = world.DeliverMail(ctx, probe, settings.Mail)
			reply := mailSmtpReplyOf(probeErr)
			return reply != nil && reply.Code == 452 && strings.HasPrefix(reply.Msg, "4.2.2 ") && strings.HasPrefix(probeErr.Error(), "RCPT:"), nil
		})
		if err != nil {
			t.Fatalf("the hosted receiver did not temporarily refuse RCPT: %v (%v)", probeErr, err)
		}
		t.Logf("The routed SMTP receiver answered %v.", probeErr)

		send := submit(pending)
		deferred := awaitHome5HostedOutcome(ctx, t, from, target.Domain, send, sidecar.SmtpOutcomeDeferred, settings.Mail)
		if deferred.RetryAfter <= 0 {
			t.Fatalf("the sender's deferred outcome has no retry interval: %+v", deferred)
		}
		mailbox, err := from.SenderMails[1].SmtpMailbox()
		if err != nil {
			t.Fatal(err)
		}
		file, err := mailbox.ReadOutbox(ctx, send.EffectKey)
		if err != nil {
			t.Fatalf("the sender's other device could not read the retained outbox entry: %v", err)
		}
		verified, err := sidecar.VerifySmtpOutboxEntry(file, func(id sidecar.Id) []byte {
			return worldConsentedMemberKey(from.Senders[1], id)
		})
		file.Close()
		if err != nil || verified == nil || verified.SignerId != from.Senders[0].Sidecar().Identity().SidecarId ||
			verified.Message.SendId != send.SendId || !slices.Equal(verified.Message.Recipients, target.Addresses[:1]) {
			t.Fatalf("the deferred entry did not verify as the original signed submission: %v", err)
		}
		entries, err := mailListAll(ctx, target.ReaderMail, settings.Mail.ListEntryCount)
		if err != nil || len(entries) != 1 || !bytes.Equal(entries[0].Entry.GetId(), seedId) {
			t.Fatalf("the recipient's storage changed after refusing the queued message: %d entries, %v", len(entries), err)
		}
		t.Logf("Send %s retained effect %x in the sender's signed outbox and was deferred for %s. The recipient still held only its earlier acknowledged mail.", send.SendId, send.EffectKey, deferred.RetryAfter)

		mailboxId, ok := worldMemberMailboxId(target.Receiver)
		if !ok {
			t.Fatal("the recipient has no mailbox")
		}
		over := run.Disturb(t, world, 0, 1, userLostPush(1, mailboxId))
		shredHome5HostedFill(ctx, t, world, fillRepo)
		remaining, err := nightly.storedByteCount(ctx, target.NetworkId)
		if err != nil || remaining <= 0 || remaining >= limit || fullStored-remaining < int64(len(fill)) {
			t.Fatalf("real hosted storage did not fall below the same limit after shred: %d after %d, limit %d, %v", remaining, fullStored, limit, err)
		}
		if err := model.SetNetworkStoredByteCount(ctx, target.NetworkId, remaining); err != nil {
			t.Fatalf("publish the production EVS nightly count: %v", err)
		}
		if pressure, err := worldStorageOverLimit(ctx, target.NetworkId); err != nil || pressure != nil ||
			model.NetworkStorageLimitByteCount(ctx, target.NetworkId) != limit {
			t.Fatalf("shredding the disposable repo did not clear the unchanged hosted limit: %+v, %v", pressure, err)
		}
		requireHome5HostedMailStatus(ctx, t, api, false)
		t.Logf("EVS reclaimed %d measured bytes and cleared storage-full at the original %d-byte quota.", fullStored-remaining, limit)

		// Observe the existing scheduled sender. No second submission or
		// explicit wake is made after the original queued send.
		delivered := awaitHome5HostedOutcome(ctx, t, from, target.Domain, send, sidecar.SmtpOutcomeSent, settings.Mail)
		if !delivered.UpdateTime.After(deferred.UpdateTime) {
			t.Fatal("the sent outcome did not advance the deferred record")
		}
		awaitHome5HostedMailbox(ctx, t, target.ReaderMail, 2, settings.Mail)
		over()
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(settings.SenderTiming.RetryMaxTimeout + settings.SenderTiming.OutboxPollInterval + settings.Mail.CheckInterval):
		}
		// The prover exposes live transcript records. Join sender work
		// after the observation window before inspecting them, including
		// the mailbox diagnostic that checks for interrupted SMTP attempts.
		prover := from.Prover()
		prover.Stop()
		entries, err = mailListAll(ctx, target.ReaderMail, settings.Mail.ListEntryCount)
		if err != nil || len(entries) != 2 || !slices.ContainsFunc(entries, func(entry *sidecar.MailViewEntry) bool {
			return bytes.Equal(entry.Entry.GetId(), seedId)
		}) {
			t.Fatalf("the recipient did not retain exactly two messages including its original entry: %d entries, %v", len(entries), err)
		}
		mailCheckMailbox(ctx, t, world, target, ledger, entries, map[string]int64{}, map[string]int64{})
		attempts := prover.Prover.Sends()
		refused, acknowledged := home5HostedSmtpAttempts(attempts, send.SendId)
		_, seeded := home5HostedSmtpAttempts(attempts, seed.SendId)
		if refused == 0 || acknowledged != 1 || seeded != 1 {
			t.Fatalf("expected a quota refusal before acknowledgement and one acknowledgement per send: refused %d, retry acknowledgements %d, earlier acknowledgements %d; retry transcript: %s", refused, acknowledged, seeded, from.DescribeSend(send.SendId))
		}
		t.Logf("The scheduled retry acknowledged send %s after %d quota refusals. The reader recovered both original DKIM-verified bodies exactly once.", send.SendId, refused)
		closeUserHome5HostedMail(ctx, t, closing, settings, from, target, entries, int64(len(fill)), ledger.get(before), ledger.get(pending))
		run.Complete()
	})
}

// Ends the case while both networks' devices are open. The list is read once more, so a message the sender delivers late
// or twice is found.
func closeUserHome5HostedMail(ctx context.Context, t testing.TB, closing *caseClose, settings *mailConcurrencySettings, from, target *mailNetwork, entries []*sidecar.MailViewEntry,
	filled int64, sent ...*mailExpected) {
	t.Helper()
	const delivery, shown = "a message in the mailbox", "the message in the mailbox"
	for _, message := range sent {
		closing.Effects().Did(delivery, message.Subject)
		closing.Plant(closing.currentCapture(), "a mail's text", message.Body)
	}
	closing.Effects().Read(delivery, func(ctx context.Context) ([]string, error) {
		listed, err := mailListAll(ctx, target.ReaderMail, settings.Mail.ListEntryCount)
		subjects := []string{}
		for _, entry := range listed {
			subjects = append(subjects, entry.Entry.GetSubject())
		}
		return subjects, err
	})
	for _, entry := range entries {
		read, err := mailReadEntry(ctx, target.ReaderMail, entry)
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(sent, func(message *mailExpected) bool { return message.Subject == entry.Entry.GetSubject() })
		closing.Screens().Showed(target.Reader.Name, shown, entry.Entry.GetSubject()+"\n"+read.Read.Text)
		closing.Screens().Says(target.Reader.Name, shown, sent[index].Subject, sent[index].Body)
	}
	names := func(network *mailNetwork) map[sidecar.Id]string {
		named := map[sidecar.Id]string{}
		for _, device := range network.Clients {
			named[device.Sidecar().Identity().SidecarId] = device.Name
		}
		return named
	}
	// the first of a network's three devices admits the others, and makes its mail's repos
	signed := func(network *mailNetwork, more ...string) []string {
		said := []string{}
		for _, statement := range append([]string{"sidecar_admit", "sidecar_admit", "repo_create(mailcfg)", "repo_create(mailbox)"}, more...) {
			said = append(said, statement+" by "+network.Owner().Name)
		}
		return said
	}
	closing.expect(&caseNetwork{
		network: from.T3Network, client: from.Owner().Follower().Client(), deviceNames: names(from),
		draws:      map[string]int64{sidecar.QuotaMeterEvs: 1, sidecar.QuotaMeterSmtp: 1},
		statements: signed(from),
	}, &caseNetwork{
		network: target.T3Network, client: target.Owner().Follower().Client(), deviceNames: names(target),
		draws: map[string]int64{sidecar.QuotaMeterEvs: filled, sidecar.QuotaMeterMx: 1},
		// the repo that filled its storage, made and then shredded
		statements: signed(target, "repo_create", "repo_delete"),
	})
	closing.finish(ctx, t)
}

func requireHome5HostedMailStatus(ctx context.Context, t testing.TB, api *sidecar.SidecarApi, full bool) {
	t.Helper()
	status, err := api.MailStatus(ctx)
	if err != nil || status == nil || !status.Enabled || status.Spent || status.StorageFull != full {
		t.Fatalf("authenticated mail status with storage-full=%t: %+v, %v", full, status, err)
	}
}

func awaitHome5HostedOutcome(ctx context.Context, t testing.TB, from *mailNetwork, domain string, send *sidecar.MailSendResult, want sidecar.SmtpOutcomeKind, settings *WorldMailSettings) *sidecar.SmtpDomainOutcome {
	t.Helper()
	var result *sidecar.SmtpSendResult
	var readErr error
	err := controlPlaneAwait(ctx, settings.Timeout, settings.RetryInterval, func() (bool, error) {
		result, readErr = from.SenderMails[0].SendResult(ctx, send.SendId)
		if readErr != nil || result == nil {
			return false, nil
		}
		if !bytes.Equal(result.EffectKey, send.EffectKey) || len(result.Domains) != 1 || result.Domains[0].Domain != domain || len(result.ResentDomains) != 0 {
			return false, fmt.Errorf("the send result no longer identifies the original effect and one recipient domain: %s", mailDescribeOutcomes(result))
		}
		return result.Domains[0].Outcome == want, nil
	})
	if err != nil {
		from.Prover().Stop()
		t.Fatalf("send %s did not reach %s: %s, %v (%v); attempts: %s", send.SendId, mailOutcomeName(want), mailDescribeOutcomes(result), readErr, err, from.DescribeSend(send.SendId))
	}
	return result.Domains[0]
}

func awaitHome5HostedMailbox(ctx context.Context, t testing.TB, client *sidecar.MailClient, count int, settings *WorldMailSettings) []*sidecar.MailViewEntry {
	t.Helper()
	var entries []*sidecar.MailViewEntry
	var readErr error
	err := controlPlaneAwait(ctx, settings.Timeout, settings.RetryInterval, func() (bool, error) {
		entries, readErr = mailListAll(ctx, client, settings.ListEntryCount)
		if readErr == nil && len(entries) > count {
			return false, fmt.Errorf("the mailbox already holds %d entries", len(entries))
		}
		return readErr == nil && len(entries) == count, nil
	})
	if err != nil {
		t.Fatalf("the recipient did not list exactly %d messages: %d, %v (%v)", count, len(entries), readErr, err)
	}
	return entries
}

// Count body-free quota refusals before the first acknowledgement, and all
// acknowledgements, from the completed transcript in attempt order.
func home5HostedSmtpAttempts(attempts []*sidecartest.FakeSmtpProverSend, sendId sidecar.Id) (refused, acknowledged int) {
	for _, attempt := range attempts {
		if attempt.Preamble == nil || attempt.Result == nil {
			continue
		}
		id, ok := mailSendIdOfMessageId(attempt.Preamble.MessageId)
		if !ok || id != sendId {
			continue
		}
		if attempt.Result.Accepted {
			acknowledged++
		}
		if acknowledged == 0 && slices.Equal(attempt.Result.RecipientReplyCodes, []uint32{452}) &&
			slices.ContainsFunc(attempt.Replies, func(reply string) bool { return strings.HasPrefix(reply, "452 4.2.2 ") }) &&
			!slices.ContainsFunc(attempt.Commands, func(command string) bool {
				return strings.HasPrefix(command, "DATA\r\n") || strings.HasPrefix(command, "BDAT ")
			}) {
			refused++
		}
	}
	return
}

func shredHome5HostedFill(ctx context.Context, t testing.TB, world *World, repo *sidecar.EvsRepo) {
	t.Helper()
	if err := repo.Delete(ctx, true); err != nil {
		t.Fatalf("the owner could not authorize immediate deletion of the disposable repository: %v", err)
	}
	worker, err := newEvsConcurrencyWorker(world)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.close()
	host := *worker.host
	repoId := repo.RepoId()
	first, err := host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	place, err := sidecar.ReadEvsRepoPlace(ctx, first, repoId)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := host.Blobs.Cluster(place.ClusterId)
	if err != nil {
		t.Fatal(err)
	}
	object, _, err := sidecar.ReadEvsRepoObject(ctx, cluster, repoId)
	if err != nil || object.GetState() != protocol.EvsRepoState_EVS_REPO_SHREDDING {
		t.Fatalf("the signed immediate deletion did not enter shredding: %v, %v", object.GetState(), err)
	}
	deletionId, err := sidecar.IdFromBytes(object.GetDeletionId())
	if err != nil {
		t.Fatal(err)
	}
	clock := sidecartest.NewFakeClock(time.UnixMilli(object.GetStateMs()).Add(time.Second))
	tasks := sidecartest.NewFakeTasks(clock, sidecartest.NewFaultQueue(), nil)
	host.Clock, host.Tasks = clock, tasks
	deps := &evsservice.EvsShredDeps{
		ShredGroup: func(ctx context.Context, cluster sidecar.BlobCluster, repoId sidecar.Id, final bool) error {
			return gkmservice.ShredGroup(ctx, &host, cluster, repoId, final, nil)
		},
	}
	args := evsservice.EvsShredArgs(repoId, deletionId, false)
	for _, want := range []evsservice.EvsShredOutcome{evsservice.EvsShredWaiting, evsservice.EvsShredFirstPassDone, evsservice.EvsShredShredded} {
		outcome, err := evsservice.RunShred(ctx, &host, deps, args)
		if err != nil || outcome != want {
			t.Fatalf("run the production shred worker: outcome %d, want %d, %v", outcome, want, err)
		}
		if want != evsservice.EvsShredShredded {
			requests := tasks.AllRequests()
			if len(requests) == 0 || requests[len(requests)-1].Name != evsservice.EvsShredTaskName {
				t.Fatal("the shred job did not schedule its next pass")
			}
			next := requests[len(requests)-1]
			clock.AdvanceTo(next.RunAt)
			args = next.Args
		}
	}
	object, _, err = sidecar.ReadEvsRepoObject(ctx, cluster, repoId)
	if err != nil || object.GetState() != protocol.EvsRepoState_EVS_REPO_SHREDDED || !bytes.Equal(object.GetDeletionId(), deletionId.Bytes()) {
		t.Fatalf("the hosted tombstone does not name the authenticated deletion: %v", err)
	}
}
