//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-3's hosted prerequisites run on ordinary admitted devices on the real-DNS
// checkout. A synthetic crossing request exercises the shipped approval path.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Dana's private mail stays in her account. Her second device reviews the
// exact simulated build crossing from the already tainted mail run.
func TestE2eUserEnc3HostedCrossingConsent(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-3", "default")
	closing := newCaseClose(t, "ENC-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserMailWorld(t, closing.join)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		const privateMarker = "enc3-dana-rehearsal"
		const privateSubject = "Dana's personal appointment " + privateMarker
		const privateBody = "The studio called about Dana's private Tuesday rehearsal. " + privateMarker
		const buildMarker = "enc3-lee-build"
		const buildSubject = "Lee's build notification " + buildMarker
		const buildBody = "The example project completed its fixture build. " + buildMarker
		dana := openUserMailInbox(ctx, t, world, "enc3-dana", privateSubject, privateBody)
		lee := openUserMailInbox(ctx, t, world, "enc3-lee", buildSubject, buildBody)
		if dana.Network.NetworkId == lee.Network.NetworkId || dana.Network.MemberId() == lee.Network.MemberId() ||
			dana.MailboxId == lee.MailboxId {
			t.Fatal("the fixture needs separate accounts and mailbox repos")
		}
		checkUserEnc3PhoneMail(ctx, t, world, dana, privateSubject, privateBody)
		checkUserEnc3PhoneMail(ctx, t, world, lee, buildSubject, buildBody)
		t.Log("both phones opened their account's delivered message")

		danaMcp, danaRuns, danaRunId, closeDanaMcp := userEnc3Mcp(ctx, t, dana.Reader, "enc3-mail-reader-dana")
		defer closeDanaMcp()
		checkUserEnc3Mailbox(ctx, t, danaMcp, dana.MailboxId, privateSubject, privateBody, buildMarker)
		danaRun, err := danaRuns.Get(danaRunId)
		if err != nil || danaRun == nil || !danaRun.Tainted || !slices.Contains(danaRun.TaintReasons, sidecar.RunTaintUntrustedData) {
			t.Fatalf("reading the outside message did not leave durable run taint: %v", err)
		}
		t.Log("Dana's MCP run read only Dana's mail and kept its taint")
		leeMcp, _, _, closeLeeMcp := userEnc3Mcp(ctx, t, lee.Network.Clients[1], "enc3-mail-reader-lee")
		defer closeLeeMcp()
		checkUserEnc3Mailbox(ctx, t, leeMcp, lee.MailboxId, buildSubject, buildBody, privateMarker)
		buildMcp, buildRuns, buildRunId, closeBuildMcp := userEnc3Mcp(ctx, t, lee.Reader, "enc3-build-reader")
		defer closeBuildMcp()
		checkUserEnc3BuildReport(ctx, t, world, buildMcp, lee.Network, privateMarker)
		buildRun, err := buildRuns.Get(buildRunId)
		if err != nil || buildRun == nil || buildRun.Tainted {
			t.Fatalf("the independent build fixture's own report did not stay trusted: %v", err)
		}
		t.Log("Lee's builder verified the report signed by Lee's phone")
		checkUserEnc3CrossingConsent(ctx, t, world, dana, danaRunId, privateMarker)
		userEncRestartVaults(t, world, qualification)
		checkUserEnc3Mailbox(ctx, t, leeMcp, lee.MailboxId, buildSubject, buildBody, privateMarker)
		finishUserEnc3Mail(ctx, t, closing, &userEnc3Letter{whose: "Dana's", inbox: dana, subject: privateSubject, body: privateBody},
			&userEnc3Letter{whose: "Lee's", inbox: lee, subject: buildSubject, body: buildBody})
		qualification.Complete()
		t.Log("Dana's signed approval let one crossing through and Lee's mailbox stayed isolated")
	})
}

// The one letter a household was sent, which its phone read (checkUserEnc3PhoneMail).
type userEnc3Letter struct {
	whose         string
	inbox         *worldSmokeMailbox
	subject, body string
}

// The last step of a case of two households' mail: each letter stands once in its own inbox and nothing else does, and
// what it says is for its household's devices alone.
func finishUserEnc3Mail(ctx context.Context, t testing.TB, closing *caseClose, letters ...*userEnc3Letter) {
	t.Helper()
	for _, letter := range letters {
		userEncShowed(closing, letter.whose+" phone", "the letter", letter.subject+"\n"+letter.body,
			map[string]string{letter.whose + " subject": letter.subject, letter.whose + " letter": letter.body})
		closing.Effects().Did("letter", letter.whose+" "+letter.subject)
	}
	closing.Effects().Read("letter", func(ctx context.Context) ([]string, error) {
		held := []string{}
		for _, letter := range letters {
			page, err := letter.inbox.Mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: 10})
			if err != nil {
				return nil, err
			}
			if page.Next != nil || page.Unreadable != 0 {
				return nil, fmt.Errorf("%s inbox holds more than the case sent, or %d it cannot read", letter.whose, page.Unreadable)
			}
			for _, entry := range page.Entries {
				held = append(held, letter.whose+" "+entry.Entry.GetSubject())
			}
		}
		return held, nil
	})
	closing.leaveOut(userEncLetterMoney, sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each signed admission and approval it asks for as it is made", sidecartest.CaseCheckRecord)
	closing.finish(ctx, t)
}

// Associates the ordinary MCP session with a fixed fixture step label.
type userEnc3McpRelay struct {
	*mcpclient.ClientSession
	label  string
	server *mcp.McpServer
}

// Binds a private MCP relay to the device's current run and an explicit
// registered agent label, as the scoped hosted calendar fixture does.
func userEnc3Mcp(ctx context.Context, t testing.TB, device *sidecart3.T3Device, label string) (*userEnc3McpRelay, *sidecar.RunStore, sidecar.Id, func()) {
	t.Helper()
	running := device.Sidecar()
	evs := running.EvsClient()
	if evs == nil {
		t.Fatalf("MCP %s device has no EVS client attached", label)
	}
	clock := sidecartest.NewFakeClock(device.Settings.ClockOrReal().Now())
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	harness := sidecar.ProcessIdentity{Pid: 12001, StartMillis: clock.Now().UnixMilli()}
	relay := sidecar.ProcessIdentity{Pid: 12002, StartMillis: harness.StartMillis + 1}
	runId := sidecar.NewId()
	if err := runs.Create(ctx, &sidecar.RunFile{
		RunId: runId, Harness: label, SessionIds: []string{label},
		ProcessId: harness.Pid, ProcessStartMillis: harness.StartMillis,
	}); err != nil {
		t.Fatal(err)
	}
	daemon := &agentsMcpDaemon{
		networkId: running.Identity().NetworkId,
		network:   mcp.McpEvsNetworkOf(running, device.Follower().AclEngine(), evs),
	}
	settings := mcp.NewMcpServerSettings(device.Settings, sidecar.Version)
	settings.Clock = clock
	settings.Processes = userCalendarProcessTable{
		harness.Pid: {Identity: harness, Name: label},
		relay.Pid:   {Identity: relay, Name: "ur", ParentPid: harness.Pid},
	}
	server := mcp.NewMcpServer(daemon, settings)
	server.Binder().SetConfigCheck(func(context.Context, string, string) (bool, error) { return false, nil })
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	server.Install(func(rpc *mcpclient.Server) {
		rpc.AddReceivingMiddleware(func(next mcpclient.MethodHandler) mcpclient.MethodHandler {
			return func(ctx context.Context, method string, request mcpclient.Request) (mcpclient.Result, error) {
				result, err := next(ctx, method, request)
				if code, retryable, ok := mcp.McpErrorCode(err); ok && method == "tools/call" {
					t.Logf("MCP %s tool response code=%d retryable=%t", label, code, retryable)
				}
				return result, err
			}
		})
	})
	serverConn, clientConn := net.Pipe()
	served := make(chan error, 1)
	go func() {
		defer serverConn.Close()
		served <- server.Serve(ctx, &sidecar.DaemonHello{
			Mode: sidecar.DaemonModeMcp, Version: sidecar.Version, Harness: label, Agent: label, PeerPid: int64(relay.Pid),
		}, serverConn)
	}()
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "enc3-e2e", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.IOTransport{Reader: clientConn, Writer: clientConn}, nil)
	closeMcp := func() {
		ended := false
		select {
		case relayErr := <-served:
			ended = true
			code, _, wireError := mcp.McpErrorCode(relayErr)
			t.Logf("MCP %s ended before cleanup wire_error=%t code=%d context_done=%t", label, wireError, code, ctx.Err() != nil)
		default:
		}
		clientConn.Close()
		if session != nil {
			session.Close()
		}
		if !ended {
			<-served
		}
	}
	if err != nil {
		closeMcp()
		code, _, wireError := mcp.McpErrorCode(err)
		t.Fatalf("MCP %s handshake failed wire_error=%t code=%d context_done=%t", label, wireError, code, ctx.Err() != nil)
	}
	return &userEnc3McpRelay{ClientSession: session, label: label, server: server}, runs, runId, closeMcp
}

// Reads the same delivered message on the member's second admitted device.
func checkUserEnc3PhoneMail(ctx context.Context, t testing.TB, world *World, inbox *worldSmokeMailbox, subject, body string) {
	t.Helper()
	phone := inbox.Network.Clients[1]
	phoneMail, err := phone.Sidecar().Mail()
	if err != nil {
		t.Fatal(err)
	}
	replica, err := world.AwaitMailMessage(ctx, phone, phoneMail, subject, nil, nil)
	if err != nil || replica == nil || replica.Read == nil || replica.Read.RepoId != inbox.MailboxId ||
		strings.TrimSpace(replica.Read.Text) != body {
		t.Fatalf("the second device did not read its account's signed mailbox: %v", err)
	}
}

// Reads the one message in this account using its own listed reference.
func checkUserEnc3Mailbox(ctx context.Context, t testing.TB, session *userEnc3McpRelay, mailboxId sidecar.Id, subject, body, otherMarker string) {
	t.Helper()
	var listed struct {
		Trust mcp.McpTrust `json:"trust"`
		Data  struct {
			Messages []struct {
				Id      string `json:"id"`
				Repo    string `json:"repo"`
				Subject string `json:"subject"`
			} `json:"messages"`
			NextCursor string `json:"next_cursor"`
			Unreadable int    `json:"unreadable"`
		} `json:"data"`
	}
	userEnc3McpResult(ctx, t, session, "mail_list", map[string]any{}, otherMarker, &listed)
	if listed.Trust != mcp.McpTrustUntrusted || len(listed.Data.Messages) != 1 || listed.Data.NextCursor != "" || listed.Data.Unreadable != 0 {
		t.Fatalf("the account's complete mailbox view held %d listed and %d unreadable messages", len(listed.Data.Messages), listed.Data.Unreadable)
	}
	fenceBegin := mcp.McpUntrustedBegin + "\n"
	fenceEnd := "\n" + mcp.McpUntrustedEnd
	message := listed.Data.Messages[0]
	if message.Id == "" || message.Repo != "id:"+mailboxId.String() || message.Subject != fenceBegin+subject+fenceEnd {
		t.Fatal("the mailbox view did not name its own fenced fixture message")
	}
	var read struct {
		Trust mcp.McpTrust `json:"trust"`
		Data  struct {
			Id   string `json:"id"`
			Repo string `json:"repo"`
			Text string `json:"text"`
		} `json:"data"`
	}
	userEnc3McpResult(ctx, t, session, "mail_read", map[string]any{"id": message.Id}, otherMarker, &read)
	content, began := strings.CutPrefix(read.Data.Text, fenceBegin)
	content, ended := strings.CutSuffix(content, fenceEnd)
	if read.Trust != mcp.McpTrustUntrusted || read.Data.Id != message.Id || read.Data.Repo != message.Repo ||
		!began || !ended || strings.TrimSpace(content) != body {
		t.Fatal("the MCP read did not return the account's fenced message")
	}
}

// Lee's phone signs the fixture output. Lee's desktop opens the signed version
// through the ordinary EVS tool in the separate builder run.
func checkUserEnc3BuildReport(ctx context.Context, t testing.TB, world *World, session *userEnc3McpRelay, network *WorldNetwork, otherMarker string) {
	t.Helper()
	const path = "build/report.txt"
	const report = "example package: 8 checks passed\n"
	repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, repoId)
	writer := network.Clients[1]
	evs, err := writer.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	wrote, err := evs.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{
		Path: path, Content: strings.NewReader(report), Size: int64(len(report)),
	})
	if err != nil || wrote == nil || wrote.PathVersion == 0 {
		t.Fatalf("publish the signed build report: %v", err)
	}
	reader := network.Owner().Sidecar()
	readerEvs := reader.EvsClient()
	signerId := writer.Sidecar().Identity().SidecarId
	if readerEvs == nil || signerId == reader.Identity().SidecarId {
		t.Fatal("the build report needs a separate admitted reader with an attached EVS client")
	}
	history, err := readerEvs.Repo(repoId).History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, NewestLife: true})
	if err != nil {
		if refusal, ok := sidecar.EvsErrorOf(err); ok {
			t.Fatalf("Lee's desktop did not verify the signed report history status=%d code=%s", refusal.Status, refusal.Code)
		}
		t.Fatalf("Lee's desktop did not verify the signed report history error_type=%T", err)
	}
	if history == nil || history.HeadVersion < wrote.Version || len(history.Versions) != 1 {
		t.Fatal("Lee's desktop did not see the committed report at the verified head")
	}
	version := history.Versions[0]
	if version == nil || version.Removed || version.Ignored || version.State != "kept" ||
		version.Version != wrote.PathVersion || version.CommitVersion != wrote.Version ||
		version.PushId != wrote.PushId || version.SignerSidecarId != signerId {
		t.Fatal("the signed report at the verified head did not match the phone's push")
	}
	t.Log("Lee's desktop verified the phone's signed report metadata")
	var read struct {
		Trust mcp.McpTrust `json:"trust"`
		Data  struct {
			Content  string `json:"content"`
			Version  uint64 `json:"version"`
			SignerId string `json:"signer_id"`
		} `json:"data"`
	}
	userEnc3McpResult(ctx, t, session, "evs_read", map[string]any{"repo": repoId.String(), "path": path}, otherMarker, &read)
	if read.Trust != mcp.McpTrustMember || read.Data.Content != report ||
		read.Data.Version != wrote.PathVersion || read.Data.SignerId != signerId.String() {
		t.Fatal("the builder's MCP client did not read Lee's phone-signed fixture output as member data")
	}
}

// Reads the stock catalog's data envelope and checks the full reply for the
// other account's synthetic marker.
func userEnc3McpResult(ctx context.Context, t testing.TB, session *userEnc3McpRelay, name string, args map[string]any, otherMarker string, out any) {
	t.Helper()
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		closed := errors.Is(err, mcpclient.ErrConnectionClosed)
		if closed && ctx.Err() == nil {
			pingCtx, cancel := context.WithTimeout(ctx, time.Second)
			pingErr := session.Ping(pingCtx, nil)
			cancel()
			t.Logf("MCP %s relay ping successful=%t", session.label, pingErr == nil)
		}
		code, _, wireError := mcp.McpErrorCode(err)
		t.Fatalf("MCP %s %s failed wire_error=%t code=%d connection_closed=%t context_done=%t",
			session.label, name, wireError, code, closed, ctx.Err() != nil)
	}
	if reply == nil || reply.IsError {
		t.Fatalf("MCP %s %s returned a failed tool result", session.label, name)
	}
	rawReply, err := json.Marshal(reply)
	if err != nil {
		t.Fatalf("MCP %s %s reply did not encode", session.label, name)
	}
	if bytes.Contains(rawReply, []byte(otherMarker)) {
		t.Fatalf("MCP %s returned the other account's marker", name)
	}
	raw, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatalf("MCP %s %s structured reply did not encode", session.label, name)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("MCP %s %s structured reply did not decode", session.label, name)
	}
}

// Supplies the pending enclave producer's metadata and exercises the native
// classifier rule, the separate device's review, and the approval ledger.
func checkUserEnc3CrossingConsent(ctx context.Context, t testing.TB, world *World, inbox *worldSmokeMailbox, runId sidecar.Id, privateMarker string) {
	t.Helper()
	const command = "make check"
	const contextActCross = 2
	const enclaveName = "build1"
	owner, phone := inbox.Reader, inbox.Network.Clients[1]
	running := owner.Sidecar()
	vaultId, err := createWorldMemberVault(ctx, inbox.Network)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := phone.Follower().Client().WaitFor(ctx, owner.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("the phone did not follow the vault creation: %v", err)
	}
	awaitWorldRepoKeys(t, ctx, world, inbox.Network, vaultId)
	bindRecord := func(device *sidecart3.T3Device) *sidecar.SidecarRecord {
		t.Helper()
		evs, err := device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		record, err := device.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := record.BindMemberReplica(device.Follower().Client(), evs); err != nil {
			t.Fatalf("bind the device's approval records: %v", err)
		}
		return record
	}
	requestRecord, phoneRecord := bindRecord(owner), bindRecord(phone)
	gate, err := world.InstallApprovalGate(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	approvalLedger, err := running.ApprovalLedger()
	if err != nil {
		t.Fatal(err)
	}
	secretMatcher, err := running.SecretMatcher()
	if err != nil {
		t.Fatal(err)
	}
	enclaveId, incarnationId, nodeId := sidecar.NewId(), sidecar.NewId(), sidecar.NewId()
	nodeListSha256 := sha256.Sum256(nodeId.Bytes())
	kind := sidecar.SidecarActionTaintedSend
	stored, err := sidecar.NewCanonicalAction(&protocol.CanonicalAction{
		Kind: uint32(kind), Version: 5, BodySha256: nodeListSha256[:], Subject: incarnationId.Bytes(), Tool: "bash",
		Send: &protocol.SendFields{Text: command, Cwd: "/work"},
		Context: &protocol.ContextFields{
			RunId: runId.Bytes(), EntryId: nodeId.Bytes(), Nodes: 1, Untrusted: 1, MailMessages: 1, Act: contextActCross,
		},
		TaintReasons: []string{string(sidecar.RunTaintUntrustedData)},
		Auto: sidecar.SafetyAutoFields(kind, &sidecar.SafetyAutoFacts{
			OutwardInAnyRun: true, PrivateContainer: true, Text: command, Secrets: secretMatcher,
		}, nil),
		Enclave:    &protocol.EnclaveFields{EnclaveId: enclaveId.Bytes(), Name: enclaveName, Label: string(sidecar.ComputeLabelAp), Incarnation: 1},
		EgressMode: uint32(bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_AUTO),
	})
	if err != nil {
		t.Fatalf("build the synthetic kind-24 crossing: %v", err)
	}
	state, err := sidecar.NewConfigSpendState(owner.Follower().Client().State(), false)
	if err != nil {
		t.Fatal(err)
	}
	ownerId := running.Identity().SidecarId
	phoneId := phone.Sidecar().Identity().SidecarId
	if ownerId == phoneId || !state.ApprovalCapable(phoneId, owner.MemberId) || !state.AutoCapable(ownerId, owner.MemberId) {
		t.Fatal("the fixture needs separate admitted requesting and approval devices")
	}
	auto := sidecar.SafetyAutoOk(ctx, &sidecar.SafetyAutoArgs{
		Kind: kind, Action: stored.Action, Tainted: true, RunId: runId, MemberId: owner.MemberId, Payload: command,
	}, &sidecar.SafetyAutoSources{AutoCapable: func(memberId sidecar.Id) (bool, error) {
		return state.AutoCapable(ownerId, memberId), nil
	}})
	if auto.Verdict != sidecar.SafetyVerdictAsk || auto.Reason != sidecar.SafetyReasonRule ||
		!slices.Equal(auto.Rules, []sidecar.SafetyRule{sidecar.SafetyRulePrivateContainer}) {
		t.Fatalf("the crossing's automatic decision did not require a person: %v", auto.Rules)
	}

	action, err := sidecar.NewSidecarAction(stored, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, &runId, nil)
	if err != nil {
		t.Fatal(err)
	}
	crossings := 0
	action.Effect = userCalendarEffect(func(context.Context, []byte) ([]byte, error) {
		crossings += 1
		return []byte("crossed"), nil
	})
	var pending *sidecar.ApprovalPendingError
	if err := running.Authorize(ctx, action, nil); !errors.As(err, &pending) || pending == nil || crossings != 0 {
		t.Fatalf("the crossing did not wait for Dana's decision: %v", err)
	}
	ledger, err := approvalLedger.State(pending.ApprovalId)
	if err != nil || ledger == nil || len(ledger.Decisions) != 0 || len(ledger.Reserves) != 0 || len(ledger.Outcomes) != 0 {
		t.Fatalf("the pending crossing recorded a decision or use: %v", err)
	}
	request, err := sidecar.ParseStoredApprovalRequest(ledger.Request)
	if err != nil || !request.Request.GetTainted() || !bytes.Equal(request.Request.GetRunId(), runId.Bytes()) ||
		!bytes.Equal(request.Request.GetRequesterSidecarId(), ownerId.Bytes()) ||
		!bytes.Equal(request.Action.Bytes, stored.Bytes) {
		t.Fatalf("the decision request did not retain the crossing and its tainted run: %v", err)
	}
	if err := flushCaseRecord(ctx, requestRecord); err != nil {
		t.Fatal(err)
	}
	pendingRows, err := phoneRecord.Approvals().Pending(ctx)
	if err != nil || !slices.ContainsFunc(pendingRows, func(row *sidecar.RecordPendingApproval) bool {
		return row != nil && row.LogId == vaultId && row.WriterSidecarId == ownerId && row.Request != nil &&
			row.Request.ApprovalId() == pending.ApprovalId && bytes.Equal(row.Request.Bytes, request.Bytes)
	}) {
		t.Fatalf("the phone did not verify the request signed by Dana's desktop: %v", err)
	}
	approver, err := phone.Sidecar().ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	items, err := approver.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool {
		return item != nil && item.ApprovalId == pending.ApprovalId
	})
	if index < 0 {
		t.Fatal("Dana's phone did not receive the pending crossing")
	}
	item := items[index]
	if item.Channel != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE || !slices.Contains(item.Decisions, sidecar.SidecarDecisionApprove) ||
		item.Render == nil || !item.Render.Whole() || !strings.Contains(item.Render.Meaning, enclaveName) ||
		!strings.Contains(item.Render.Meaning, "egress 1 (auto)") || !strings.Contains(item.Render.Meaning, "1 mail messages") ||
		!strings.Contains(item.Render.Text(), command) || strings.Contains(item.Render.Text(), privateMarker) {
		t.Fatal("the phone did not show the complete crossing and its private data counts")
	}
	if err := approver.Decide(ctx, item.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: item.RequestSha256},
		sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("Dana confirms the crossing from her phone: %v", err)
	}
	if err := flushCaseRecord(ctx, phoneRecord); err != nil {
		t.Fatal(err)
	}
	if err := gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := running.Authorize(ctx, action, nil); err != nil || crossings != 1 {
		t.Fatalf("the crossing Dana approved ran %d times: %v", crossings, err)
	}
	ledger, err = approvalLedger.State(item.ApprovalId)
	if err != nil || ledger == nil || len(ledger.Decisions) != 1 || len(ledger.Reserves) != 1 || len(ledger.Outcomes) != 1 {
		t.Fatalf("the ledger did not keep one phone decision and its one use: %v", err)
	}
	// her one yes is spent, whatever the desktop asks for next
	if err := running.Authorize(ctx, action, nil); crossings != 1 {
		t.Fatalf("one approval let %d crossings through: %v", crossings, err)
	}
	decision, err := sidecar.ParseStoredApprovalDecision(ledger.Decisions[0])
	if err != nil || !decision.Binds(request) || !bytes.Equal(decision.Signed.GetSignerId(), phoneId.Bytes()) ||
		!bytes.Equal(decision.Decision.GetApproverMemberId(), owner.MemberId.Bytes()) ||
		protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE ||
		decision.Decision.GetDecision() != uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE) || decision.Decision.GetUses() != 1 {
		t.Fatalf("the recorded phone decision did not bind this crossing for one use: %v", err)
	}
}
