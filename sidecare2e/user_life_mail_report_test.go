//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
	"github.com/urnetwork/sidecar/tlsedgeservice"
	"google.golang.org/protobuf/proto"
)

// Two hosted senders use the same sending address. The private Internet MX files feedback on two ordinary messages
// it accepted from one sender, and corrects one of its reports. The mail pass, seal and owner appeal use their normal
// stores and routes. The test's feedback adapter stands in for an external loop operator.
func TestE2eUserLife2(t *testing.T) {
	qualification := readLife2Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultMailReportSealSettings()
		settings.Mail.Aliases = []string{"inbox"}
		settings.ReporterLocalPart = "fbl"
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = settings.Mail.NetworkCount
		worldSettings.ClientsPerNetwork = settings.Mail.ClientsPerNetwork
		worldSettings.Hosts.CaseTimeout = settings.Mail.CaseTimeout
		worldSettings.mailFeedbackLoop = true
		worldSettings.SmtpFixtureVerifier = func(context.Context) sidecar.SmtpProofVerifier {
			// The stock fake prover writes EHLO and MAIL as its fourth and fifth TLS client records.
			// Use the same proof release script as TestConnectionCarriesAnHonestSendThroughTheSession.
			return sidecartest.NewFakeSmtpProofVerifier(&sidecartest.FakeSmtpProofScript{
				HoldAfterClientRecords: 3, MailForwardedAtClientRecord: 5,
			})
		}
		startedAt := time.Now()
		world := NewWorld(t, worldSettings)
		defer world.Close()
		hosts := world.HostsSettings()
		defer server.Testing_PushAbuseConfig(fmt.Sprintf(
			"protected_names: {roots: [%q], platform: [platform.fixture.example]}\n", hosts.SmtpRoot))()
		defer server.Config.PushSimpleResource("smtpedge.yml", fmt.Appendf(nil,
			"root: %s\nreport_host: %s\nhelo_domain: %s\nsending_addresses:\n  - {address: %s, helo: %s}\n",
			hosts.SmtpRoot, hosts.SmtpReportHost, hosts.SmtpHeloDomain, hosts.SmtpAddress, hosts.SmtpHeloName))()
		defer controller.InstallAbuseEffects()()
		records := &life2AbuseRecords{}
		defer controller.SetAbuseRecordMailer(records)()
		ctx, cancel := world.StepContext(t.Context(), settings.Mail.CaseTimeout)
		defer cancel()
		networks := setUpMailNetworks(ctx, t, world, settings.Mail, addMailNetworks(ctx, t, world, settings.Mail))
		sender, neighbor := networks[0], networks[1]
		reported := life2ReportNetwork(ctx, t, world, sender)
		unrelated := life2ReportNetwork(ctx, t, world, neighbor)
		capture := world.T3().Net().Capture()
		firstCanary := capture.CanaryText("first message")
		secondCanary := capture.CanaryText("second message")
		neighborCanary := capture.CanaryText("unrelated message")

		since := server.NowUtc().Add(-time.Minute)
		first := life2Send(ctx, t, world, settings.Mail, sender, "first", firstCanary)
		second := life2Send(ctx, t, world, settings.Mail, sender, "second", secondCanary)
		firstReport := life2Feedback(ctx, t, world, first, smtpedgeservice.SmtpComplaintTypeAbuse, false)
		secondReport := life2Feedback(ctx, t, world, second, smtpedgeservice.SmtpComplaintTypeAbuse, true)
		if !bytes.Contains(firstReport, []byte(firstCanary)) || bytes.Contains(secondReport, []byte(secondCanary)) {
			t.Fatal("the provider fixture did not deliver the expected full-message and header-only reports")
		}
		checkComplaint := func(checkpoint string, sent *life2SentMail, report []byte) {
			qualification.checkComplaint(t, ctx, world, settings, reported, since, checkpoint, sent, report)
		}

		var cursor model.AbuseSmtpComplaintCursor
		passSettings := controller.DefaultAbuseMailSettings()
		pass := func() *controller.AbuseMailPassResult {
			// Advance the worker's eligibility check beyond its normal grace period without waiting in real time.
			result := controller.RunAbuseMailPass(ctx, cursor, server.NowUtc().Add(passSettings.ComplaintGrace+time.Second), passSettings)
			if result.FailedCount != 0 || result.More {
				t.Fatalf("the mail pass left work behind: %+v", result)
			}
			cursor = result.Next
			return result
		}
		if err := mailReportDeliver(ctx, world, settings, "no-report-token@"+hosts.SmtpReportHost, firstReport); !mailReportPermanent(err) {
			t.Fatalf("the platform SMTP recipient without a delivery token: %v", err)
		}
		if result := pass(); result.ComplaintCaseCount != 0 || result.HaltRecordedCount != 0 {
			t.Fatalf("the report with no delivery token left work: %+v", result)
		}
		if page := life2ReadReports(ctx, t, world, settings, reported, since); len(page.Complaints) != 0 || len(page.Aggregates) != 0 {
			t.Fatal("the tokenless report left customer records")
		}
		if count := life2CaseCount(ctx, sender.NetworkId, reported.Domain); count != 0 {
			t.Fatalf("the tokenless report opened %d cases", count)
		}

		attempts := &sync.RWMutex{}
		deliver := func(report []byte) {
			t.Helper()
			before := world.PlatformReportOutcomes()[smtpedgeservice.SmtpReportOutcomeComplaint]
			if err := mailReportAwaitDelivery(ctx, world, settings, attempts, reported.Recipient, report); err != nil {
				t.Fatalf("deliver the fixture's signed feedback: %v", err)
			}
			if count := world.PlatformReportOutcomes()[smtpedgeservice.SmtpReportOutcomeComplaint]; count != before+1 {
				t.Fatalf("the intake did not accept this feedback as a complaint: %v", world.PlatformReportOutcomes())
			}
		}
		deliver(firstReport)
		if result := pass(); result.ComplaintCaseCount != 1 || result.HaltRecordedCount != 0 {
			t.Fatalf("the first complaint should reach review without a halt: %+v", result)
		}
		if count := life2CaseCount(ctx, sender.NetworkId, reported.Domain); count != 1 {
			t.Fatalf("the accepted first report opened %d cases, want one", count)
		}
		checkComplaint(life2FirstComplaint, first, firstReport)
		deliver(firstReport)
		if status := life2Status(ctx, t, world, sender); len(status.Halts) != 0 {
			t.Fatal("a repeated notification alone reached the Pro halt threshold")
		}
		deliver(secondReport)
		status := life2Status(ctx, t, world, sender)
		if status.Tier != "pro" || len(status.Halts) != 1 || status.Halts[0].Label != "" || status.Halts[0].Trigger != smtpedgeservice.SmtpHaltTriggerProRate ||
			status.Halts[0].EndTime-status.Halts[0].StartTime != smtpedgeservice.SmtpHaltDuration.Milliseconds() {
			t.Fatalf("the reported sender's current tier and halts: %s, %+v", status.Tier, status.Halts)
		}
		halt := status.Halts[0]
		life2AwaitEdgeHalt(ctx, t, world, settings, sender.NetworkId, "", halt.EndTime)
		life2CheckHaltedSend(ctx, t, world, settings.Mail, sender, halt.EndTime)
		if result := pass(); result.HaltRecordedCount != 1 || result.SuspendedCount != 0 {
			t.Fatalf("the two distinct reports should cause one network halt: %+v", result)
		}
		haltId := halt.HaltId
		action := model.GetAbuseAction(ctx, haltId)
		if action == nil || action.Kind != model.AbuseActionKindMailHalt || !action.ByMachine || action.AppliedTime == nil ||
			action.NetworkId == nil || *action.NetworkId != sender.NetworkId || action.Target != reported.Domain {
			t.Fatalf("the mail pass's recorded action: %+v", action)
		}
		if status := life2Status(ctx, t, world, neighbor); len(status.Halts) != 0 {
			t.Fatal("the unrelated sender inherited a halt from its shared sending address")
		}
		neighborSend := life2Send(ctx, t, world, settings.Mail, neighbor, "neighbor", neighborCanary)
		if neighborSend.row.SendingAddress != first.row.SendingAddress {
			t.Fatal("the two private senders did not use the same SMTP address")
		}
		life2CheckSeals(ctx, t, world, settings, reported, unrelated, since, map[*life2SentMail][]byte{
			first: firstReport, second: secondReport,
		})
		if page := life2ReadReports(ctx, t, world, settings, unrelated, since); len(page.Complaints) != 0 || len(page.Aggregates) != 0 {
			t.Fatal("the unrelated network could read the reported sender's feedback")
		}
		checkComplaint(life2ActiveHalt, second, secondReport)

		// Before the operator's correction, an ordinary recheck keeps the active halt. Only the affected owner may
		// recheck it, and the signed correction cancels the first complaint including its duplicate delivery.
		request := &handlers.SmtpAppealArgs{HaltId: &haltId}
		life2JSON(t, ctx, world, http.MethodPost, "/smtp/appeal", sender.Owner().Bearer(), http.StatusForbidden, request, nil)
		life2JSON(t, ctx, world, http.MethodPost, "/smtp/appeal", life2OwnerCredential(neighbor), http.StatusNotFound, request, nil)
		var appeal handlers.SmtpAppealResult
		ownerCredential := life2OwnerCredential(sender)
		life2JSON(t, ctx, world, http.MethodPost, "/smtp/appeal", ownerCredential, http.StatusOK, request, &appeal)
		if len(appeal.Halts) != 1 || appeal.Halts[0].HaltId != haltId || appeal.Halts[0].Lifted {
			t.Fatalf("the recheck took an uncorrected halt away: %+v", appeal.Halts)
		}
		deliver(life2Feedback(ctx, t, world, first, smtpedgeservice.SmtpComplaintTypeNotSpam, true))
		appeal = handlers.SmtpAppealResult{}
		life2JSON(t, ctx, world, http.MethodPost, "/smtp/appeal", ownerCredential, http.StatusOK, request, &appeal)
		if len(appeal.Halts) != 1 || appeal.Halts[0].HaltId != haltId || !appeal.Halts[0].Lifted {
			t.Fatalf("the affected owner could not lift the corrected halt: %+v", appeal.Halts)
		}
		if status := life2Status(ctx, t, world, sender); len(status.Halts) != 0 {
			t.Fatal("the lifted halt still holds SMTP")
		}
		if action := model.GetAbuseAction(ctx, haltId); action == nil || action.ReviewState != model.AbuseReviewStateLiftedWrong {
			t.Fatalf("the original action did not record the lift: %+v", action)
		}
		records.check(t, action.CaseId, haltId, reported.Domain)
		life2AwaitEdgeHalt(ctx, t, world, settings, sender.NetworkId, "", 0)
		recovered := life2Send(ctx, t, world, settings.Mail, sender, "after-appeal", capture.CanaryText("message after appeal"))
		life2CheckThirdHalt(ctx, t, world, sender.NetworkId, recovered, pass, deliver)
		life2Send(ctx, t, world, settings.Mail, neighbor, "neighbor-while-suspended", capture.CanaryText("unrelated message during suspension"))
		kept, err := world.AwaitMailMessage(ctx, sender.Reader, sender.ReaderMail, first.subject, nil, settings.Mail.Mail)
		if err != nil || kept == nil || !strings.Contains(kept.Read.Text, firstCanary) {
			t.Fatalf("the sender's private sent copy during its suspension: %v", err)
		}
		checkComplaint(life2Suspended, second, secondReport)

		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		// a listener's lease keeps its own ticket key in its one Redis row (DESIGN D-SOCK-23), and nowhere else
		if err := capture.ExpectCredential("socket_ticket_lease_key", sidecartest.PrivacyClassRedis, "redis {sg_"); err != nil {
			t.Fatal(err)
		}
		findings := capture.Scan()
		scannedAt := time.Now()
		fleetRows := map[string]string{}
		var mxMatches, tlsMatches int
		for _, finding := range findings {
			if key := userDayPrivacyMxFleetKey(finding, startedAt, scannedAt); key != "" {
				fleetRows[key] = "MX"
				mxMatches++
				continue
			}
			if key := life2TlsFleetKey(finding, startedAt, scannedAt); key != "" {
				fleetRows[key] = "TLS"
				tlsMatches++
				continue
			}
			t.Error(life2PrivacyFindingText(finding))
		}
		server.Redis(ctx, func(redis server.RedisClient) {
			for key, fleet := range fleetRows {
				length, lengthErr := redis.StrLen(ctx, key).Result()
				ttl, ttlErr := redis.PTTL(ctx, key).Result()
				if lengthErr != nil || ttlErr != nil || length != 32 || ttl <= 0 || 25*time.Hour < ttl {
					t.Fatalf("the documented %s fleet Redis row must hold exactly 32 bytes and expire within 25 hours", fleet)
				}
			}
		})
		if mxMatches == 0 || tlsMatches == 0 {
			t.Errorf("expected the full hosted fixture's MX and TLS daily Redis rows, found %d MX and %d TLS matches", mxMatches, tlsMatches)
		}
		t.Logf("the scan inspected %d MX and %d TLS fleet-key matches in %d documented daily Redis rows", mxMatches, tlsMatches, len(fleetRows))
		if objects, keys, rows := stores.Counts(); objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
			t.Fatalf("the storage scan read %d objects, %d Redis keys and %d Postgres rows with %d read errors", objects, keys, rows, len(stores.Errors()))
		}
		if qualification != nil {
			qualification.finish(t, world)
		}
	})
}

const (
	life2FirstComplaint = "after the first complaint"
	life2ActiveHalt     = "during the recorded sender halt"
	life2Suspended      = "during the sender suspension"
)

// Tracks the sealed complaint read and the one added GKM interruption in a full phase.
type life2Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	faults     int
	completed  bool
}

// A direct replay can run the original feedback journey without a cadence.
func readLife2Qualification(t testing.TB) *life2Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("LIFE-2 scheduling requires the hosted stack, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{life2FirstComplaint, life2ActiveHalt, life2Suspended}
	return &life2Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// Reads the same mailbox generation and sealed, provider-signed complaint through the original enrolled owner.
// The owner-scoped reports route keeps serving the original ciphertext while the owned GKM origin is stopped.
func (self *life2Qualification) checkComplaint(t testing.TB, ctx context.Context, world *World, settings *mailReportSealSettings,
	network *mailReportNetwork, since time.Time, checkpoint string, sent *life2SentMail, reportBytes []byte,
) {
	t.Helper()
	if self == nil || !self.chaos || self.checkpoint != checkpoint {
		return
	}
	gkm := world.Block(WorldBlockGkm)
	if self.faults != 0 || gkm == nil || gkm.RunCount() != 1 {
		t.Fatal("LIFE-2 requires the original private GKM run before the selected outage")
	}
	readComplaint := func() *model.SmtpReportsComplaint {
		t.Helper()
		var complaint *model.SmtpReportsComplaint
		for _, candidate := range life2ReadReports(ctx, t, world, settings, network, since).Complaints {
			if candidate == nil || candidate.Type != smtpedgeservice.SmtpComplaintTypeAbuse ||
				!bytes.Equal(candidate.MessageIdHash, sent.row.MessageIdHash) || candidate.XUrRef != sent.ref {
				continue
			}
			if complaint != nil {
				t.Fatalf("the owner saw multiple receipts for the selected complaint %s", checkpoint)
			}
			complaint = candidate
		}
		if complaint == nil || complaint.ComplaintId == (server.Id{}) || complaint.ArrivalTime < since.UnixMilli() ||
			complaint.Reporter != world.dnssec.sender.Domain() || complaint.Domain != network.Domain ||
			complaint.DkimResult != smtpedgeservice.SmtpDkimResultPass ||
			complaint.JoinResult != string(smtpedgeservice.SmtpConfidenceHigh) || len(complaint.SealedReport) == 0 {
			t.Fatalf("the owner did not read the attributed, DKIM-verified sealed complaint %s", checkpoint)
		}
		return complaint
	}
	verifyPlaintext := func(complaint *model.SmtpReportsComplaint) uint64 {
		t.Helper()
		keys, err := mailReportDropKeys(ctx, network)
		if err != nil {
			t.Fatalf("the normal owner read could not open a mailbox generation %s: %v", checkpoint, err)
		}
		// The existing owner opener lists every generation in order, starting at one.
		for index, key := range keys {
			plain, err := sidecartest.OpenSmtpSealedReportFixture(key, sidecar.Id(network.NetworkId), time.UnixMilli(complaint.ArrivalTime), complaint.SealedReport)
			if err == nil && bytes.Equal(plain, reportBytes) {
				return uint64(index) + 1
			}
		}
		t.Fatalf("the owner did not open the exact provider-signed complaint %s", checkpoint)
		return 0
	}
	owner := network.Owner()
	follower := owner.Follower()
	if !owner.Sidecar().Admitted() || follower == nil {
		t.Fatal("LIFE-2 requires the admitted original mailbox owner")
	}
	state := follower.VerifiedState()
	if state == nil {
		t.Fatal("LIFE-2 requires the owner's verified mailbox authority")
	}
	before := readComplaint()
	openedGeneration := verifyPlaintext(before)
	mailboxKey, err := owner.Gkm.RepoKey(ctx, network.MailboxId, openedGeneration)
	if err != nil || mailboxKey == nil || mailboxKey.RepoId() != network.MailboxId ||
		mailboxKey.GroupId() == (sidecar.Id{}) || mailboxKey.Generation() != openedGeneration {
		t.Fatalf("the owner did not verify the generation that opened the complaint %s: %v", checkpoint, err)
	}
	apiArgs, err := owner.Sidecar().GkmApiArgs()
	if err != nil || apiArgs == nil || apiArgs.GkmUrl != world.T3().Api().ServiceOrigin(WorldBlockGkm) {
		t.Fatalf("open the owner's GKM reader at the private origin: %v", err)
	}
	api, err := sidecar.NewGkmApi(apiArgs)
	if err != nil {
		t.Fatalf("open the owner's GKM read client: %v", err)
	}
	api.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: network.MailboxId, Role: sidecar.GkmScopeRoleRead}})
	readGeneration := func() (*protocol.GkmGenerationsReply, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return api.Generations(window, network.MailboxId, mailboxKey.GroupId(), openedGeneration-1)
	}
	verifyGeneration := func() []byte {
		t.Helper()
		reply, err := readGeneration()
		rotations := reply.GetGenerations()
		if err != nil || len(rotations) == 0 {
			t.Fatalf("the owner did not read the original mailbox generation %s: %v", checkpoint, err)
		}
		encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(rotations[0])
		if err != nil {
			t.Fatalf("encode the signed mailbox generation for readback: %v", err)
		}
		generation, err := sidecar.ParseGenRotate(encoded, mailboxKey.GroupId(), openedGeneration, sidecar.GkmIdentityKeys(state))
		if err != nil || generation == nil || !bytes.Equal(generation.Rotate.GetRepoId(), network.MailboxId.Bytes()) ||
			!bytes.Equal(generation.Rotate.GetCommitment(), mailboxKey.Commitment()) ||
			!proto.Equal(generation.Rotate.GetAuth(), mailboxKey.Auth()) || !state.OnChain(generation.Rotate.GetAuth()) {
			t.Fatalf("the signed GKM statement did not match the owner's verified mailbox generation %s: %v", checkpoint, err)
		}
		return encoded
	}

	signed := verifyGeneration()
	t.Logf("LIFE-2 %s verified the original sealed complaint and signed mailbox generation %d", checkpoint, openedGeneration)
	if err := world.Stop(WorldBlockGkm); err != nil {
		t.Fatalf("stop the private GKM block %s: %v", checkpoint, err)
	}
	reply, err := readGeneration()
	unavailable, ok := sidecar.GkmErrorOf(err)
	if reply != nil || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("the owner did not see a retryable GKM 503 with no mailbox generation %s: %v", checkpoint, err)
	}
	if _, available := gkm.Status(); available || gkm.RunCount() != 1 || !reflect.DeepEqual(readComplaint(), before) {
		t.Fatalf("the GKM cut did not keep the exact sealed complaint readable %s", checkpoint)
	}
	t.Logf("LIFE-2 %s observed retryable GKM HTTP 503 while the owner's sealed complaint stayed readable", checkpoint)
	if err := world.Start(WorldBlockGkm); err != nil {
		t.Fatalf("restart the private GKM block on its existing stores %s: %v", checkpoint, err)
	}
	if err := world.T3().SyncGates(ctx, network.NetworkId, state.Pin().GetVersion()); err != nil {
		t.Fatalf("wait for the restarted GKM gate to load the original owner authority %s: %v", checkpoint, err)
	}
	if gkm.RunCount() != 2 || !bytes.Equal(verifyGeneration(), signed) {
		t.Fatalf("LIFE-2 expected one restart and the original signed mailbox generation %s", checkpoint)
	}
	after := readComplaint()
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("LIFE-2 expected the original sealed complaint after GKM restarted %s", checkpoint)
	}
	if verifyPlaintext(after) != openedGeneration {
		t.Fatalf("LIFE-2 expected the original mailbox generation to open the recovered complaint %s", checkpoint)
	}
	self.faults++
	t.Logf("LIFE-2 %s recovered the original sealed complaint and signed mailbox generation %d", checkpoint, openedGeneration)
}

// Confirms the original scenario completed and only the selected block restarted.
func (self *life2Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if self.faults != wantFaults {
		t.Fatalf("LIFE-2 verified %d additional GKM outages, want %d", self.faults, wantFaults)
	}
	for _, block := range world.blocks {
		wantRuns := 1
		if block.Name() == WorldBlockGkm {
			wantRuns += wantFaults
		}
		if runs := block.RunCount(); block.currentRun() == nil || runs != wantRuns {
			t.Fatalf("LIFE-2 %s started %d times, want %d and a running block", block.Name(), runs, wantRuns)
		}
	}
	self.completed = true
	t.Log("LIFE-2 completed the private feedback intake, sender enforcement, authorized lift, independent neighbor deliveries, and storage privacy scan")
}

// Emits a single stock receipt once the original scenario and cleanup succeed.
func (self *life2Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("LIFE-2 did not complete its hosted stock journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"LIFE-2","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}

const (
	life2TlsFleetSecretKind   = "tls_visitor_fleet_daily"
	life2TlsFleetSourcePrefix = "redis {vhk}tls:"
)

// DESIGN §2.8 tls-2 and §13.9 keep the raw TLS edge fleet key in one canonical daily Redis row.
// The fresh private database can hold only rows for UTC days during the fixture's lifetime.
func life2TlsFleetKey(finding *sidecartest.PrivacyFinding, startedAt, scannedAt time.Time) string {
	if finding.Needle != life2TlsFleetSecretKind || finding.NeedleKind != "secret" ||
		finding.Class != sidecartest.PrivacyClassRedis || finding.Form != "raw" || finding.View != "" {
		return ""
	}
	dayText, ok := strings.CutPrefix(finding.Source, life2TlsFleetSourcePrefix)
	if !ok {
		return ""
	}
	day, err := time.Parse("20060102", dayText)
	const utcDay = 24 * time.Hour
	if err != nil || day.Before(startedAt.UTC().Truncate(utcDay)) || day.After(scannedAt.UTC().Truncate(utcDay)) {
		return ""
	}
	key := tlsedgeservice.TlsVisitorFleetKeyName(day)
	if finding.Source != "redis "+key {
		return ""
	}
	return key
}

func life2PrivacyFindingText(finding *sidecartest.PrivacyFinding) string {
	summary := userDayPrivacyFindingText(finding)
	if finding.NeedleKind != "secret" || finding.Class != sidecartest.PrivacyClassRedis {
		return summary
	}
	keyClass := "other"
	switch finding.Needle {
	case "K_mxc_day":
		keyClass = "MX fleet daily"
	case life2TlsFleetSecretKind:
		keyClass = "TLS fleet daily"
	case "tls_visitor_fleet_record", "tls_visitor_fleet_affinity":
		keyClass = "TLS fleet derived"
	case "socket_ticket_lease_key":
		keyClass = "socket listener lease"
	}
	namespace := "other"
	switch {
	case strings.HasPrefix(finding.Source, "redis {vhk}mx:"):
		namespace = "MX fleet daily"
	case strings.HasPrefix(finding.Source, life2TlsFleetSourcePrefix):
		namespace = "TLS fleet daily"
	case strings.HasPrefix(finding.Source, "redis {sg_"):
		namespace = "socket listener group"
	}
	return fmt.Sprintf("%s (key class %s, namespace %s, raw %t, direct %t)",
		summary, keyClass, namespace, finding.Form == "raw", finding.View == "")
}

func TestUserLife2TlsFleetPrivacyScope(t *testing.T) {
	startedAt := time.Date(2026, 12, 3, 23, 59, 59, 0, time.UTC).In(time.FixedZone("fixture local time", -8*60*60))
	scannedAt := startedAt.Add(2 * time.Second)
	valid := sidecartest.PrivacyFinding{
		Needle: life2TlsFleetSecretKind, NeedleKind: "secret", Class: sidecartest.PrivacyClassRedis, Form: "raw",
	}
	for _, day := range []time.Time{startedAt, scannedAt} {
		key := tlsedgeservice.TlsVisitorFleetKeyName(day)
		valid.Source = "redis " + key
		if got := life2TlsFleetKey(&valid, startedAt, scannedAt); got != key {
			t.Fatal("the documented daily row during the fixture lifetime was not recognized")
		}
	}
	for _, test := range []struct {
		name   string
		change func(*sidecartest.PrivacyFinding)
	}{
		{"old day", func(f *sidecartest.PrivacyFinding) { f.Source = "redis {vhk}tls:20261202" }},
		{"future day", func(f *sidecartest.PrivacyFinding) { f.Source = "redis {vhk}tls:20261205" }},
		{"unrelated Redis key", func(f *sidecartest.PrivacyFinding) { f.Source = "redis synthetic key to withhold" }},
		{"row suffix", func(f *sidecartest.PrivacyFinding) { f.Source += ":extra" }},
		{"MX namespace", func(f *sidecartest.PrivacyFinding) { f.Source = "redis {vhk}mx:20261204" }},
		{"other capture class", func(f *sidecartest.PrivacyFinding) { f.Class = sidecartest.PrivacyClassLog }},
		{"content", func(f *sidecartest.PrivacyFinding) { f.NeedleKind = "value" }},
		{"encoded key", func(f *sidecartest.PrivacyFinding) { f.Form = "hex" }},
		{"nested key", func(f *sidecartest.PrivacyFinding) { f.View = "gzip" }},
		{"derived key", func(f *sidecartest.PrivacyFinding) { f.Needle = "tls_visitor_fleet_record" }},
		{"unknown key", func(f *sidecartest.PrivacyFinding) { f.Needle = "unknown synthetic key to withhold" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			finding := valid
			test.change(&finding)
			if life2TlsFleetKey(&finding, startedAt, scannedAt) != "" {
				t.Fatal("the documented TLS fleet row must not admit this finding")
			}
		})
	}
	finding := sidecartest.PrivacyFinding{
		Needle: "unknown synthetic key to withhold", NeedleKind: "secret", Class: sidecartest.PrivacyClassRedis,
		Source: "redis synthetic row to withhold", Form: "synthetic form to withhold", View: "synthetic view to withhold",
	}
	want := "the privacy scan found an unexpected secret in CC3/redis (key class other, namespace other, raw false, direct false)"
	if life2PrivacyFindingText(&finding) != want {
		t.Fatal("the diagnostic must print only fixed labels and metadata flags")
	}
}

type life2SentMail struct {
	sendId  sidecar.Id
	subject string
	raw     []byte
	ref     string
	row     *smtpedgeservice.SmtpSendRecord
}

// Send the ordinary message through the queued mail client and real edge to the world's own MX. Read the metadata
// committed by that edge and the exact bytes recorded by the recipient's MX.
func life2Send(ctx context.Context, t testing.TB, world *World, settings *mailConcurrencySettings, network *mailNetwork, name string, body string) *life2SentMail {
	t.Helper()
	queued, token := life2Queue(ctx, t, world, settings, network, name, body)
	return life2AwaitSent(ctx, t, world, settings, network, name, queued, token)
}

// What the world's MX and the edge hold of a message the network queued, once the MX has taken it.
func life2AwaitSent(ctx context.Context, t testing.TB, world *World, settings *mailConcurrencySettings, network *mailNetwork, name string, queued *sidecar.MailSendResult, token string) *life2SentMail {
	t.Helper()
	if _, err := world.AwaitMailSendResult(ctx, network.Prover(), network.ReaderMail, queued.SendId, func(result *sidecar.SmtpSendResult) bool {
		return len(result.Domains) == 1 && result.Domains[0].Outcome == sidecar.SmtpOutcomeSent
	}, settings.Mail); err != nil {
		t.Fatalf("the private MX did not accept the %s fixture message: %v", name, err)
	}
	messages, err := mailMxMessages(world)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if message.Token != token {
			continue
		}
		refText := message.Header.Get("X-UR-Ref")
		ref, refErr := smtpedgeservice.ParseSmtpXUrRef(refText)
		hash := smtpedgeservice.SmtpMessageIdHash(message.Header.Get("Message-ID"))
		if refErr != nil || len(hash) == 0 || !message.Transaction.Secure {
			t.Fatalf("the private MX receipt for %s has valid reference %t, message hash %t, and TLS %t",
				name, refErr == nil, len(hash) != 0, message.Transaction.Secure)
		}
		t.Logf("the private MX accepted the %s fixture message over TLS", name)
		sendingAddress := world.HostsSettings().SmtpAddress
		var row *smtpedgeservice.SmtpSendRecord
		awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the edge metadata for the %s private MX receipt", name), func(ctx context.Context) (bool, error) {
			rows, err := model.FindSmtpSends(ctx, &smtpedgeservice.SmtpJoinKey{SendId: ref.SendId})
			if err != nil {
				return false, err
			}
			if len(rows) == 0 {
				return false, nil
			}
			if len(rows) != 1 {
				return false, fmt.Errorf("found %d records for one edge send", len(rows))
			}
			candidate := rows[0]
			matchingNetwork := candidate.NetworkId == sidecar.Id(network.NetworkId)
			matchingHash := bytes.Equal(candidate.MessageIdHash, hash)
			matchingKey := candidate.XUrRefKeyId == ref.KeyId
			matchingAddress := candidate.SendingAddress == sendingAddress
			completed := !candidate.EndTime.IsZero()
			if !(matchingNetwork && matchingHash && matchingKey && matchingAddress && completed && candidate.RecipientCount == 1) {
				return false, fmt.Errorf("the stored send has %d recipients, completed %t, matching network %t, matching message hash %t, matching reference key %t, and matching sending address %t",
					candidate.RecipientCount, completed, matchingNetwork, matchingHash, matchingKey, matchingAddress)
			}
			row = candidate
			return true, nil
		})
		return &life2SentMail{sendId: queued.SendId, subject: mailSubjectPrefix + token, raw: message.Transaction.Message, ref: refText, row: row}
	}
	t.Fatalf("the private MX has no receipt for %s", name)
	return nil
}

func life2Queue(ctx context.Context, t testing.TB, world *World, settings *mailConcurrencySettings, network *mailNetwork, name string, body string) (*sidecar.MailSendResult, string) {
	t.Helper()
	token := "life2-" + name + "-" + world.T3().Net().Capture().CanaryText(name+" subject")
	recipient := world.dnssec.sender.Address(settings.InternetTo)
	queued, err := mailSend(ctx, network.ReaderMail, &sidecar.MailSendArgs{
		From: network.Addresses[0], To: []string{recipient}, Subject: mailSubjectPrefix + token, Text: body,
	}, settings.Mail)
	if err != nil || queued == nil || !queued.SentCopy || len(queued.EffectKey) == 0 {
		t.Fatalf("queue the %s fixture message: %v", name, err)
	}
	network.WakeProver()
	return queued, token
}

// Wait for the unmodified edge's hold reload, both when the actual halt arrives and when the appeal removes it: the
// network's halt, or with a label that burner's alone.
func life2AwaitEdgeHalt(ctx context.Context, t testing.TB, world *World, settings *mailReportSealSettings, networkId server.Id, label string, end int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.ReadTimeout)
	defer cancel()
	key, field := "{smq_"+sidecar.Id(networkId).String()+"}", "h"
	if label != "" {
		field += ":" + label
	}
	var want string
	if end != 0 {
		want = strconv.FormatInt(end, 10)
	}
	tick := time.NewTicker(settings.ReadRetryInterval)
	defer tick.Stop()
	for {
		fields, err := world.T3().Host().Redis.HashGetAll(ctx, key)
		if err != nil {
			t.Fatalf("read the SMTP edge's halt projection: %v", err)
		}
		if string(fields[field]) == want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the SMTP edge's halt projection did not converge: %v", ctx.Err())
		case <-tick.C:
		}
	}
}

func life2CheckHaltedSend(ctx context.Context, t testing.TB, world *World, settings *mailConcurrencySettings, network *mailNetwork, end int64) {
	t.Helper()
	queued, token := life2Queue(ctx, t, world, settings, network, "during-halt", world.T3().Net().Capture().CanaryText("held message"))
	life2RequireHeld(ctx, t, world, settings, network, queued, token, end)
}

// Requires that a queued message waits for the end of the halt that holds it, and that the MX has not seen it.
func life2RequireHeld(ctx context.Context, t testing.TB, world *World, settings *mailConcurrencySettings, network *mailNetwork, queued *sidecar.MailSendResult, token string, end int64) {
	t.Helper()
	if _, err := world.AwaitMailSendResult(ctx, network.Prover(), network.ReaderMail, queued.SendId, func(result *sidecar.SmtpSendResult) bool {
		if len(result.Domains) != 1 || result.Domains[0].Outcome != sidecar.SmtpOutcomeDeferred {
			return false
		}
		outcome := result.Domains[0]
		retry := outcome.UpdateTime.Add(outcome.RetryAfter)
		return retry.Sub(time.UnixMilli(end)).Abs() < time.Minute
	}, settings.Mail); err != nil {
		t.Fatalf("the ordinary send did not defer to the current halt's expiry: %v", err)
	}
	messages, err := mailMxMessages(world)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if message.Token == token {
			t.Fatal("the private destination MX took a message during the network's halt")
		}
	}
}

func life2CheckThirdHalt(ctx context.Context, t testing.TB, world *World, networkId server.Id, recovered *life2SentMail, pass func() *controller.AbuseMailPassResult, deliver func([]byte)) {
	t.Helper()
	// The earlier halts are two elapsed fixture decisions. The first live halt's successful appeal took it out
	// of the count. Recording the third actual complaint-driven halt must use the same worker rung.
	now := server.NowUtc()
	for _, age := range []time.Duration{96 * time.Hour, 48 * time.Hour} {
		if err := model.SetSmtpHalt(ctx, &smtpedgeservice.SmtpHalt{
			HaltId: sidecar.NewId(), NetworkId: sidecar.Id(networkId), Trigger: smtpedgeservice.SmtpHaltTriggerProRate,
			StartTime: now.Add(-age),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if result := pass(); result.HaltRecordedCount != 2 || result.SuspendedCount != 0 {
		t.Fatalf("the two historical halts reached the wrong rung: %+v", result)
	}
	deliver(life2Feedback(ctx, t, world, recovered, smtpedgeservice.SmtpComplaintTypeAbuse, true))
	if result := pass(); result.HaltRecordedCount != 1 || result.SuspendedCount != 1 {
		t.Fatalf("the third counted network halt did not suspend the sender: %+v", result)
	}
	standing, found := model.GetNetworkAbuseStanding(ctx, networkId, server.NowUtc())
	if !found || standing.Standing != model.AbuseStandingSuspended {
		t.Fatalf("the sender's durable standing after the third halt: %+v", standing)
	}
}

// The test stands in for the feedback-loop operator. The fixture MX has the original outgoing headers; its inbound
// hop uses the same fixture SMTP address and receipt time as the send log.
func life2Feedback(ctx context.Context, t testing.TB, world *World, sent *life2SentMail, kind string, headersOnly bool) []byte {
	t.Helper()
	signed, err := signWorldMailReport(ctx, world.dnssec.sender, "fbl", life2FeedbackText(world, sent, sent.raw, sent.row.EndTime, kind, headersOnly))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// The report of the operator before it signs it, about raw as its MX would have taken it from sent's address at that
// time.
func life2FeedbackText(world *World, sent *life2SentMail, raw []byte, at time.Time, kind string, headersOnly bool) []byte {
	mx := world.dnssec.sender
	received := fmt.Appendf(nil, "Received: from %s ([%s]) by %s; %s\r\n",
		world.HostsSettings().SmtpHeloName, sent.row.SendingAddress, mx.settings.MxHost, at.UTC().Format(time.RFC1123Z))
	return sidecartest.BuildSmtpArfReport(mx.Domain(), kind, append(received, raw...), headersOnly)
}

func life2ReportNetwork(ctx context.Context, t testing.TB, world *World, network *mailNetwork) *mailReportNetwork {
	t.Helper()
	if err := network.Sync(ctx, network.Owner().Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the mailbox's report seal key", func(ctx context.Context) (bool, error) {
		_, err := network.Owner().Gkm.DropKey(ctx, network.MailboxId)
		return err == nil, nil
	})
	hosts := world.HostsSettings()
	token, err := worldNetworkReportToken(ctx, network.NetworkId, hosts.DnsRoot)
	if err != nil || token == "" {
		t.Fatalf("the private network's report route: %v", err)
	}
	return &mailReportNetwork{WorldNetwork: network.WorldNetwork, Domain: network.Domain, MailboxId: network.MailboxId, Recipient: token + "@" + hosts.SmtpReportHost}
}

func life2ReadReports(ctx context.Context, t testing.TB, world *World, settings *mailReportSealSettings, network *mailReportNetwork, since time.Time) *model.SmtpReportsResult {
	t.Helper()
	page, err := mailReportsRead(ctx, world, settings, network, since)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func life2CheckSeals(ctx context.Context, t testing.TB, world *World, settings *mailReportSealSettings, owner *mailReportNetwork, neighbor *mailReportNetwork, since time.Time, sentReports map[*life2SentMail][]byte) {
	t.Helper()
	keys, err := mailReportDropKeys(ctx, owner)
	if err != nil || len(keys) == 0 {
		t.Fatalf("the owner has no mailbox keys for the report: %v", err)
	}
	otherKeys, err := mailReportDropKeys(ctx, neighbor)
	if err != nil || len(otherKeys) == 0 {
		t.Fatalf("the neighbor has no independent mailbox keys: %v", err)
	}
	sends := map[string]*life2SentMail{}
	for sent := range sentReports {
		sends[string(sent.row.MessageIdHash)] = sent
	}
	matched := map[*life2SentMail]bool{}
	page := life2ReadReports(ctx, t, world, settings, owner, since)
	for _, report := range page.Complaints {
		sent := sends[string(report.MessageIdHash)]
		if sent == nil {
			t.Fatal("the network saw a complaint for a message the fixture did not report")
		}
		if report.Reporter != world.dnssec.sender.Domain() || report.Domain != owner.Domain || report.Type != smtpedgeservice.SmtpComplaintTypeAbuse ||
			report.XUrRef != sent.ref || report.DkimResult != smtpedgeservice.SmtpDkimResultPass ||
			report.JoinResult != string(smtpedgeservice.SmtpConfidenceHigh) || len(report.SealedReport) == 0 {
			t.Fatal("the complaint lost its verified source, send reference or sealed copy")
		}
		arrival := time.UnixMilli(report.ArrivalTime)
		opened := false
		for _, key := range keys {
			plain, err := sidecartest.OpenSmtpSealedReportFixture(key, sidecar.Id(owner.NetworkId), arrival, report.SealedReport)
			opened = opened || err == nil && bytes.Equal(plain, sentReports[sent])
			if _, err := sidecartest.OpenSmtpSealedReportFixture(key, sidecar.Id(neighbor.NetworkId), arrival, report.SealedReport); err == nil {
				t.Fatal("the owner's report opened under the unrelated network's identity")
			}
		}
		if !opened {
			t.Fatal("the owner's report seal did not open to the fixture's exact signed report")
		}
		for _, key := range otherKeys {
			if _, err := sidecartest.OpenSmtpSealedReportFixture(key, sidecar.Id(owner.NetworkId), arrival, report.SealedReport); err == nil {
				t.Fatal("the unrelated network's mailbox key opened the report")
			}
		}
		matched[sent] = true
	}
	if len(matched) != len(sentReports) {
		t.Fatal("the network did not see each send that the reporter named")
	}
}

func life2OwnerCredential(network *mailNetwork) string {
	return "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign()
}

func life2Status(ctx context.Context, t testing.TB, world *World, network *mailNetwork) *model.SmtpStatusResult {
	t.Helper()
	var status model.SmtpStatusResult
	life2JSON(t, ctx, world, http.MethodGet, "/smtp/status", network.Owner().Bearer(), http.StatusOK, nil, &status)
	return &status
}

func life2JSON(t testing.TB, ctx context.Context, world *World, method string, path string, bearer string, wantStatus int, request any, result any) {
	t.Helper()
	status, body, err := world.T3().Api().Call(ctx, method, path, bearer, request)
	if err != nil || status != wantStatus {
		t.Fatalf("%s %s returned HTTP %d, %q, %v", method, path, status, body, err)
	}
	if result != nil {
		if err := json.Unmarshal(body, result); err != nil {
			t.Fatalf("decode %s %s: %v", method, path, err)
		}
	}
}

func life2CaseCount(ctx context.Context, networkId server.Id, domain string) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT count(*) FROM abuse_case WHERE network_id = $1 AND target = $2
		`, networkId, domain).Scan(&count))
	})
	return count
}

// The private sink receives the controller's ordinary committed off-site records.
type life2AbuseRecords struct {
	stateLock sync.Mutex
	records   []*controller.AbuseRecord
}

func (self *life2AbuseRecords) MailAbuseRecord(_ context.Context, record *controller.AbuseRecord) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.records = append(self.records, record)
	return nil
}

func (self *life2AbuseRecords) check(t testing.TB, caseId server.Id, haltId server.Id, domain string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.records) != 2 ||
		self.records[0].CaseId != caseId || self.records[0].ActionId != haltId ||
		self.records[0].Kind != model.AbuseActionKindMailHalt || self.records[0].Target != domain ||
		self.records[1].CaseId != caseId || self.records[1].Kind != model.AbuseActionKindLift || self.records[1].Target != haltId.String() {
		t.Fatalf("the private record sink did not receive the halt and its lift: %+v", self.records)
	}
}
