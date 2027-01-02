//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// REC-2's hosted mail approval through an installed harness, an SDK phone
// and a single signed entry in the member's SMTP outbox.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	sidecarmcp "github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

func TestE2eUserRec2(t *testing.T) {
	runUserRec2(t, newUserVariantRun(t, "REC-2", userVariantHosted, userVariantStore, userVariantIsland))
}

// Dana's approved draft survives a relay crash after the effect, before its reply. Her run is tainted by mail that
// really came from outside, which her own `ur` cannot take within REC-2's five minutes.
func TestE2eUserRec2HostedRelayCrash(t *testing.T) {
	stock := readUserRecordApprovalStock(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	testUserRecordApproval(t, true, stock)
}

// Dana approves the original draft on her phone and declines the changed draft, whose answer cannot leave her phone at
// once.
func TestE2eUserRec2HostedMailApproval(t *testing.T) {
	stock := readUserRecordApprovalStock(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	testUserRecordApproval(t, false, stock)
}

type userRecordApprovalCheckpoint string

const (
	userRecordApprovalAfterWake   userRecordApprovalCheckpoint = "after-wake"
	userRecordApprovalAfterDenial userRecordApprovalCheckpoint = "after-denial"
	userRecordApprovalAfterSend   userRecordApprovalCheckpoint = "after-send-replay"
)

type userRecordApprovalStockRun struct {
	seed        string
	checkpoint  userRecordApprovalCheckpoint
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

func readUserRecordApprovalStock(t testing.TB) *userRecordApprovalStockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	mode, modeSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !modeSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || os.Getenv("SIDECAR_E2E_VARIANT") != "hosted" ||
		(mode != "0" && mode != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("REC-2 scheduling requires the hosted stack variant, a canonical decimal seed, and an explicit chaos mode")
	}
	stock := &userRecordApprovalStockRun{seed: seedText}
	if mode == "1" {
		checkpoints := [...]userRecordApprovalCheckpoint{
			userRecordApprovalAfterWake, userRecordApprovalAfterDenial, userRecordApprovalAfterSend,
		}
		stock.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
	}
	return stock
}

func (stock *userRecordApprovalStockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	chaos := stock.checkpoint != ""
	wantCuts := 0
	if chaos {
		wantCuts = 1
	}
	if storeFaults := stock.storeFaults.Load(); !stock.completed || stock.cuts != wantCuts || storeFaults != 0 {
		t.Fatalf("REC-2 completed=%t, verified %d EVS outages (want %d), and observed %d store fault plans",
			stock.completed, stock.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"REC-2","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		stock.seed, chaos, stock.cuts)
}

// The enrolled phone witnesses the private EVS outage and verifies the same
// signed request entry again after the host reopens its original stores.
func (stock *userRecordApprovalStockRun) checkRequest(ctx context.Context, t testing.TB, world *World, repo *sidecar.EvsRepo,
	checkpoint userRecordApprovalCheckpoint, reader *sidecar.RecordReader, writerId sidecar.Id, request *sidecar.StoredApprovalRequest) {
	t.Helper()
	if stock == nil || stock.checkpoint != checkpoint {
		return
	}
	entries, _ := reader.EntriesOfKinds(repo.RepoId(), 0, sidecar.RecordKindApproval)
	index := slices.IndexFunc(entries, func(entry *sidecar.RecordReadEntry) bool {
		return bytes.Equal(entry.Body, request.Bytes)
	})
	if index < 0 {
		t.Fatal("Dana's phone did not hold the verified request entry selected for the EVS outage")
	}
	entry := entries[index]
	if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.SignedBytes) == 0 || len(entry.Copies) != 1 ||
		entry.Copies[0].StreamSidecarId != writerId || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writerId.Bytes()) {
		t.Fatal("Dana's phone did not hold the original request in the laptop's signed stream")
	}
	source := entry.Copies[0]
	header := &bridge.Signed{}
	if err := proto.Unmarshal(entry.SignedBytes, header); err != nil {
		t.Fatalf("open the request's verified signed header: %v", err)
	}
	args := &sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(writerId), Path: source.Path, Fresh: true}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadHead(window, args, &body)
		return info, body.Bytes(), err
	}
	checkSigned := func(info *sidecar.EvsFileInfo, body []byte, err error) {
		t.Helper()
		if err != nil || info == nil || info.Path != source.Path || info.CommitVersion != source.Version ||
			info.RefId == (sidecar.Id{}) || info.PushId == (sidecar.Id{}) || info.SignerSidecarId != writerId {
			t.Fatalf("Dana's phone did not verify the request's original EVS commit at %s: %v", checkpoint, err)
		}
		record := &protocol.RecordEntry{}
		if err := proto.Unmarshal(body, record); err != nil || !proto.Equal(record.GetHeader(), header) {
			t.Fatalf("Dana's phone opened a different signed request header at %s: %v", checkpoint, err)
		}
	}
	beforeInfo, before, err := read()
	checkSigned(beforeInfo, before, err)
	block := world.Block(WorldBlockEvs)
	run := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the approval request's hosted EVS block: %v", err)
	}
	info, body, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("Dana's phone did not see a retryable EVS 503 with zero bytes at %s: %v", checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != run {
		t.Fatalf("EVS did not stay stopped through the phone read at %s", checkpoint)
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the approval request's hosted EVS block: %v", err)
	}
	if block.RunCount() != run+1 {
		t.Fatal("the hosted EVS block did not start exactly once")
	}
	afterInfo, after, err := read()
	checkSigned(afterInfo, after, err)
	if afterInfo.RefId != beforeInfo.RefId || afterInfo.Version != beforeInfo.Version ||
		afterInfo.PushId != beforeInfo.PushId || !bytes.Equal(before, after) {
		t.Fatalf("Dana's phone read a changed signed request after EVS recovered at %s", checkpoint)
	}
	stock.cuts++
	t.Logf("REC-2 observed EVS 503 with zero bytes at %s and the phone verified the original signed approval request after restart", checkpoint)
}

// Exercises the hosted approval and outbox, with a crash cut in the exact scenario.
func testUserRecordApproval(t *testing.T, crashAfterEffect bool, stock *userRecordApprovalStockRun) {
	t.Helper()
	requireUserSdkFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "REC-2", nil)
	executable := ""
	if crashAfterEffect {
		executable = os.Getenv("UR_START3_CLI")
	}
	if executable == "" {
		executable = buildUserGatewayUr(t)
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("the fixture requires an absolute path to its ur CLI")
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil || filepath.Base(executable) != "ur" {
		t.Fatalf("locate the fixture's ur CLI: %v", err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
		})
		defer world.Close()
		defer space.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				stock.storeFaults.Add(1)
			})
		}
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		capture := world.T3().Net().Capture()
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world, capture, authorization)
		// the key a listener's tickets are admitted by, which the socket service keeps in that listener's lease and gives
		// it (DESIGN D-SOCK-23)
		for _, view := range []*sidecartest.PrivacyCapture{capture, authorization} {
			if err := view.ExpectCredential("socket_ticket_lease_key", sidecartest.PrivacyClassRedis, "redis {sg_"); err != nil {
				t.Fatal(err)
			}
		}
		canary := func(label string) string {
			value := capture.CanaryText(label)
			authorization.Forbid(label, []byte(value))
			return value
		}

		mailSettings := defaultWorldSmokeMailSettings()
		network, err := world.AddNetwork(ctx, "dana", 2, nil)
		if err != nil {
			world.FailProgress(t, "enroll Dana's mail devices", err, nil)
		}
		laptop, receiver := network.Owner(), network.Clients[1]
		if err := worldAgeNetwork(ctx, network.NetworkId, mailSettings.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, nil); err != nil {
			t.Fatal(err)
		}
		policy := `{"evidenceDefault":["device"],"grants":[` + strings.Join(mailSettings.AclGrants, ",") + `]}`
		if _, err := world.SaveAclPolicy(ctx, network, laptop, policy); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallApprovalGate(ctx, receiver); err != nil {
			t.Fatal(err)
		}
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		vault, err := createWorldMemberVault(ctx, network)
		if err != nil {
			world.FailProgress(t, "register Dana's vault", err, nil)
		}
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		writer, err := laptop.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.BindMemberReplica(laptop.Follower().Client(), laptop.Sidecar().EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		gate, err := world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}
		ownerMail, err := world.StartMail(ctx, laptop, false, mailSettings.Mail)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, laptop, ownerMail, mailSettings.Mail); err != nil {
			t.Fatal(err)
		}
		if err := worldAgeMailEnable(ctx, network.NetworkId, mailSettings.SenderMailAge); err != nil {
			t.Fatal(err)
		}
		from := userRecordApprovalAlias(ctx, t, ownerMail, writer, gate, phone.app)
		if _, err := writer.ApprovalNotices().Pass(ctx); err != nil {
			t.Fatalf("send the sending-address notice before the phone registers for wakes: %v", err)
		}
		mailbox, err := ownerMail.SmtpMailbox()
		if err != nil {
			t.Fatal(err)
		}
		const inboundSubject = "Stage times from the theater"
		inboundText := "The theater moved the rehearsal to seven. " + canary("incoming outside mail")
		userRecordApprovalDeliver(ctx, t, world, laptop, receiver, ownerMail, from, inboundSubject, inboundText, mailSettings.Mail)

		harness := newUserRecordHarness(ctx, t, executable, t.TempDir(), git, laptop)
		// ur holds each hook to its own bound and says when the daemon missed it, which fails the hook here; how fast this
		// host starts ur is REC-1's to time
		harness.startAllowance = userRecordHarnessStart
		harness.install(ctx, t)
		const sessionId = "dana-outside-mail"
		harness.writeTranscript(t, sessionId, "I found the rehearsal change in your mail.")
		harness.hook(ctx, t, sessionId, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
		harness.hook(ctx, t, sessionId, "UserPromptSubmit", map[string]any{"prompt": "Read the theater's message and ask the stage manager to confirm the new time."})
		runId := harness.run(ctx, t, sessionId).RunId
		if harness.runs.Tainted(runId) {
			t.Fatal("Dana's installed harness started with a tainted run")
		}
		session, relay := openUserRecordApprovalRelay(ctx, t, harness)
		defer session.Close()
		closing.Screens().Showed("laptop", "mail", userRecordApprovalReadMail(ctx, t, session, inboundSubject, inboundText))
		closing.Screens().Says("laptop", "mail", inboundText)
		if !slices.Contains(harness.runs.TaintReasons(runId), sidecar.RunTaintUntrustedData) {
			t.Fatal("outside mail did not taint the installed harness run")
		}

		phoneId := phone.app.Core().Identity().SidecarId
		wake := startUserRecordApprovalWake(ctx, t, world, phone.app, vault)
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("put Dana's app away after leasing its approval notices: %v", err)
		}
		barriers := world.T3().Net().Barriers()
		const noticeBarrier = "approval.notice.before"
		if err := barriers.Arm(noticeBarrier, "", 0); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = barriers.Release(noticeBarrier) }()
		recipient := "stage-" + canary("outgoing mail recipient")[:24] + "@sender.example"
		capture.Forbid("the outgoing recipient", []byte(recipient))
		authorization.Forbid("the outgoing recipient", []byte(recipient))
		draft := userRecordApprovalDraft{From: from, To: []string{recipient}, Subject: "Confirm the rehearsal time", Text: "Can you confirm seven? " + canary("original mail body")}
		approvedId := userRecordApprovalAsk(ctx, t, session, draft)
		if duplicate := userRecordApprovalAsk(ctx, t, session, draft); duplicate != approvedId {
			t.Fatal("the same pending draft got another approval")
		}
		checkUserRecordOutboxCount(ctx, t, mailbox, 0)
		if err := flushCaseRecord(ctx, writer); err != nil {
			t.Fatal(err)
		}
		noticeDone := make(chan error, 1)
		go func() {
			_, err := writer.ApprovalNotices().Pass(ctx)
			noticeDone <- err
		}()
		if err := barriers.AwaitHeld(ctx, noticeBarrier, ""); err != nil {
			t.Fatalf("hold the request's approval notice before publication: %v", err)
		}
		if !slices.ContainsFunc(barriers.Trace(), func(event *sidecartest.BarrierEvent) bool {
			return event.Kind == sidecartest.BarrierHeld && event.Name == noticeBarrier && event.Key == sidecar.EvsKeyId(approvedId)
		}) {
			t.Fatal("the publication barrier held a different approval's notice")
		}
		wake.drainRecordHint(ctx, t, writer.Reader(), vault, laptop.Sidecar().Identity().SidecarId)
		if err := barriers.Release(noticeBarrier); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-noticeDone:
			if err != nil {
				t.Fatalf("publish the landed mail request's notice: %v", err)
			}
		case <-ctx.Done():
			t.Fatalf("the approval notice did not publish: %v", ctx.Err())
		}
		notice := readUserRecordApprovalNotice(ctx, t, laptop.Sidecar().EvsClient().Repo(vault), approvedId)
		wake.wait(ctx, t, vault, notice)
		t.Log("the phone's EVS wake reached the fake vendor with only class and version")

		phone.app = openUserSdkApp(t, phone)
		s12SdkResult(ctx, t, "open Dana's app after the wake", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		if phone.app.Core().Identity().SidecarId != phoneId {
			t.Fatal("the background wake brought up another phone identity")
		}
		var phoneEvs *sidecar.EvsClient
		awaitPassiveVaultT3(t, ctx, "EVS on Dana's reopened app", func(context.Context) (bool, error) {
			phoneEvs = phone.app.Core().EvsClient()
			return phoneEvs != nil && phone.app.GetEvs() != nil, nil
		})
		phoneVault := phoneEvs.Repo(vault)
		if reopened := readUserRecordApprovalNotice(ctx, t, phoneVault, approvedId); reopened.PushId != notice.PushId {
			t.Fatal("Dana's reopened app read a different approval notice from the one that woke it")
		}
		phoneRecord, err := phone.app.Core().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := phoneRecord.Reader().Sync(ctx, vault); err != nil {
			t.Fatalf("verify Dana's landed approval after the app reopens: %v", err)
		}
		approvals := phone.app.GetApprovals()
		laptopId := laptop.Sidecar().Identity().SidecarId
		shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvedId)
		closing.Screens().Showed("phone", "approval", shown.Text)
		approved := checkUserRecordApprovalRequest(ctx, t, phoneRecord, shown, approvedId, runId, draft)
		stock.checkRequest(ctx, t, world, phoneVault, userRecordApprovalAfterWake, phoneRecord.Reader(), laptopId, approved)
		approveUserRecordAction(ctx, t, approvals, phoneRecord, writer, gate, approvedId, sdk.SidecarDecisionApprove, phoneId, approved)

		revised := draft
		revised.Text = "Please confirm eight instead. " + canary("changed mail body")
		deniedId := userRecordApprovalAsk(ctx, t, session, revised)
		if deniedId == approvedId {
			t.Fatal("changing the shown draft reused Dana's first approval")
		}
		checkUserRecordOutboxCount(ctx, t, mailbox, 0)
		if err := flushCaseRecord(ctx, writer); err != nil {
			t.Fatal(err)
		}
		shown = awaitUserRecordApprovalItem(ctx, t, approvals, deniedId)
		closing.Screens().Showed("phone", "changed approval", shown.Text)
		denied := checkUserRecordApprovalRequest(ctx, t, phoneRecord, shown, deniedId, runId, revised)
		if bytes.Equal(approved.Request.GetActionId(), denied.Request.GetActionId()) {
			t.Fatal("the two drafts shared their canonical action id")
		}
		if crashAfterEffect {
			approveUserRecordAction(ctx, t, approvals, phoneRecord, writer, gate, deniedId, sdk.SidecarDecisionDeny, phoneId, denied)
		} else {
			declineUserRecordActionUnsent(ctx, t, world, vault, phone.app, session, writer, denied, revised)
			checkUserRecordAnswer(ctx, t, writer, gate, deniedId, sdk.SidecarDecisionDeny, phoneId, denied)
		}
		userRecordApprovalStatus(ctx, t, session, denied, "denied", 0, revised)
		_, err = session.CallTool(ctx, &mcpclient.CallToolParams{Name: "mail_send", Arguments: revised})
		var refusal *jsonrpc.Error
		if !errors.As(err, &refusal) || refusal.Code != sidecarmcp.McpCodeRefused ||
			!strings.HasPrefix(refusal.Message, "no approval of this could be spent") {
			t.Fatalf("retrying the declined draft did not return the mail gate's refusal: %v", err)
		}
		checkUserRecordOutboxCount(ctx, t, mailbox, 0)
		stock.checkRequest(ctx, t, world, phoneVault, userRecordApprovalAfterDenial, phoneRecord.Reader(), laptopId, denied)

		identityKey := laptop.Follower().Client().State().IdentityKey
		var original *userRecordApprovalOutbox
		var cut func()
		if crashAfterEffect {
			cut = func() {
				original = readUserRecordApprovalOutbox(ctx, t, mailbox, draft, laptopId, identityKey)
				killUserRecordApprovalRelay(t, session, relay)
			}
		}
		first := spendUserRecordMail(ctx, t, world, gate, session, draft, approvedId, mailbox, cut)
		if !crashAfterEffect {
			original = readUserRecordApprovalOutbox(ctx, t, mailbox, draft, laptopId, identityKey)
			if first.MessageId != original.message.SendId.String() {
				t.Fatal("the mail tool's send ID did not name the signed outbox entry")
			}
			userRecordApprovalStatus(ctx, t, session, approved, "spent", 1, draft)
			if err := session.Close(); err != nil {
				t.Fatal(err)
			}
		}
		retrySession := openUserRecordGitMcp(ctx, t, harness)
		defer retrySession.Close()
		replay := callUserRecordApprovalMail(ctx, t, retrySession, draft)
		if replay.Status != "sent" || replay.MessageId != original.message.SendId.String() {
			t.Fatal("retrying the approved draft over a new relay did not return its original send")
		}
		outbound := readUserRecordApprovalOutbox(ctx, t, mailbox, draft, laptopId, identityKey)
		if outbound.message.SendId != original.message.SendId || !bytes.Equal(outbound.message.EffectKey, original.message.EffectKey) ||
			!bytes.Equal(outbound.signed, original.signed) || !bytes.Equal(outbound.message.Message, original.message.Message) {
			t.Fatal("retrying the approved draft changed the signed outbox effect")
		}
		userRecordApprovalStatus(ctx, t, retrySession, approved, "spent", 1, draft)
		t.Log("the approved draft kept one signed outbox entry across the relay restart")
		harness.hook(ctx, t, sessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		if err := flushCaseRecord(ctx, writer); err != nil {
			t.Fatal(err)
		}
		if crashAfterEffect {
			checkUserRecordApprovalTrace(ctx, t, phone.app, phoneRecord, vault, runId, laptopId, approved, denied, outbound.message)
		}
		stock.checkRequest(ctx, t, world, phoneVault, userRecordApprovalAfterSend, phoneRecord.Reader(), laptopId, approved)
		checkUserRecordApprovalPrivacy(t, world, capture, authorization)
		closing.settings.Privacy.UnshownKindReasons["outgoing mail recipient"] = "the address carries its first 24 characters alone, which the scan looks for by themselves and the phone's card shows"
		closing.Plant(capture, "recipient", recipient)
		closing.Plant(capture, "draft", draft.Text)
		closing.Plant(capture, "changed draft", revised.Text)
		closing.Plant(capture, "mail", inboundText)
		closing.Screens().Showed("phone", "the run", userRecordShown(t, phoneRecord.Reader(), vault))
		closing.Screens().Says("phone", "approval", recipient, draft.Subject, draft.Text)
		closing.Screens().Says("phone", "changed approval", revised.Text)
		closing.Effects().Did("mail queued", approvedId.String())
		closing.Effects().Refused("mail queued", deniedId.String())
		closing.Effects().Read("mail queued", func(ctx context.Context) ([]string, error) {
			keys, err := mailbox.ListOutbox(ctx)
			if err != nil {
				return nil, err
			}
			queued := []string{}
			for _, key := range keys {
				if bytes.Equal(key, original.message.EffectKey) {
					queued = append(queued, approvedId.String())
				} else {
					queued = append(queued, fmt.Sprintf("another message %x", key))
				}
			}
			return queued, nil
		})
		deviceNames := map[sidecar.Id]string{laptopId: "laptop", receiver.Sidecar().Identity().SidecarId: "receiver", phoneId: "phone"}
		// the laptop turns mail on as soon as the vault stands, while the phone may still take away one of its own that came
		// second
		config := laptop.Follower().Client()
		lostVault := userRecordVaultEntries(ctx, t, config, deviceNames)
		mailSetup := []*userLogEntry{
			{statement: "repo_create(mailcfg) by laptop", n: userRecordRepoMadeAt(t, config, protocol.RepoKind_REPO_KIND_MAILCFG)},
			{statement: "repo_create(mailbox) by laptop", n: userRecordRepoMadeAt(t, config, protocol.RepoKind_REPO_KIND_MAILBOX)},
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: config, deviceNames: deviceNames,
			draws:      map[string]int64{sidecar.QuotaMeterEvs: 1, sidecar.QuotaMeterMx: 1},
			statements: append([]string{"sidecar_admit by laptop", "sidecar_admit by laptop"}, userRecordPlaced(lostVault, mailSetup)...),
		})
		closing.finish(ctx, t)
		if stock != nil {
			stock.completed = true
		}
	})
}

// Starts the installed command with a handle for interrupting the private relay.
func openUserRecordApprovalRelay(ctx context.Context, t testing.TB, harness *userRecordHarness) (*mcpclient.ClientSession, *exec.Cmd) {
	t.Helper()
	command := harness.cli.command(ctx, harness.config.relay, harness.config.relayArgs...)
	command.Dir = harness.project
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "repository-fixture", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.CommandTransport{Command: command}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("open the installed approval relay: %v", err)
	}
	return session, command
}

// Crashes only the relay this test started and lets the MCP transport reap it.
func killUserRecordApprovalRelay(t testing.TB, session *mcpclient.ClientSession, command *exec.Cmd) {
	t.Helper()
	if err := command.Process.Kill(); err != nil {
		t.Fatalf("interrupt the private approval relay: %v", err)
	}
	_ = session.Close()
	if command.ProcessState == nil {
		t.Fatal("the installed relay was not reaped after the crash")
	}
	status, ok := command.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("the relay did not exit at the crash cut: %v", command.ProcessState)
	}
}

// Creates the person's sending address under a real phone decision before the
// harness opens its run.
func userRecordApprovalAlias(ctx context.Context, t testing.TB, client *sidecar.MailClient, writer *sidecar.SidecarRecord, gate *sidecar.ApprovalGate, phone *sdk.Sidecar) string {
	t.Helper()
	args := &sidecar.MailAliasCreateArgs{LocalPart: "dana"}
	created, err := client.CreateAlias(ctx, args)
	var pending *sidecar.ApprovalPendingError
	if errors.As(err, &pending) {
		if err := flushCaseRecord(ctx, writer); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.ApprovalNotices().Pass(ctx); err != nil {
			t.Fatal(err)
		}
		record, openErr := phone.Core().Record()
		if openErr != nil {
			t.Fatal(openErr)
		}
		approvals := phone.GetApprovals()
		shown := awaitUserRecordApprovalItem(ctx, t, approvals, pending.ApprovalId)
		s12SdkResult(ctx, t, "confirm Dana's new address", func(callback sdk.SidecarResultCallback) {
			userDecideShown(approvals, shown, sdk.SidecarDecisionApprove, callback)
		})
		if err := flushCaseRecord(ctx, record); err != nil {
			t.Fatal(err)
		}
		if _, err := record.ApprovalNotices().Pass(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Approvals().Decision(ctx, pending.ApprovalId); err != nil {
			t.Fatalf("read the phone's signed decision for Dana's sending address: %v", err)
		}
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		created, err = client.CreateAlias(ctx, args)
	}
	if err != nil || created == nil || !created.Known || created.Address == "" {
		t.Fatalf("give Dana her verified sending address: %v", err)
	}
	return created.Address
}

// Sends an ordinary fixture theater message through the real MX and receiver.
func userRecordApprovalDeliver(ctx context.Context, t testing.TB, world *World, laptop, receiver *sidecart3.T3Device,
	mail *sidecar.MailClient, address, subject, text string, settings *WorldMailSettings) {
	t.Helper()
	reader, err := world.StartMail(ctx, receiver, true, settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.AwaitMailReceiver(ctx, receiver, reader, settings); err != nil {
		t.Fatalf("start Dana's receiving device: %v", err)
	}
	key, err := worldTlsKeySpkiSha256(receiver)
	if err != nil {
		t.Fatal(err)
	}
	_, domain, _ := strings.Cut(address, "@")
	route, err := world.AwaitMailDns(ctx, domain, [][]byte{key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	const theater = "theater@sender.example"
	wire := worldMailMessageBytes(theater, address, subject, "rehearsal-update@sender.example", text)
	if err := world.AwaitMailDelivery(ctx, &WorldMailDelivery{Dns: route, From: theater, To: []string{address}, Message: wire}, settings); err != nil {
		t.Fatalf("deliver the fixture theater's message: %v", err)
	}
	if _, err := world.AwaitMailMessage(ctx, laptop, mail, subject, nil, settings); err != nil {
		t.Fatalf("receive the theater's message in Dana's actual mailbox: %v", err)
	}
}

// Opens the outside message through the released MCP tools.
func userRecordApprovalReadMail(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, subject, text string) string {
	t.Helper()
	var listed struct {
		Messages []struct{ Id, Subject string }
	}
	readUserRecordMcp(ctx, t, session, "mail_list", map[string]any{}, &listed)
	index := slices.IndexFunc(listed.Messages, func(row struct{ Id, Subject string }) bool { return strings.Contains(row.Subject, subject) })
	if index < 0 {
		t.Fatal("the installed harness did not find the theater's mail")
	}
	var opened struct{ Text, Trust string }
	readUserRecordMcp(ctx, t, session, "mail_read", map[string]any{"id": listed.Messages[index].Id}, &opened)
	if opened.Trust != "untrusted" || !strings.Contains(opened.Text, text) || !strings.Contains(opened.Text, "BEGIN UNTRUSTED DATA") {
		t.Fatal("the harness did not open the outside message as untrusted text")
	}
	return opened.Text
}

// The exact one-recipient draft sent by the installed MCP relay.
type userRecordApprovalDraft struct {
	From    string   `json:"from_alias"`
	To      []string `json:"to"`
	Subject string   `json:"subject"`
	Text    string   `json:"text"`
}

// The part of mail_send's result the caller can act on.
type userRecordApprovalMailReply struct {
	Status     string
	ApprovalId string `json:"approval_id"`
	MessageId  string `json:"message_id"`
	SentCopy   bool   `json:"sent_copy"`
	Recipients []struct{ Address, Outcome string }
}

// Asks the real mail tool and requires a hold before any send.
func userRecordApprovalAsk(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, draft userRecordApprovalDraft) sidecar.Id {
	t.Helper()
	reply := callUserRecordApprovalMail(ctx, t, session, draft)
	approvalId, err := sidecar.ParseId(reply.ApprovalId)
	if err != nil || reply.Status != "approval_pending" || reply.MessageId != "" || len(reply.Recipients) != 0 || reply.SentCopy {
		t.Fatalf("the mail tool did not hold Dana's unapproved send: status %q, %v", reply.Status, err)
	}
	return approvalId
}

// Sends the draft through the installed MCP relay.
func callUserRecordApprovalMail(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, draft userRecordApprovalDraft) userRecordApprovalMailReply {
	t.Helper()
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "mail_send", Arguments: draft})
	var result userRecordApprovalMailReply
	decodeUserRecordApproval(t, reply, err, &result)
	return result
}

// The hosted wake sender, with an observation cursor from before the request.
type userRecordApprovalWake struct {
	redis    sidecar.Redis
	clientId connect.Id
	cursor   string
	token    string
	vendor   *sidecartest.FakeWakeVendor
	settled  chan *pushservice.WakeSettled
}

// Registers the real app's token and leases the approval prefix. The leased
// notices outlive the temporary app process.
func startUserRecordApprovalWake(ctx context.Context, t testing.TB, world *World, phone *sdk.Sidecar, vault sidecar.Id) *userRecordApprovalWake {
	t.Helper()
	token := "fixture-approval-wake-" + sidecar.NewId().String()
	s12SdkResult(ctx, t, "register the app's wake token", func(callback sdk.SidecarResultCallback) {
		phone.SetPushToken(sdk.SidecarPushPlatformApns, token, callback)
	})
	client := phone.Core().EvsClient()
	if client == nil {
		t.Fatal("the SDK phone has no EVS client for its approval subscription")
	}
	if _, err := client.Repo(vault).Subscribe(ctx, &sidecar.EvsSubscribeArgs{RefName: sidecar.EvsMainRefName, Paths: []string{"a"}}); err != nil {
		t.Fatalf("lease Dana's approval notices: %v", err)
	}
	host := world.T3().Host()
	vendor := newCaseWakeVendor(world, pushservice.WakePlatformApns)
	wake := &userRecordApprovalWake{
		redis: host.Redis, clientId: connect.Id(phone.Core().Identity().ClientId), token: token, vendor: vendor,
		settled: make(chan *pushservice.WakeSettled, 64),
	}
	tail, found, err := pushservice.ReadHintTail(ctx, wake.redis, wake.clientId)
	if err != nil {
		t.Fatal(err)
	}
	if found {
		wake.cursor = tail.Id
	}
	settings := pushservice.DefaultWakeSenderSettings()
	settings.ReadBlock = 250 * time.Millisecond
	sender, err := pushservice.NewWakeSender(ctx, &pushservice.WakeSenderArgs{
		Redis: host.Redis, Vendors: []pushservice.WakeVendor{vendor}, Consumer: "rec2-approval", Settings: settings,
		Enabled: func() bool { return server.CurrentSidecarConfig().Wake() }, Clock: host.ClockOrReal(),
		Settled: func(settled *pushservice.WakeSettled) {
			if settled.ClientId == wake.clientId {
				select {
				case wake.settled <- settled:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sender.Close)
	return wake
}

// A whole-vault lease may wake the phone for the earlier record-stream write.
// Let that delivery and its normal Redis rate window finish while the actual
// approval notice is held at its publication barrier.
func (self *userRecordApprovalWake) drainRecordHint(ctx context.Context, t testing.TB, record *sidecar.RecordReader, vault, writerId sidecar.Id) {
	t.Helper()
	leases, err := evsservice.ReadLeases(ctx, self.redis, vault)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(leases, func(lease *evsservice.EvsLease) bool {
		return connect.Id(lease.ClientId) == self.clientId && lease.EveryRef && len(lease.Prefix) == 0 && lease.ExpiresAt.After(time.Now())
	}) {
		if err := record.Sync(ctx, vault); err != nil {
			t.Fatal(err)
		}
		streams, complete := record.Streams(vault)
		index := slices.IndexFunc(streams, func(stream *sidecar.RecordReadStream) bool { return stream.StreamSidecarId == writerId })
		if !complete || index < 0 || len(streams[index].Pushes) == 0 {
			t.Fatal("the landed request has no verified record stream")
		}
		stream := streams[index]
		push := stream.Pushes[len(stream.Pushes)-1]
		hintId, hintVersion := self.awaitTimedHint(ctx, t, vault, "the preceding record-stream hint",
			userWakeHintTells(stream.RefId, push.Version, time.UnixMilli(push.TimeMillis)))
		settled := self.awaitSettlement(ctx, t, hintId, hintVersion)
		if !settled.Acked {
			t.Fatal("the preceding record-stream wake stayed in the queue")
		}
		t.Logf("the earlier vault stream wake settled as %s before the approval notice", settled.Result)
	}
	awaitPassiveVaultT3(t, ctx, "the phone's normal wake rate window to clear", func(ctx context.Context) (bool, error) {
		row, err := self.redis.HashGetAll(ctx, pushservice.WakeRateKey(self.clientId))
		return len(row["w"]) == 0, err
	})
}

// Whether a hint tells the phone of the commit that took refId to version at the time given. evs sends a repo's hints a
// tenth of a second apart as one, the newest commit's, so a commit right after it may stand for it: any news of the repo
// from after it has the phone read it.
func userWakeHintTells(refId sidecar.Id, version uint64, at time.Time) func(time.Time, *protocol.EvsHeadChanged) bool {
	return func(entered time.Time, changed *protocol.EvsHeadChanged) bool {
		if bytes.Equal(changed.GetRefId(), refId.Bytes()) {
			return version <= changed.GetVersion()
		}
		return entered.After(at)
	}
}

// Finds a new phone-targeted hint by the change it tells of and when it entered the client's stream.
func (self *userRecordApprovalWake) awaitTimedHint(ctx context.Context, t testing.TB, vault sidecar.Id, description string,
	match func(time.Time, *protocol.EvsHeadChanged) bool) (string, uint64) {
	t.Helper()
	var hintId string
	var version uint64
	awaitPassiveVaultT3(t, ctx, description, func(ctx context.Context) (bool, error) {
		hints, err := self.redis.StreamRange(ctx, pushservice.HintStreamKey(self.clientId), self.cursor, 128)
		if err != nil {
			return false, err
		}
		for _, entry := range hints {
			hint, err := pushservice.ParseHintEntry(entry)
			if err != nil {
				return false, err
			}
			if hint.GetTopic() != sidecar.PushTopicEvs(vault) || hint.GetKind() != uint32(protocol.MessageType_EVS_HEAD_CHANGED) {
				continue
			}
			changed := &protocol.EvsHeadChanged{}
			if err := proto.Unmarshal(hint.GetHint(), changed); err != nil {
				return false, err
			}
			millis, _, _ := strings.Cut(entry.Id, "-")
			entered, err := strconv.ParseInt(millis, 10, 64)
			if err != nil {
				return false, err
			}
			if match(time.UnixMilli(entered), changed) {
				hintId, version = entry.Id, hint.GetVersion()
				return true, nil
			}
		}
		return false, nil
	})
	return hintId, version
}

// Finds the delivery worker's settlement for the queue row that names the hint.
func (self *userRecordApprovalWake) awaitSettlement(ctx context.Context, t testing.TB, hintId string, version uint64) *pushservice.WakeSettled {
	t.Helper()
	shard := pushservice.WakeQueueShard(self.clientId, pushservice.DefaultWakeQueueSettings().ShardCount)
	queue := pushservice.WakeQueueKey(shard)
	var queueId string
	awaitPassiveVaultT3(t, ctx, "the queue row for the approval notice hint", func(ctx context.Context) (bool, error) {
		entries, err := self.redis.StreamRange(ctx, queue, "", 128)
		if err != nil {
			return false, err
		}
		for _, entry := range entries {
			wake, err := pushservice.ParseWakeEntry(entry)
			if err != nil {
				return false, err
			}
			if wake.ClientId == self.clientId && wake.StreamId == hintId && wake.TopicClass == "evs" && wake.Version == version {
				queueId = entry.Id
				return true, nil
			}
		}
		return false, nil
	})
	wakeCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	for {
		select {
		case settled := <-self.settled:
			if settled.StreamKey == queue && settled.EntryId == queueId {
				return settled
			}
		case <-wakeCtx.Done():
			t.Fatalf("the phone's wake queue entry did not settle: %v", wakeCtx.Err())
			return nil
		}
	}
}

// Requires the queue entry of the hint that tells of the notice to reach the vendor with a bodyless payload.
func (self *userRecordApprovalWake) wait(ctx context.Context, t testing.TB, vault sidecar.Id, notice *sidecar.EvsFileInfo) {
	t.Helper()
	hintId, version := self.awaitTimedHint(ctx, t, vault, "the targeted hint for Dana's approval notice",
		userWakeHintTells(notice.RefId, notice.CommitVersion, notice.Time))
	settled := self.awaitSettlement(ctx, t, hintId, version)
	if !settled.Acked || settled.Result != pushservice.WakeSettledSent {
		t.Fatalf("the sender settled the approval's actual wake as %s", settled.Result)
	}
	expected := fmt.Sprintf(`{"aps":{"content-available":1},"t":"evs","v":%d}`, version)
	for _, wake := range self.vendor.Submissions() {
		if wake.Token == self.token && wake.Payload.TopicClass == "evs" && wake.Payload.Version == version &&
			string(wake.Body) == expected {
			return
		}
	}
	t.Fatal("the accepted APNs wake did not have the expected token, class and version-only body")
}

// Reads the exact signed EVS write that published this approval's notice.
func readUserRecordApprovalNotice(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, id sidecar.Id) *sidecar.EvsFileInfo {
	t.Helper()
	var content bytes.Buffer
	file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: "a/" + sidecar.EvsKeyId(id), Fresh: true}, &content)
	if err != nil {
		t.Fatalf("read the hosted approval notice: %v", err)
	}
	notice := &protocol.ApprovalNotice{}
	if err := proto.Unmarshal(content.Bytes(), notice); err != nil || !bytes.Equal(notice.GetApprovalId(), id.Bytes()) ||
		sidecar.ApprovalNoticeState(notice.GetState()) != sidecar.ApprovalNoticeStatePending || file.PushId == (sidecar.Id{}) {
		t.Fatalf("the hosted EVS notice did not name Dana's pending approval: %v", err)
	}
	return file
}

// An SDK listener delivers its own snapshot of the approvals it can show.
type userRecordApprovalListener func(*sdk.SidecarApprovalList)

func (self userRecordApprovalListener) ApprovalsChanged(items *sdk.SidecarApprovalList) { self(items) }

// Reads the same exact item from the SDK listing and pending listener.
func awaitUserRecordApprovalItem(ctx context.Context, t testing.TB, approvals *sdk.SidecarApprovals, id sidecar.Id) *sdk.SidecarApprovalItem {
	t.Helper()
	if approvals == nil {
		t.Fatal("the phone did not expose its approval view")
	}
	find := func(items *sdk.SidecarApprovalList) *sdk.SidecarApprovalItem {
		if items != nil {
			for i := range items.Len() {
				item := items.Get(i)
				if item.ApprovalId != nil && item.ApprovalId.String() == id.String() {
					return item
				}
			}
		}
		return nil
	}
	observed := make(chan *sdk.SidecarApprovalItem, 1)
	remove := approvals.AddPendingListener(userRecordApprovalListener(func(items *sdk.SidecarApprovalList) {
		if item := find(items); item != nil {
			select {
			case observed <- item:
			default:
			}
		}
	}))
	defer remove.Close()
	waitCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	select {
	case item := <-observed:
		if listed := find(approvals.GetPending()); listed == nil || listed.Text != item.Text || listed.Channel != item.Channel {
			t.Fatal("the approval listener and Dana's pending view disagreed")
		}
		return item
	case <-waitCtx.Done():
		t.Fatalf("Dana's approval listener did not show the landed request: %v", waitCtx.Err())
		return nil
	}
}

// Reads the signed request through the phone's independent record view and
// checks that the displayed draft matches its exact canonical body.
func checkUserRecordApprovalRequest(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, shown *sdk.SidecarApprovalItem,
	id, runId sidecar.Id, draft userRecordApprovalDraft) *sidecar.StoredApprovalRequest {
	t.Helper()
	if shown.Kind != sdk.SidecarApprovalKindRequest || shown.Action != "mail_send" || shown.Uses != 1 || shown.Channel != "device" ||
		!strings.Contains(shown.Text, draft.Subject) || !strings.Contains(shown.Text, draft.Text) || !strings.Contains(shown.Text, draft.To[0]) {
		t.Fatal("Dana's phone did not render the exact recipient and draft for a one-use device decision")
	}
	pending, err := record.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	expected := userAgentMailSha256(t, runId, &sidecar.MailDraft{From: draft.From, To: draft.To, Subject: draft.Subject, Text: draft.Text})
	for _, row := range pending {
		if row.Request == nil || row.Request.ApprovalId() != id {
			continue
		}
		request, action := row.Request.Request, row.Request.Action.Action
		if row.Refused != nil || !row.Flagged || !bytes.Equal(request.GetRunId(), runId.Bytes()) ||
			!bytes.Equal(action.GetBodySha256(), expected) || !slices.Equal(action.GetRecipients(), draft.To) || action.GetAlias() != draft.From {
			t.Fatal("the phone's signed request did not bind the tainted run and the exact draft")
		}
		return row.Request
	}
	t.Fatal("the phone did not open the signed request it rendered")
	return nil
}

// The digest of a run's mail: of the whole draft as kept on the device, whose id comes from the run and what it wrote.
func userAgentMailSha256(t testing.TB, runId sidecar.Id, draft *sidecar.MailDraft) []byte {
	t.Helper()
	digestOf := func(named sidecar.MailDraft) []byte {
		data, err := json.Marshal(&named)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		return sum[:]
	}
	kept := *draft
	identity := sha256.Sum256(append(runId.Bytes(), digestOf(kept)...))
	copy(kept.Id[:], identity[:])
	return digestOf(kept)
}

// Lets the SDK sign the person's actual decision and the requester's inbox
// verify it against the exact landed request.
func approveUserRecordAction(ctx context.Context, t testing.TB, approvals *sdk.SidecarApprovals, phoneRecord, writer *sidecar.SidecarRecord,
	gate *sidecar.ApprovalGate, id sidecar.Id, verdict string, phoneId sidecar.Id, request *sidecar.StoredApprovalRequest) {
	t.Helper()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, id)
	s12SdkResult(ctx, t, "sign the displayed draft decision on the phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, shown, verdict, callback)
	})
	if err := flushCaseRecord(ctx, phoneRecord); err != nil {
		t.Fatal(err)
	}
	checkUserRecordAnswer(ctx, t, writer, gate, id, verdict, phoneId, request)
}

// The decision evs holds is the one the phone signed for the displayed draft, and the requester keeps it.
func checkUserRecordAnswer(ctx context.Context, t testing.TB, writer *sidecar.SidecarRecord, gate *sidecar.ApprovalGate, id sidecar.Id,
	verdict string, phoneId sidecar.Id, request *sidecar.StoredApprovalRequest) {
	t.Helper()
	decision, err := writer.Approvals().Decision(ctx, id)
	if err != nil || !decision.Binds(request) || !bytes.Equal(decision.Signed.GetSignerId(), phoneId.Bytes()) ||
		protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE ||
		(verdict == sdk.SidecarDecisionApprove) != (decision.Decision.GetUses() == 1) {
		t.Fatalf("the signed phone decision did not bind the displayed draft: %v", err)
	}
	if err := gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	status, err := gate.Inbox().Status(id)
	expected := sidecar.ApprovalStatusApproved
	if verdict == sdk.SidecarDecisionDeny {
		expected = sidecar.ApprovalStatusDenied
	}
	if err != nil {
		t.Fatalf("the requester did not keep the phone's %s decision: %v", verdict, err)
	}
	// an agent's waiting call takes its one use as soon as the approval reaches it, which can be before this reads it:
	// the state is then uncertain while the call runs and spent after, and no use is taken but on a kept approval. What
	// became of the call is the caller's to hold.
	used := expected == sidecar.ApprovalStatusApproved && status.Uses == 1 && status.UsedCount == 1
	if status.State != expected && !used {
		t.Fatalf("the requester keeps the phone's %s decision as %s, %d of %d used", verdict, status.State, status.UsedCount, status.Uses)
	}
}

// Checks the installed tool's ledger view without exposing draft content.
func userRecordApprovalStatus(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, request *sidecar.StoredApprovalRequest,
	state string, used int, draft userRecordApprovalDraft) {
	t.Helper()
	var view struct {
		Rows []struct {
			ApprovalId string `json:"approval_id"`
			ActionId   string `json:"action_id"`
			State      string
			Used       int `json:"used_count"`
			Ledger     bool
		}
	}
	args := map[string]any{"approval": sidecar.EvsKeyId(request.ApprovalId())}
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "approval_status", Arguments: args})
	body := decodeUserRecordApproval(t, reply, err, &view)
	if len(view.Rows) != 1 || !view.Rows[0].Ledger || view.Rows[0].State != state || view.Rows[0].Used != used ||
		view.Rows[0].ApprovalId != request.ApprovalId().String() || view.Rows[0].ActionId != hex.EncodeToString(request.Request.GetActionId()) {
		t.Fatalf("the harness saw different approval identifiers, state or use count for %s", state)
	}
	for _, private := range append([]string{draft.Subject, draft.Text}, draft.To...) {
		if bytes.Contains(body, []byte(private)) {
			t.Fatal("the gate's approval status included recipient or draft content")
		}
	}
}

// Checks the reservation before the effect and can drop the relay after enqueue.
func spendUserRecordMail(ctx context.Context, t testing.TB, world *World, gate *sidecar.ApprovalGate,
	session *mcpclient.ClientSession, draft userRecordApprovalDraft, id sidecar.Id, mailbox sidecar.SmtpMailbox,
	cutAfterEffect func()) *userRecordApprovalMailReply {
	t.Helper()
	barriers := world.T3().Net().Barriers()
	key := sidecartest.BarrierSite("record.effect.before", id.String())
	if err := barriers.Arm(key, "", 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = barriers.Release(key) }()
	afterEffect := sidecartest.BarrierSite("record.effect.after", id.String())
	if cutAfterEffect != nil {
		if err := barriers.Arm(afterEffect, "", 0); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = barriers.Release(afterEffect) }()
	}
	type answer struct {
		reply *mcpclient.CallToolResult
		err   error
	}
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	result := make(chan answer, 1)
	go func() {
		reply, err := session.CallTool(callCtx, &mcpclient.CallToolParams{Name: "mail_send", Arguments: draft})
		result <- answer{reply: reply, err: err}
	}()
	if err := barriers.AwaitHeld(callCtx, key, ""); err != nil {
		select {
		case ended := <-result:
			var reply userRecordApprovalMailReply
			decodeUserRecordApproval(t, ended.reply, ended.err, &reply)
			t.Fatalf("the approved send returned %q without reserving its use", reply.Status)
		default:
			t.Fatalf("wait for the approved send's reservation: %v", err)
		}
	}
	status, err := gate.Inbox().Status(id)
	if err != nil || status.UsedCount != 1 || !status.Tainted ||
		!slices.Equal(status.Channels, []protocol.ApprovalChannel{protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE}) {
		t.Fatalf("the tainted send reached its effect without a one-use device reservation: %v", err)
	}
	checkUserRecordOutboxCount(ctx, t, mailbox, 0)
	if err := barriers.Release(key); err != nil {
		t.Fatal(err)
	}
	if cutAfterEffect != nil {
		if err := barriers.AwaitHeld(callCtx, afterEffect, ""); err != nil {
			t.Fatalf("hold the queued effect before recording its outcome: %v", err)
		}
		status, err := gate.Inbox().Status(id)
		if err != nil || status.State != sidecar.ApprovalStatusUncertain || status.UsedCount != 1 {
			t.Fatalf("the queued effect did not retain its single open reservation: %v", err)
		}
		cutAfterEffect()
		select {
		case ended := <-result:
			closed := errors.Is(ended.err, mcpclient.ErrConnectionClosed) || errors.Is(ended.err, io.EOF)
			if ended.reply != nil || !closed {
				t.Fatalf("the crashed relay did not lose the in-flight mail reply: %v", ended.err)
			}
		case <-callCtx.Done():
			t.Fatalf("the in-flight mail call stayed open after relay exit: %v", callCtx.Err())
		}
		if err := barriers.Release(afterEffect); err != nil {
			t.Fatal(err)
		}
		t.Log("the installed relay crashed with one signed outbox effect and its mail reply still held")
		return nil
	}
	select {
	case ended := <-result:
		var reply userRecordApprovalMailReply
		decodeUserRecordApproval(t, ended.reply, ended.err, &reply)
		if reply.Status != "sent" || reply.MessageId == "" || len(reply.Recipients) != 1 ||
			reply.Recipients[0].Address != draft.To[0] || reply.Recipients[0].Outcome != "queued" {
			t.Fatalf("the approved send did not queue the exact draft: status %q", reply.Status)
		}
		return &reply
	case <-callCtx.Done():
		t.Fatalf("the approved effect did not complete: %v", callCtx.Err())
		return nil
	}
}

// Parses the complete structured MCP result, also returning it for privacy checks.
func decodeUserRecordApproval(t testing.TB, reply *mcpclient.CallToolResult, err error, out any) []byte {
	t.Helper()
	if err != nil || reply == nil || reply.IsError {
		t.Fatalf("the installed relay did not return the requested approval result: %v", err)
	}
	body, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Data      json.RawMessage
		Truncated bool
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Truncated || len(envelope.Data) == 0 {
		t.Fatalf("the installed relay returned an incomplete approval result: %v", err)
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		t.Fatal(err)
	}
	return body
}

// Counts the durable effects from the member's real mail client.
func checkUserRecordOutboxCount(ctx context.Context, t testing.TB, mailbox sidecar.SmtpMailbox, want int) [][]byte {
	t.Helper()
	keys, err := mailbox.ListOutbox(ctx)
	if err != nil || len(keys) != want {
		t.Fatalf("the member's outbox holds %d effects, want %d: %v", len(keys), want, err)
	}
	return keys
}

// Checks the send id returned by callers that already received the tool reply.
func checkUserRecordOutbox(ctx context.Context, t testing.TB, mailbox sidecar.SmtpMailbox, sent userRecordApprovalMailReply,
	draft userRecordApprovalDraft, signer sidecar.Id, identityKey func(sidecar.Id) []byte) []byte {
	t.Helper()
	outbound := readUserRecordApprovalOutbox(ctx, t, mailbox, draft, signer, identityKey)
	if outbound.message.SendId.String() != sent.MessageId {
		t.Fatal("the send reply did not name the signed outbox entry")
	}
	return outbound.message.EffectKey
}

// The signed envelope and complete message independently read from the queue.
type userRecordApprovalOutbox struct {
	message *sidecar.SmtpOutboundMessage
	signed  []byte
}

// Opens the one signed outbox entry and checks its key and exact draft.
func readUserRecordApprovalOutbox(ctx context.Context, t testing.TB, mailbox sidecar.SmtpMailbox,
	draft userRecordApprovalDraft, signer sidecar.Id, identityKey func(sidecar.Id) []byte) *userRecordApprovalOutbox {
	t.Helper()
	key := checkUserRecordOutboxCount(ctx, t, mailbox, 1)[0]
	file, err := mailbox.ReadOutbox(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	verified, err := sidecar.VerifySmtpOutboxEntry(file, identityKey)
	if err != nil || verified.SignerId != signer || verified.Message.SendId == (sidecar.Id{}) || !bytes.Equal(verified.Message.EffectKey, key) ||
		!slices.Equal(verified.Message.Recipients, draft.To) {
		t.Fatalf("the outbox did not seal the send and recipient Dana approved: %v", err)
	}
	message, err := mail.ReadMessage(bytes.NewReader(verified.Message.Message))
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(message.Body)
	if err != nil || message.Header.Get("Subject") != draft.Subject || strings.TrimSpace(string(content)) != draft.Text {
		t.Fatalf("the outbox did not seal exactly the draft Dana approved: %v", err)
	}
	return &userRecordApprovalOutbox{message: verified.Message, signed: bytes.Clone(file.Signed)}
}

// Reopens the request, signed decisions and single completed use on the phone.
func checkUserRecordApprovalTrace(ctx context.Context, t testing.TB, phone *sdk.Sidecar, record *sidecar.SidecarRecord,
	vault, runId, laptopId sidecar.Id, approved, denied *sidecar.StoredApprovalRequest, outbound *sidecar.SmtpOutboundMessage) {
	t.Helper()
	reader := record.Reader()
	if err := reader.Sync(ctx, vault); err != nil {
		t.Fatalf("sync the final approval record on Dana's phone: %v", err)
	}
	approvedId, deniedId := approved.ApprovalId(), denied.ApprovalId()
	phoneId := phone.Core().Identity().SidecarId
	phoneConfig := phone.Core().ConfigFollower().Client().State()
	verifiedEntry := func(entry *sidecar.RecordReadEntry, request *sidecar.StoredApprovalRequest, writerId sidecar.Id, source sidecar.RecordSource) {
		t.Helper()
		header := entry.Header.Header
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.SignedBytes) == 0 ||
			len(entry.Copies) != 1 || entry.Copies[0].StreamSidecarId != writerId || !bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) ||
			!bytes.Equal(header.GetActionId(), request.Request.GetActionId()) || sidecar.RecordSource(header.GetSource()) != source || header.GetSeq() == 0 {
			t.Fatalf("the phone's %s did not verify under the expected writer and action", entry.Kind())
		}
	}
	requests := map[sidecar.Id]*sidecar.StoredApprovalRequest{approvedId: approved, deniedId: denied}
	requestSeqs := map[sidecar.Id]uint64{}
	decisions := map[sidecar.Id]bool{}
	var useSeq uint64
	for _, entry := range reader.Entries(vault) {
		header := entry.Header.Header
		switch entry.Kind() {
		case sidecar.RecordKindApproval:
			stored, err := sidecar.ParseStoredApprovalRequest(entry.Body)
			if err != nil {
				t.Fatalf("parse a signed approval request on the phone: %v", err)
			}
			id := stored.ApprovalId()
			if request := requests[id]; request != nil {
				verifiedEntry(entry, request, laptopId, sidecar.RecordSourceObserved)
				if requestSeqs[id] != 0 || !stored.Request.GetTainted() || !bytes.Equal(entry.Body, request.Bytes) ||
					!bytes.Equal(header.GetRunId(), runId.Bytes()) {
					t.Fatal("the phone opened a duplicate or changed request for the draft it decided")
				}
				requestSeqs[id] = header.GetSeq()
			}
		case sidecar.RecordKindApprovalDecision:
			decision, err := sidecar.ParseStoredApprovalDecision(entry.Body)
			if err != nil {
				t.Fatalf("parse a signed decision on the phone: %v", err)
			}
			id, err := sidecar.IdFromBytes(decision.Decision.GetApprovalId())
			if err != nil {
				t.Fatal(err)
			}
			if request := requests[id]; request != nil {
				verifiedEntry(entry, request, phoneId, sidecar.RecordSourceApprover)
				verdict, uses := protocol.ApprovalVerdict_APPROVAL_VERDICT_DENY, uint32(0)
				if id == approvedId {
					verdict, uses = protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE, 1
				}
				atDecision, err := phoneConfig.StateAt(decision.Decision.GetAuthPin())
				if err != nil {
					t.Fatalf("open the approval decision's verified config pin on the phone: %v", err)
				}
				phoneKey := atDecision.IdentityKey(phoneId)
				if err := decision.Verify(bridge.SignedKeyAlgDouble, phoneKey); err != nil || decisions[id] || !decision.Binds(request) ||
					!bytes.Equal(decision.Signed.GetSignerId(), phoneId.Bytes()) || len(header.GetRunId()) != 0 ||
					protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE ||
					protocol.ApprovalVerdict(decision.Decision.GetDecision()) != verdict || decision.Decision.GetUses() != uses {
					t.Fatalf("the phone's final record did not verify its %s decision for the exact draft: %v", verdict, err)
				}
				decisions[id] = true
			}
		case sidecar.RecordKindApprovalUse:
			use := &protocol.ApprovalUseBody{}
			if err := proto.Unmarshal(entry.Body, use); err != nil {
				t.Fatalf("parse a signed approval use on the phone: %v", err)
			}
			if bytes.Equal(use.GetApprovalId(), deniedId.Bytes()) {
				t.Fatal("the phone's verified record contained a use of the declined draft")
			}
			if bytes.Equal(use.GetApprovalId(), approvedId.Bytes()) {
				verifiedEntry(entry, approved, laptopId, sidecar.RecordSourceObserved)
				const outcomeDone = 1
				if useSeq != 0 || use.GetUseIndex() != 0 || use.GetState() != outcomeDone || !bytes.Equal(header.GetRunId(), runId.Bytes()) ||
					!bytes.Equal(use.GetPayloadSha256(), approved.Request.GetPayloadSha256()) ||
					!bytes.Equal(use.GetEffectKey(), outbound.EffectKey) || !bytes.Equal(use.GetEffectRef(), outbound.SendId.Bytes()) ||
					use.GetReservedMillis() <= 0 || use.GetOutcomeMillis() < use.GetReservedMillis() {
					t.Fatal("the phone did not verify exactly one completed use for the signed outbox effect")
				}
				useSeq = header.GetSeq()
			}
		}
	}
	if requestSeqs[approvedId] == 0 || requestSeqs[deniedId] == 0 || !decisions[approvedId] || !decisions[deniedId] || useSeq <= requestSeqs[approvedId] {
		t.Fatal("the phone did not read both requests, their signed decisions and the single completed use")
	}
	t.Log("the phone verified both signed decisions and exactly one completed approval use for the original outbox effect")
}

// Scans the hosted stores and capture with the draft and incoming mail canaries.
func checkUserRecordApprovalPrivacy(t testing.TB, world *World, capture, authorization *sidecartest.PrivacyCapture) {
	t.Helper()
	stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range []*sidecartest.PrivacyCapture{capture, authorization} {
		for _, finding := range view.Scan() {
			if !userRecordApprovalMxFleetKey(finding) {
				t.Errorf("the mail approval exposed %s in %s as %s", finding.Needle, finding.Class, finding.Form)
			}
		}
	}
	objects, keys, rows := stores.Counts()
	if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatalf("the approval privacy scan read %d objects, %d Redis keys and %d rows: %v", objects, keys, rows, stores.Errors())
	}
}

// Metadata row mx-1 places the service's fleet HMAC key in its daily Redis value.
func userRecordApprovalMxFleetKey(finding *sidecartest.PrivacyFinding) bool {
	if finding.Needle != "K_mxc_day" || finding.NeedleKind != "secret" || finding.Class != sidecartest.PrivacyClassRedis || finding.Form != "raw" {
		return false
	}
	day, ok := strings.CutPrefix(finding.Source, "redis {vhk}mx:")
	if !ok {
		return false
	}
	_, err := time.Parse("20060102", day)
	return err == nil
}
