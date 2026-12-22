//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// LIFE-1 drives the mounted moderation routes and the real TLS edge. The
// publisher, reports, staff credentials and off-site mailbox are test-local.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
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
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	lifeReportPage       = "Dana's harmless fixture page\n"
	lifeReportPath       = "/fixture-page"
	lifeReportFlagger    = "fixture-body"
	lifeReportAddress    = "198.51.100.91"
	lifeReportQuery      = "fixture-private-query"
	lifeReportThirdParty = "witness@third-party.example"
)

// Drives a public report, a keyed report, staff review and the publisher's
// appeal. The same TLS publication answers again after the second reviewer
// lifts the action.
func TestE2eUserLife1(t *testing.T) {
	qualification := readLifeReportQualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	closing := newLife1Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		closing.join(settings)
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge, WorldBlockDns}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Sidecar = sidecart3.DefaultT3SidecarSettings()
		settings.T3.Sidecar.RemoteAddr = lifeReportAddress + ":4000"
		world := NewWorld(t, settings)
		defer world.Close()
		replica, err := world.newBlock(WorldBlockTlsedge)
		if err != nil {
			t.Fatal(err)
		}
		replica.name = "tlsedge replica"
		replica.service = ""
		replica.run = func(ctx context.Context, listeners *worldBlockListeners) error {
			return world.runTlsedgeAtSlot(ctx, listeners, 1)
		}
		world.blocks = append(world.blocks, replica)
		if err := world.Start(replica.name); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := world.StepContext(t.Context(), settings.Hosts.CaseTimeout)
		defer cancel()
		root := strings.TrimSuffix(world.HostsSettings().TlsEdgeRoot, ".")
		defer server.Testing_PushAbuseConfig(fmt.Sprintf(
			"protected_names: {roots: [%q], platform: [platform.fixture.example]}\ntrusted_flaggers: [{id: %q}]\nappeal_url: https://appeals.fixture.example/case\n",
			root, lifeReportFlagger,
		))()
		flaggerCredential, first, second := installLifeReportCredentials(t)
		flaggers, err := model.LoadAbuseFlaggerVerifier()
		if err != nil {
			t.Fatalf("load the private flagger file: %v", err)
		}
		if flaggerId, ok := flaggers.Authenticate(flaggerCredential); !ok || flaggerId != lifeReportFlagger {
			t.Fatalf("fixture flagger verification returned %q, %t", flaggerId, ok)
		}
		defer controller.InstallAbuseEffects()()
		mailbox := &lifeReportMailbox{}
		defer controller.SetAbuseRecordMailer(mailbox)()

		network, err := world.AddNetwork(ctx, "life-dana", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		owner := network.Owner()
		ownerCredential := "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign()
		const host = "page"
		tlsSettings := DefaultWorldTlsSettings()
		if err := world.VerifyNetwork(ctx, network, true, tlsSettings); err != nil {
			t.Fatal(err)
		}
		policy := worldAclPolicy(fmt.Sprintf(`{"src":["autogroup:member"],"dst":["dns:%s","sock:tls/443/%s"],"allow":["publish","listen"],"audience":"public","app_mode":"raw","expires":%q}`,
			host, host, time.Now().UTC().Add(12*time.Hour).Format(time.RFC3339)))
		policyPin, err := world.SaveAclPolicy(ctx, network, owner, policy)
		if err != nil {
			t.Fatal(err)
		}
		dns, err := owner.Sidecar().Dns()
		if err != nil {
			t.Fatal(err)
		}
		zone, err := dns.Zone(ctx)
		if err != nil || zone == nil || zone.Apex() == "" {
			t.Fatalf("Dana's zone: %+v, %v", zone, err)
		}
		serverName := worldTlsServerName(host, zone.Apex())
		if err := world.IssueTlsCertificateRow(ctx, owner, zone, tlsSettings); err != nil {
			t.Fatal(err)
		}
		if err := world.StartSockets(ctx, owner); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallApprovalGate(ctx, owner); err != nil {
			t.Fatal(err)
		}
		listener, err := world.Listen(ctx, owner, "tls/443/"+host, &sidecar.SocketListenSettings{AppMode: "raw"}, tlsSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		certificate, err := owner.Sidecar().TlsDeviceCertificate([]string{serverName})
		if err != nil {
			t.Fatal(err)
		}
		defer serveLifeReportPage(t, listener, certificate)()
		visitor := &lifeReportVisitor{world: world, settings: tlsSettings, name: serverName, leaf: certificate.Certificate[0]}
		replicaVisitor := *visitor
		replicaVisitor.edge = replica
		visitors := []*lifeReportVisitor{visitor, &replicaVisitor}
		streams := make([]*tls.Conn, 0, len(visitors))
		for _, visitor := range visitors {
			stream := visitor.awaitPage(ctx, t)
			defer stream.Close()
			streams = append(streams, stream)
		}

		const category = string(model.AbuseCategoryPhishing)
		report := &handlers.AbuseReportArgs{
			Category: category,
			Urls:     []string{"https://" + serverName + lifeReportPath + "?" + lifeReportQuery + "=" + lifeReportThirdParty},
		}
		// what the reporter wrote after his link's path is in the report he sends api, and nowhere else
		capture := closing.currentCapture()
		capture.AddSecret("reported link's query", []byte(lifeReportQuery))
		capture.AddSecret("reported link's third party", []byte(lifeReportThirdParty))
		if err := capture.ExpectCredential("reported link's ", sidecartest.PrivacyClassHandler, "api request body"); err != nil {
			t.Fatal(err)
		}
		life1PlantPage(world)
		publicAnswer := lifeReportPost(t, ctx, world, report, "")
		var joined controller.AbuseStaffJoinResult
		lifeReportStaffCall(t, ctx, world, first, http.StatusOK, map[string]any{
			"kind": "lookup_join", "join_kind": "host", "join_key": serverName,
		}, &joined)
		if len(joined.Cases) != 1 || joined.Cases[0].NetworkId == nil || *joined.Cases[0].NetworkId != network.NetworkId ||
			joined.Cases[0].ReporterClass != string(model.AbuseReporterClassPublic) {
			t.Fatalf("public report's joined case: %+v", joined.Cases)
		}
		caseId := joined.Cases[0].CaseId
		if actions := model.GetAbuseCaseActions(ctx, caseId); len(actions) != 0 {
			t.Fatalf("public report caused %d actions before review", len(actions))
		}
		for index, stream := range streams {
			if err := stream.SetDeadline(time.Now().Add(tlsSettings.VisitTimeout)); err != nil {
				t.Fatal(err)
			}
			if err := readLifeReportPage(stream, serverName); err != nil {
				t.Fatalf("the ordinary report interrupted an established visitor at edge %d: %v", index, err)
			}
			if err := stream.SetDeadline(time.Time{}); err != nil {
				t.Fatal(err)
			}
		}

		// The header-only report lets staff confirm the mounted API recognized the key
		// without asking the policy to kill a host or changing the page's existing case.
		mailDomain := strings.TrimSuffix(zone.Apex(), ".")
		lifeReportPost(t, ctx, world, &handlers.AbuseReportArgs{
			Category:     category,
			HeaderBlocks: []string{"From: Dana <publisher@" + mailDomain + ">\r\nSubject: fixture\r\n\r\n"},
		}, flaggerCredential)
		var keyed controller.AbuseStaffJoinResult
		lifeReportStaffCall(t, ctx, world, first, http.StatusOK, map[string]any{
			"kind": "lookup_join", "join_kind": "headers", "join_key": mailDomain,
		}, &keyed)
		if want := string(model.AbuseFlaggerReporterClass(lifeReportFlagger)); len(keyed.Cases) != 1 ||
			keyed.Cases[0].ReporterClass != want || len(model.GetAbuseCaseActions(ctx, keyed.Cases[0].CaseId)) != 0 {
			t.Fatalf("mounted intake did not recognize the keyed header-only report: %+v", keyed.Cases)
		}

		killStart := time.Now()
		flaggedAnswer := lifeReportPost(t, ctx, world, report, flaggerCredential)
		actions := model.GetAbuseCaseActions(ctx, caseId)
		if len(actions) != 1 || actions[0].Kind != model.AbuseActionKindHostKill ||
			!actions[0].ByMachine || actions[0].AppliedTime == nil {
			var file controller.AbuseStaffCaseFileResult
			lifeReportStaffCall(t, ctx, world, first, http.StatusOK, map[string]any{"kind": "lookup_case", "case_id": caseId}, &file)
			encoded, encodeErr := json.Marshal(file.Actions)
			t.Fatalf("trusted report did not apply one host kill: case %+v, actions %s, encode %v", file.Case, encoded, encodeErr)
		}
		actionId := actions[0].ActionId
		checkPublishingPolicy := func(checkpoint string, appealId server.Id) {
			qualification.checkPolicy(t, ctx, world, owner, policyPin, []byte(policy), checkpoint,
				ownerCredential, caseId, actionId, appealId)
		}
		kills, err := world.T3().Host().Redis.HashGetAll(ctx, sidecar.TlsKillKey(sidecar.Id(network.NetworkId)))
		if err != nil || len(kills[host]) == 0 {
			t.Fatalf("no TLS kill reached the edge's Redis after the applied action: %v", err)
		}
		// §13.9 measures refusal and open-session resets within five seconds of the kill.
		killDeadline := killStart.Add(5 * time.Second)
		killCtx, stopKill := context.WithDeadline(ctx, killDeadline)
		defer stopKill()
		for index, stream := range streams {
			if err := stream.SetReadDeadline(killDeadline); err != nil {
				t.Fatal(err)
			}
			var nextByte [1]byte
			if _, err := stream.Read(nextByte[:]); err == nil {
				t.Fatalf("the killed TLS stream delivered another byte at edge %d", index)
			} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				t.Fatalf("the TLS stream survived the kill past its bound at edge %d: %v", index, err)
			}
		}
		for index, visitor := range visitors {
			refused, err := visitor.dial(killCtx)
			if refused != nil {
				refused.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "unrecognized name") {
				t.Fatalf("the killed hostname did not get the ordinary TLS name refusal at edge %d: %v", index, err)
			}
		}
		stopKill()
		elapsed := time.Since(killStart)
		if 5*time.Second < elapsed {
			t.Fatalf("both edges reported the kill after %s", elapsed)
		}
		t.Logf("both TLS edges closed established sessions and refused new ones in %s", elapsed)
		checkLifeReportOwnership(t, ctx, zone, network.NetworkId)
		var file controller.AbuseStaffCaseFileResult
		lifeReportStaffCall(t, ctx, world, first, http.StatusOK, map[string]any{"kind": "lookup_case", "case_id": caseId}, &file)
		if file.Case == nil || file.Case.Target != serverName || file.Case.JoinKey != serverName || file.Case.ReviewDueTimeMs == 0 ||
			len(file.Actions) != 1 || file.Actions[0].Kind != string(model.AbuseActionKindHostKill) ||
			!file.Actions[0].ByMachine || file.Actions[0].ReviewState != string(model.AbuseReviewStatePending) ||
			file.Actions[0].AppliedTime == 0 {
			t.Fatalf("trusted report's case and effect: case %+v, actions %d", file.Case, len(file.Actions))
		}
		if file.Case.ReporterClass != string(model.AbuseReporterClassPublic) ||
			file.Actions[0].ActionId != actionId || file.Actions[0].FlaggerId != lifeReportFlagger {
			t.Errorf("staff read opening class %q and action %s by %q", file.Case.ReporterClass, file.Actions[0].ActionId, file.Actions[0].FlaggerId)
		}
		checkLifeReportNotice(t, ctx, network.NetworkId, caseId, serverName, 1)
		checkLifeReportPrivacy(t, ctx, caseId)
		lifeReportStaffCall(t, ctx, world, ownerCredential, http.StatusForbidden, map[string]any{
			"kind": "lookup_case", "case_id": caseId,
		}, nil)
		checkPublishingPolicy(lifeReportAfterKill, server.Id{})
		lifeReportStaffCall(t, ctx, world, first, http.StatusOK, map[string]any{
			"kind": "review", "case_id": caseId, "action_id": actionId, "decision": "uphold", "reason": "The fixture report needs a second review.",
		}, nil)
		review := model.GetAbuseAction(ctx, actionId)
		if review == nil || review.ReviewerId == nil || review.ReviewTime == nil ||
			review.ReviewState != model.AbuseReviewStateUpheld || review.ReviewTime.UnixMilli() > file.Case.ReviewDueTimeMs {
			t.Fatalf("the first review missed the action or its clock: %+v", review)
		}

		var appeal model.AbuseAppealResult
		lifeReportJson(t, ctx, world, http.MethodPost, "/abuse/appeal", ownerCredential, http.StatusOK,
			&model.AbuseAppealArgs{CaseId: caseId, Reason: "The page is Dana's harmless fixture publication."}, &appeal)
		if appeal.CaseId != caseId || appeal.State != model.AbuseAppealStatePending {
			t.Fatalf("Dana's filed appeal: %+v", appeal)
		}
		checkPublishingPolicy(lifeReportPendingAppeal, appeal.AppealId)
		const liftReason = "The publication belongs to Dana and is harmless."
		decision := map[string]any{"kind": "decide_appeal", "appeal_id": appeal.AppealId, "decision": "granted", "reason": liftReason}
		lifeReportStaffCall(t, ctx, world, first, http.StatusConflict, decision, nil)
		lifeReportStaffCall(t, ctx, world, second, http.StatusOK, decision, nil)
		for _, visitor := range visitors {
			restored := visitor.awaitPage(ctx, t)
			restored.Close()
		}
		checkLifeReportOwnership(t, ctx, zone, network.NetworkId)
		checkLifeReportNotice(t, ctx, network.NetworkId, caseId, serverName, 2)
		var cases model.AbuseNetworkCasesResult
		ownerAnswer := lifeReportJson(t, ctx, world, http.MethodGet, "/abuse/cases", ownerCredential, http.StatusOK, nil, &cases)
		if len(cases.Cases) != 1 || cases.Cases[0].CaseId != caseId || cases.Cases[0].State != model.AbuseCaseStateClosed ||
			cases.Cases[0].Appeal == nil || cases.Cases[0].Appeal.State != model.AbuseAppealStateGranted ||
			cases.Cases[0].Appeal.DecisionReason != liftReason || len(cases.Cases[0].Actions) != 1 ||
			cases.Cases[0].Actions[0].ReviewState != model.AbuseReviewStateLiftedWrong {
			t.Fatalf("Dana's decided case: %+v", cases.Cases)
		}
		if bytes.Contains(ownerAnswer, []byte(lifeReportFlagger)) || bytes.Contains(ownerAnswer, []byte(`"flagger_id"`)) {
			t.Fatal("the owner's case exposed staff-only flagger attribution")
		}
		mailbox.check(t, caseId, actionId, serverName)
		checkLifeReportPrivacy(t, ctx, caseId)
		checkPublishingPolicy(lifeReportAfterLift, appeal.AppealId)

		unknownHost := "unallocated." + root
		unknownAnswer := lifeReportPost(t, ctx, world, &handlers.AbuseReportArgs{
			Category: category,
			Urls:     []string{"https://" + unknownHost + lifeReportPath},
		}, "")
		if !bytes.Equal(publicAnswer, unknownAnswer) || !bytes.Equal(publicAnswer, flaggedAnswer) {
			t.Fatalf("the mounted intake distinguished reports: %q, %q, %q", publicAnswer, flaggedAnswer, unknownAnswer)
		}
		var unjoined controller.AbuseStaffJoinResult
		lifeReportStaffCall(t, ctx, world, second, http.StatusOK, map[string]any{
			"kind": "lookup_join", "join_kind": "host", "join_key": unknownHost,
		}, &unjoined)
		if len(unjoined.Cases) != 0 {
			t.Fatalf("the unallocated name left %d cases", len(unjoined.Cases))
		}
		closing.finish(ctx, t)
		if qualification != nil {
			qualification.finish(t, world)
		}
	})
}

const (
	lifeReportAfterKill     = "after the trusted host kill"
	lifeReportPendingAppeal = "while Dana's appeal was pending"
	lifeReportAfterLift     = "after restoration at both TLS edges"
)

// Tracks the one extra outage selected by a full seed and the original journey's completion.
type lifeReportQualification struct {
	seed       string
	checkpoint lifeReportCheckpoint
	chaos      bool
	faults     int
	completed  bool
}

// The original owner-visible action, review, and appeal expected at a cut.
type lifeReportCheckpoint struct {
	name        string
	caseState   model.AbuseCaseState
	reviewState model.AbuseReviewState
	appealState model.AbuseAppealState
}

// A direct replay can run the original case without a scheduled cadence.
func readLifeReportQualification(t testing.TB) *lifeReportQualification {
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
		t.Fatal("LIFE-1 scheduling requires the hosted stack, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]lifeReportCheckpoint{
		{name: lifeReportAfterKill, caseState: model.AbuseCaseStateOpen, reviewState: model.AbuseReviewStatePending},
		{name: lifeReportPendingAppeal, caseState: model.AbuseCaseStateOpen, reviewState: model.AbuseReviewStateUpheld, appealState: model.AbuseAppealStatePending},
		{name: lifeReportAfterLift, caseState: model.AbuseCaseStateClosed, reviewState: model.AbuseReviewStateLiftedWrong, appealState: model.AbuseAppealStateGranted},
	}
	return &lifeReportQualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// Dana reads the same signed publishing ACL through the owned EVS origin on
// both sides of its outage. The authenticated case view stays available.
func (self *lifeReportQualification) checkPolicy(t testing.TB, ctx context.Context, world *World, owner *sidecart3.T3Device,
	policyPin *bridge.AuthPin, policy []byte, checkpoint string, ownerCredential string,
	caseId server.Id, actionId server.Id, appealId server.Id,
) {
	t.Helper()
	if self == nil || !self.chaos || self.checkpoint.name != checkpoint {
		return
	}
	evs := world.Block(WorldBlockEvs)
	if self.faults != 0 || evs == nil || evs.RunCount() != 1 {
		t.Fatal("LIFE-1 requires the original private EVS run before the selected outage")
	}
	follower := owner.Follower()
	if !owner.Sidecar().Admitted() || follower == nil || policyPin.GetVersion() == 0 {
		t.Fatal("LIFE-1 requires Dana's admitted device and the verified publishing authority")
	}
	state := follower.VerifiedState()
	if state == nil {
		t.Fatal("Dana's authorized device has no verified publishing state")
	}
	signedState, err := state.StateAt(policyPin)
	if err != nil || signedState == nil || signedState.Base().GetConfigVersion() == 0 || len(signedState.Base().GetConfigHeadSha256()) != sha256.Size {
		t.Fatalf("Dana's authorized device did not verify the signed publishing base: %v", err)
	}
	base := signedState.Base()
	repoId, err := sidecar.IdFromBytes(signedState.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatalf("open the config repo named by Dana's verified genesis: %v", err)
	}
	client, err := owner.EvsClient()
	if err != nil {
		t.Fatalf("open Dana's enrolled EVS client: %v", err)
	}
	repo := client.Repo(repoId)
	read := func() (*sidecar.ConfigHead, uint64, [sha256.Size]byte, error) {
		// A fresh reader opens the file through EVS with an empty replay and head cache.
		reader, err := sidecar.NewEvsConfigHeadReader(&sidecar.EvsConfigHeadReaderArgs{Repo: repo})
		if err != nil {
			return nil, 0, [sha256.Size]byte{}, err
		}
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return reader.CurrentConfigHead(window)
	}
	readPolicy := func() []byte {
		t.Helper()
		head, version, chain, err := read()
		if err != nil || head == nil || version != base.GetConfigVersion() || !bytes.Equal(chain[:], base.GetConfigHeadSha256()) {
			t.Fatalf("Dana did not read the exact signed configuration %s: %v", checkpoint, err)
		}
		actual, err := head.ReadFile(sidecar.ConfigHeadPolicyPath)
		if err != nil {
			t.Fatalf("Dana could not open the signed publishing ACL %s: %v", checkpoint, err)
		}
		return actual
	}
	readCase := func() []byte {
		t.Helper()
		var cases model.AbuseNetworkCasesResult
		body := lifeReportJson(t, ctx, world, http.MethodGet, "/abuse/cases", ownerCredential, http.StatusOK, nil, &cases)
		if len(cases.Cases) != 1 || cases.Cases[0] == nil {
			t.Fatalf("Dana's case was unavailable %s", checkpoint)
		}
		currentCase := cases.Cases[0]
		if currentCase.CaseId != caseId || currentCase.State != self.checkpoint.caseState || len(currentCase.Actions) != 1 ||
			currentCase.Actions[0] == nil || currentCase.Actions[0].ActionId != actionId ||
			currentCase.Actions[0].ReviewState != self.checkpoint.reviewState {
			t.Fatalf("Dana did not see the original case and action in their expected state %s", checkpoint)
		}
		if self.checkpoint.appealState == "" {
			if currentCase.Appeal != nil {
				t.Fatalf("Dana saw an appeal before filing it %s", checkpoint)
			}
		} else if currentCase.Appeal == nil || currentCase.Appeal.AppealId != appealId || currentCase.Appeal.State != self.checkpoint.appealState {
			t.Fatalf("Dana did not see the original appeal in its expected state %s", checkpoint)
		}
		return body
	}
	originalPolicy := readPolicy()
	if !bytes.Equal(originalPolicy, policy) {
		t.Fatalf("Dana read different signed ACL bytes from the policy she published %s", checkpoint)
	}
	ownerCase := readCase()
	t.Logf("LIFE-1 %s verified the original signed publishing ACL at config version %d", checkpoint, base.GetConfigVersion())
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the owned EVS block %s: %v", checkpoint, err)
	}
	head, version, chain, err := read()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if head != nil || version != 0 || chain != ([sha256.Size]byte{}) || !ok ||
		unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("Dana's signed policy read did not see a retryable EVS 503 without a configuration %s: %v", checkpoint, err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != 1 {
		t.Fatal("the original EVS run changed before Dana observed its outage")
	}
	if !bytes.Equal(readCase(), ownerCase) {
		t.Fatalf("Dana's authenticated case view changed while EVS was stopped %s", checkpoint)
	}
	t.Logf("LIFE-1 %s observed retryable EVS HTTP 503 and the same authenticated case view", checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the owned EVS block on its existing stores %s: %v", checkpoint, err)
	}
	if !bytes.Equal(readPolicy(), originalPolicy) {
		t.Fatalf("Dana's signed publishing ACL bytes changed after EVS restarted %s", checkpoint)
	}
	if evs.RunCount() != 2 || !bytes.Equal(readCase(), ownerCase) {
		t.Fatalf("LIFE-1 expected one EVS restart and the same authenticated case view %s", checkpoint)
	}
	self.faults++
	t.Logf("LIFE-1 %s recovered the original signed publishing ACL at config version %d", checkpoint, base.GetConfigVersion())
}

// Counts block starts after both edges, the appeal, and the indistinguishable report receipts have been checked.
func (self *lifeReportQualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if self.faults != wantFaults {
		t.Fatalf("LIFE-1 verified %d additional EVS outages, want %d", self.faults, wantFaults)
	}
	for _, block := range world.blocks {
		wantRuns := 1
		if block.Name() == WorldBlockEvs {
			wantRuns += wantFaults
		}
		if runs := block.RunCount(); block.currentRun() == nil || runs != wantRuns {
			t.Fatalf("LIFE-1 %s started %d times, want %d and a running block", block.Name(), runs, wantRuns)
		}
	}
	self.completed = true
	t.Log("LIFE-1 completed the two-edge cutoff, owner notice and appeal, original certificate and listener restoration, and action records")
}

// Reports one stock witness after the original test and its fixture cleanup succeed.
func (self *lifeReportQualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("LIFE-1 did not complete its hosted stock journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"LIFE-1","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}

// The publisher's own HTTPS origin. Its listener and certificate live across the case.
func serveLifeReportPage(t testing.TB, listener *sidecar.SocketListener, certificate *tls.Certificate) func() {
	t.Helper()
	handler := http.NewServeMux()
	handler.HandleFunc("GET "+lifeReportPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, lifeReportPage)
	})
	origin := &http.Server{Handler: handler}
	done := make(chan error, 1)
	go func() {
		done <- origin.Serve(tls.NewListener(listener, &tls.Config{
			Certificates: []tls.Certificate{*certificate},
			MinVersion:   tls.VersionTLS12,
		}))
	}()
	return func() {
		origin.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the publisher's origin stopped: %v", err)
		}
	}
}

type lifeReportVisitor struct {
	world    *World
	edge     *worldBlock
	settings *WorldTlsSettings
	name     string
	leaf     []byte
}

// Dial the private load balancer and verify the original publisher's exact leaf.
func (self *lifeReportVisitor) dial(ctx context.Context) (*tls.Conn, error) {
	destination := netip.AddrPortFrom(self.world.settings.LbAddress, worldTlsPort)
	var raw net.Conn
	var err error
	if self.edge == nil {
		raw, err = self.world.DialLb(ctx, self.settings.VisitorAddress, destination)
	} else {
		raw, err = dialWorldLbTarget(ctx, self.settings.VisitorAddress, destination, self.edge.DirectAddress(worldTlsPort))
	}
	if err != nil {
		return nil, err
	}
	stream := tls.Client(raw, &tls.Config{
		ServerName:         self.name,
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) != 1 || !bytes.Equal(state.PeerCertificates[0].Raw, self.leaf) {
				return errors.New("the publisher's exact TLS leaf did not return")
			}
			return nil
		},
	})
	if err := stream.HandshakeContext(ctx); err != nil {
		stream.Close()
		return nil, err
	}
	return stream, nil
}

func readLifeReportPage(stream *tls.Conn, name string) error {
	if _, err := fmt.Fprintf(stream, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", lifeReportPath, name); err != nil {
		return err
	}
	response, err := http.ReadResponse(bufio.NewReader(stream), &http.Request{Method: http.MethodGet})
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK || string(body) != lifeReportPage || response.Close {
		return fmt.Errorf("fixture page returned HTTP %d, body %q, close %t", response.StatusCode, body, response.Close)
	}
	return nil
}

// Wait for the registered listener to answer through the real edge.
func (self *lifeReportVisitor) awaitPage(ctx context.Context, t testing.TB) *tls.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.settings.Timeout)
	defer cancel()
	for {
		attempt, stop := context.WithTimeout(ctx, self.settings.VisitTimeout)
		stream, err := self.dial(attempt)
		if err == nil {
			deadline, _ := attempt.Deadline()
			stream.SetDeadline(deadline)
			err = readLifeReportPage(stream, self.name)
			if err == nil {
				stream.SetDeadline(time.Time{})
				stop()
				return stream
			}
			stream.Close()
		}
		stop()
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s through tlsedge: %v (%v)", self.name, err, ctx.Err())
		case <-time.After(self.settings.RetryInterval):
		}
	}
}

// The actual staff verifier reads these digests from its local vault resource.
func installLifeReportCredentials(t testing.TB) (string, string, string) {
	t.Helper()
	credential := func() (string, [sha256.Size]byte) {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		key := base64.RawURLEncoding.EncodeToString(raw)
		return key, sha256.Sum256([]byte(key))
	}
	flagger, flaggerDigest := credential()
	first, firstDigest := credential()
	second, secondDigest := credential()
	expires := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	staffFile := []byte("staff:\n")
	for _, digest := range [][sha256.Size]byte{firstDigest, secondDigest} {
		staffFile = fmt.Appendf(staffFile, "  - reviewer_id: %s\n    sha256: %x\n    roles: [reviewer]\n    expires: %s\n", server.NewId(), digest, expires)
	}
	t.Cleanup(server.Vault.PushSimpleResource(controller.AbuseStaffFileName, staffFile))
	t.Cleanup(server.Vault.PushSimpleResource(model.AbuseFlaggerFileName, fmt.Appendf(nil,
		"flaggers:\n  - id: %s\n    sha256: %x\n", lifeReportFlagger, flaggerDigest)))
	return flagger, "Bearer " + first, "Bearer " + second
}

func lifeReportPost(t testing.TB, ctx context.Context, world *World, report *handlers.AbuseReportArgs, flagger string) []byte {
	t.Helper()
	body, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, world.apiOrigin()+"/abuse/report", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	if flagger != "" {
		request.Header.Set(model.AbuseFlaggerKeyHeader, flagger)
	}
	response, err := world.apiClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	var received handlers.AbuseReportResult
	if err != nil || response.StatusCode != http.StatusOK || json.Unmarshal(answer, &received) != nil || !received.Received {
		t.Fatalf("report receipt: HTTP %d, %q, %v", response.StatusCode, answer, err)
	}
	return answer
}

func lifeReportJson(t testing.TB, ctx context.Context, world *World, method string, path string, bearer string, wantStatus int, request any, result any) []byte {
	t.Helper()
	status, body, err := world.t3.Api().Call(ctx, method, path, bearer, request)
	if err != nil || status != wantStatus {
		t.Fatalf("%s %s returned HTTP %d, %q, %v", method, path, status, body, err)
	}
	if result != nil {
		if err := json.Unmarshal(body, result); err != nil {
			t.Fatalf("decode %s %s: %v", method, path, err)
		}
	}
	return body
}

func lifeReportStaffCall(t testing.TB, ctx context.Context, world *World, bearer string, wantStatus int, request map[string]any, result any) {
	t.Helper()
	var envelope struct {
		Result json.RawMessage `json:"result"`
	}
	var answer any
	if result != nil {
		answer = &envelope
	}
	lifeReportJson(t, ctx, world, http.MethodPost, "/abuse/action", bearer, wantStatus, request, answer)
	if result != nil {
		if err := json.Unmarshal(envelope.Result, result); err != nil {
			t.Fatalf("decode staff result: %v", err)
		}
	}
}

func checkLifeReportOwnership(t testing.TB, ctx context.Context, zone *sidecar.DnsZone, expected server.Id) {
	t.Helper()
	networkId, _, err := model.ResolveNetworkLabel(ctx, strings.TrimSuffix(zone.Root, "."), zone.Label, false)
	if err != nil || networkId != expected {
		t.Fatalf("Dana's label resolved to %s: %v", networkId, err)
	}
}

func checkLifeReportNotice(t testing.TB, ctx context.Context, networkId server.Id, caseId server.Id, host string, count int) {
	t.Helper()
	var notices []*controller.AbuseActionNoticeTemplate
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT template_json::text FROM account_message_outbox
			WHERE network_id = $1 AND template_name = 'abuse_action_notice'
			ORDER BY create_time, message_id
		`, networkId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var raw string
				server.Raise(rows.Scan(&raw))
				var notice controller.AbuseActionNoticeTemplate
				server.Raise(json.Unmarshal([]byte(raw), &notice))
				notices = append(notices, &notice)
			}
		})
	})
	if len(notices) != count || notices[0].CaseId != caseId.String() || notices[0].Target != host ||
		notices[0].Category != string(model.AbuseCategoryPhishing) || notices[0].AppealUrl == "" ||
		(count == 2 && (!notices[1].Lift() || notices[1].CaseId != caseId.String() || notices[1].Target != host)) {
		t.Fatalf("Dana's action and appeal notices: %+v", notices)
	}
}

func checkLifeReportPrivacy(t testing.TB, ctx context.Context, caseId server.Id) {
	t.Helper()
	var stored string
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT row_to_json(c)::text FROM abuse_case c WHERE c.case_id = $1
		`, caseId).Scan(&stored))
	})
	for _, excluded := range []string{lifeReportAddress, lifeReportPath, lifeReportQuery, lifeReportThirdParty} {
		if strings.Contains(stored, excluded) {
			t.Fatalf("the case kept excluded report input %q", excluded)
		}
	}
}

// The off-site record sink. The application still commits and submits its
// production action records, and the fixture never contacts an email provider.
type lifeReportMailbox struct {
	stateLock sync.Mutex
	records   []*controller.AbuseRecord
}

func (self *lifeReportMailbox) MailAbuseRecord(_ context.Context, record *controller.AbuseRecord) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.records = append(self.records, record)
	return nil
}

func (self *lifeReportMailbox) check(t testing.TB, caseId server.Id, killId server.Id, host string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.records) != 2 ||
		self.records[0].CaseId != caseId || self.records[0].ActionId != killId ||
		self.records[0].Kind != model.AbuseActionKindHostKill || self.records[0].Target != host ||
		self.records[1].CaseId != caseId || self.records[1].Kind != model.AbuseActionKindLift || self.records[1].Target != killId.String() {
		t.Fatalf("off-site action records: %+v", self.records)
	}
}
