//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A harness previews and restores its changes through MCP. The local restore
// preserves a person's intervening edit and uploads its record when EVS returns.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

const userRestoreCanary = "ur_sk_70a2f84c10420c892c702d9a34a0fc0d"

// A named shell change waits for a device-signed decision before the same
// preview can apply. A repeat returns the recorded outcome.
func userRestoreApproveShell(ctx context.Context, t testing.TB, world *World, laptop *sidecart3.T3Device, phone *sdk.Sidecar, restores *userRestoreMcp, writer, phoneRecord *sidecar.SidecarRecord, git string) (sidecar.Id, string, sidecar.Id) {
	t.Helper()
	gate, err := world.InstallApprovalGate(ctx, laptop)
	if err != nil {
		t.Fatalf("install the laptop's approval gate: %v", err)
	}
	const shellPath = "build-notes.txt"
	const original = "Original build notes\n"
	const edited = "Build notes written by the shell\n"
	repo := newUserRestoreWorktree(ctx, t, git, map[string]string{shellPath: original})
	run, closeRun := restores.openRun(ctx, t, repo, "shell-edit")
	defer closeRun()
	input := map[string]any{"command": "printf 'Build notes written by the shell\\n' > build-notes.txt"}
	if err := run.harness.ToolCall(run.sessionId, true, "Bash", input); err != nil {
		t.Fatalf("capture the shell command starting: %v", err)
	}
	userRestoreWriteFile(t, repo, shellPath, edited)
	if err := run.harness.ToolCall(run.sessionId, false, "Bash", input); err != nil {
		t.Fatalf("capture the shell command's local change: %v", err)
	}
	if err := restores.runs.Taint(ctx, run.runId, sidecar.RunTaintUntrustedData); err != nil {
		t.Fatal(err)
	}
	unnamed, err := run.call(ctx, &userRestoreArgs{DryRun: true})
	if err != nil || len(unnamed.Diff) != 0 || len(unnamed.Conflicts) != 1 ||
		unnamed.Conflicts[0].Path != shellPath || unnamed.Conflicts[0].Reason != mcp.RestoreReasonShell {
		t.Fatalf("preview an unnamed shell path: %+v, %v", unnamed, err)
	}
	paths := []string{shellPath}
	preview, err := run.call(ctx, &userRestoreArgs{DryRun: true, Paths: paths})
	if err != nil || preview.Status != "preview" || len(preview.Diff) != 1 || preview.Diff[0].Path != shellPath || !preview.Diff[0].Shell {
		t.Fatalf("preview the named shell path: %+v, %v", preview, err)
	}
	if answer, err := run.call(ctx, &userRestoreArgs{PreviewId: preview.PreviewId}); answer != nil || err == nil || !strings.Contains(err.Error(), "shell paths") {
		t.Fatalf("apply without its named shell path: %+v, %v", answer, err)
	}
	apply := &userRestoreArgs{PreviewId: preview.PreviewId, Paths: paths}
	pending, err := run.call(ctx, apply)
	if err != nil || pending.Status != "approval_pending" || pending.ApprovalId == "" {
		t.Fatalf("request approval of the tainted shell restore: %+v, %v", pending, err)
	}
	userRestoreCheckFile(t, repo, shellPath, edited)
	if err := flushCaseRecord(ctx, writer); err != nil {
		t.Fatalf("upload the pending restore approval: %v", err)
	}
	approvalId, err := sidecar.ParseId(pending.ApprovalId)
	if err != nil {
		t.Fatal(err)
	}
	approvals := phone.GetApprovals()
	if approvals == nil {
		t.Fatal("the phone has no approvals view")
	}
	items := approvals.GetPending()
	var item *sdk.SidecarApprovalItem
	if items != nil {
		for i := range items.Len() {
			candidate := items.Get(i)
			if candidate.ApprovalId != nil && candidate.ApprovalId.String() == pending.ApprovalId {
				item = candidate
				break
			}
		}
	}
	if item == nil || item.Kind != sdk.SidecarApprovalKindRequest || item.Action != "restore" || item.Uses != 1 || item.Channel != "device" ||
		!strings.Contains(item.Text, shellPath) || !strings.Contains(item.Text, sidecar.ToolIdDigits(preview.PreviewId)) {
		t.Fatal("the phone did not show the exact shell path and restore preview")
	}
	s12SdkResult(ctx, t, "approve the named shell restore", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, item, sdk.SidecarDecisionApprove, callback)
	})
	if err := flushCaseRecord(ctx, phoneRecord); err != nil {
		t.Fatalf("upload the decision the phone signed: %v", err)
	}
	decision, err := writer.Approvals().Decision(ctx, approvalId)
	if err != nil || decision.Decision.GetUses() != 1 || !bytes.Equal(decision.Signed.GetSignerId(), phone.Core().Identity().SidecarId.Bytes()) {
		t.Fatalf("the laptop did not read the phone's one-use approval: %v", err)
	}
	if err := gate.Inbox().Poll(ctx); err != nil {
		t.Fatalf("read the phone's decision on the laptop: %v", err)
	}
	applied, err := run.call(ctx, apply)
	if err != nil || applied.Status != "applied" || !slices.Equal(applied.Restored, paths) || len(applied.Conflicts) != 0 {
		t.Fatalf("apply the preview approved on the phone: %+v, %v", applied, err)
	}
	userRestoreCheckFile(t, repo, shellPath, original)
	const later = "Dana saved new build notes after restore\n"
	userRestoreWriteFile(t, repo, shellPath, later)
	replay, err := run.call(ctx, apply)
	if err != nil || replay.Status != "applied" || !slices.Equal(replay.Restored, paths) {
		t.Fatalf("retry the approved restore: %+v, %v", replay, err)
	}
	userRestoreCheckFile(t, repo, shellPath, later)
	t.Log("the shell restore waited for the phone's one-use decision and preserved a later edit on retry")
	return run.runId, preview.PreviewId, approvalId
}

// The shipped hook and MCP catalog over the laptop's real member state.
type userRestoreMcp struct {
	server    *mcp.McpServer
	network   mcp.McpNetwork
	networkId sidecar.Id
	processes *sidecartest.FakeProcessTable
	ingest    *mcp.Ingest
	runs      *sidecar.RunStore
}

// Only the harness's process ancestry and inputs come from the fixture.
func newUserRestoreMcp(t testing.TB, laptop *sidecart3.T3Device, git string) *userRestoreMcp {
	t.Helper()
	running := laptop.Sidecar()
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	network := mcp.McpNetworkOf(running, laptop.Follower().AclEngine())
	networkId := running.Identity().NetworkId
	clock := sidecartest.NewFakeClock(time.Now())
	processes := sidecartest.NewFakeProcessTable(clock)
	settings := mcp.NewMcpServerSettings(laptop.Settings, sidecar.Version)
	settings.Clock, settings.Processes = clock, processes
	server := mcp.NewMcpServer(&agentsMcpDaemon{networkId: networkId, network: network}, settings)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	urPath := filepath.Join(state, "ur")
	if err := os.Symlink(executable, urPath); err != nil {
		t.Fatal(err)
	}
	install, err := mcp.PlanHarnessInstall(&mcp.HarnessInstallArgs{
		Harness: sidecartest.FakeHarnessClaudeCode, Home: t.TempDir(), UrPath: urPath,
		StateDirectory: state, Ingest: settings.Ingest,
	})
	if err != nil {
		t.Fatalf("plan the fixture harness's installation: %v", err)
	}
	if err := install.Write(); err != nil {
		t.Fatalf("install the fixture harness's configuration and seal: %v", err)
	}
	hashes := mcp.NewHarnessConfigHashes(&mcp.HarnessConfigHashesArgs{StateDirectory: state, Executable: os.Executable, Ingest: settings.Ingest})
	server.Binder().SetConfigCheck(hashes.Check)
	points := mcp.NewRestorePoints(&mcp.RestorePointsArgs{Clock: clock, Ingest: settings.Ingest, Git: git})
	ingest := mcp.NewIngest(&mcp.IngestArgs{Server: server, Record: laptop.Settings.Record, Restore: points})
	mcp.NewDaemonMcpCatalog(server, ingest).Install(server)
	return &userRestoreMcp{server: server, network: network, networkId: networkId, processes: processes, ingest: ingest, runs: runs}
}

// An external harness's own session, driving the normal hook and MCP inputs.
type userRestoreRun struct {
	runId     sidecar.Id
	sessionId string
	repo      string
	harness   *sidecartest.FakeHarness
	client    *mcpclient.ClientSession
	serveErrs <-chan error
}

// Opens a fresh run and an MCP client bound to its fixture harness process.
func (self *userRestoreMcp) openRun(ctx context.Context, t testing.TB, repo, sessionId string) (*userRestoreRun, func()) {
	t.Helper()
	harness := sidecartest.NewFakeHarness(self.processes, 1, sidecartest.FakeHarnessClaudeCode, repo, func(hello *sidecar.DaemonHello, payload []byte) error {
		return self.server.HandleHook(ctx, hello, self.networkId, self.network, &mcp.HookEventParams{Payload: payload, ByteCount: int64(len(payload))})
	})
	if err := harness.SessionStart(sessionId, "startup"); err != nil {
		t.Fatalf("start the harness run: %v", err)
	}
	files, err := self.runs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(files, func(run *sidecar.RunFile) bool { return slices.Contains(run.SessionIds, sessionId) })
	if index < 0 {
		t.Fatal("the start hook did not bind the harness run")
	}
	hello := harness.RelayHello("restore-" + sessionId)
	serverConn, clientConn := net.Pipe()
	served := make(chan struct{})
	serveErrs := make(chan error, 1)
	go func() {
		defer close(served)
		defer serverConn.Close()
		serveErrs <- self.server.Serve(ctx, hello, serverConn)
	}()
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "restore-fixture", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.IOTransport{Reader: clientConn, Writer: clientConn}, &mcpclient.ClientSessionOptions{
		ProtocolVersion: "2025-11-25",
	})
	closeRun := func() {
		clientConn.Close()
		if session != nil {
			session.Close()
		}
		<-served
		harness.Exit()
	}
	if err != nil {
		closeRun()
		t.Fatalf("connect the harness's MCP client: %v", err)
	}
	return &userRestoreRun{runId: files[index].RunId, sessionId: sessionId, repo: repo, harness: harness, client: session, serveErrs: serveErrs}, closeRun
}

// Sends the tool hooks around a local edit as a real harness would.
func (self *userRestoreRun) edit(t testing.TB, path, contents string) {
	t.Helper()
	fields := map[string]any{
		"tool_name": "Write", "tool_use_id": "toolu_" + path,
		"tool_input": map[string]any{"file_path": filepath.Join(self.repo, path), "content": contents},
	}
	if err := self.harness.Hook(self.harness.Payload(self.sessionId, "PreToolUse", fields)); err != nil {
		t.Fatalf("capture the file before the edit: %v", err)
	}
	userRestoreWriteFile(t, self.repo, path, contents)
	if err := self.harness.Hook(self.harness.Payload(self.sessionId, "PostToolUse", fields)); err != nil {
		t.Fatalf("capture the file after the edit: %v", err)
	}
}

// The shipped run_restore request.
type userRestoreArgs struct {
	RunId     string   `json:"run_id"`
	PreviewId string   `json:"preview_id,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	DryRun    bool     `json:"dry_run"`
}

// The fields a person uses to compare the preview, conflicts and apply result.
type userRestoreReply struct {
	Status     string   `json:"status"`
	PreviewId  string   `json:"preview_id"`
	ApprovalId string   `json:"approval_id"`
	Restored   []string `json:"restored"`
	Diff       []struct {
		Path  string `json:"path"`
		Shell bool   `json:"shell"`
		To    struct {
			Kind   string `json:"kind"`
			Sha256 string `json:"sha256"`
		} `json:"to"`
	} `json:"diff"`
	Conflicts []struct {
		Path   string   `json:"path"`
		Reason string   `json:"reason"`
		Copies []string `json:"copies"`
	} `json:"conflicts"`
}

// Calls the registered tool through a real MCP session.
func (self *userRestoreRun) call(ctx context.Context, args *userRestoreArgs) (*userRestoreReply, error) {
	request := *args
	request.RunId = self.runId.String()
	reply, err := self.client.CallTool(ctx, &mcpclient.CallToolParams{Name: "run_restore", Arguments: &request})
	if err != nil {
		select {
		case serveErr := <-self.serveErrs:
			return nil, errors.Join(err, serveErr)
		default:
		}
		return nil, err
	}
	if reply == nil {
		return nil, errors.New("the MCP restore returned no response")
	}
	for _, content := range reply.Content {
		if message, ok := content.(*mcpclient.TextContent); ok && strings.Contains(message.Text, userRestoreCanary) {
			return nil, errors.New("the MCP restore exposed local file contents")
		}
	}
	if reply.IsError {
		for _, content := range reply.Content {
			if text, ok := content.(*mcpclient.TextContent); ok {
				return nil, errors.New(text.Text)
			}
		}
		return nil, errors.New("the MCP restore was refused")
	}
	encoded, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		return nil, err
	}
	if bytes.Contains(encoded, []byte(userRestoreCanary)) {
		return nil, errors.New("the MCP restore exposed local file contents")
	}
	var envelope struct {
		Data *userRestoreReply `json:"data"`
	}
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		return nil, err
	}
	if envelope.Data == nil {
		return nil, errors.New("the MCP restore did not return a preview or result")
	}
	return envelope.Data, nil
}

// The relative paths the preview would restore, in its order.
func (self *userRestoreReply) pathNames() []string {
	paths := make([]string, 0, len(self.Diff))
	for _, entry := range self.Diff {
		paths = append(paths, entry.Path)
	}
	return paths
}

// A private worktree at the commit that preceded the agent's run.
func newUserRestoreWorktree(ctx context.Context, t testing.TB, git string, files map[string]string) string {
	t.Helper()
	directory := t.TempDir()
	gitRun := func(args ...string) {
		t.Helper()
		args = append([]string{"-c", "user.name=Dana", "-c", "user.email=dana@restore.example", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)
		command := exec.CommandContext(ctx, git, args...)
		command.Dir = directory
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("prepare the Git worktree: %s (%v)", output, err)
		}
	}
	gitRun("init", "-q", "-b", "main")
	for path, contents := range files {
		userRestoreWriteFile(t, directory, path, contents)
	}
	gitRun("add", "--all")
	gitRun("commit", "-q", "-m", "Before the agent run")
	return directory
}

// Writes the fixture's local file without changing the surrounding worktree.
func userRestoreWriteFile(t testing.TB, directory, path, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(directory, path), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Checks local bytes without exposing their contents on failure.
func userRestoreCheckFile(t testing.TB, directory, path, contents string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(directory, path))
	if err != nil || string(data) != contents {
		t.Fatalf("%s did not retain its expected bytes: %v", path, err)
	}
}

// The second device opened the actual record, including the bound preview and decision.
func checkUserRestoreRecord(t testing.TB, entry *sidecar.RecordReadEntry, runId, writerId sidecar.Id, previewId string, approvalId *sidecar.Id, restored, conflicts uint32) {
	t.Helper()
	var body protocol.RestoreBody
	if err := proto.Unmarshal(entry.Body, &body); err != nil {
		t.Fatalf("open the restore's signed body: %v", err)
	}
	var approval []byte
	if approvalId != nil {
		approval = approvalId.Bytes()
	}
	header := entry.Header.Header
	if entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceObserved ||
		!bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) || !bytes.Equal(header.GetRunId(), runId.Bytes()) ||
		!bytes.Equal(body.GetRestoredRunId(), runId.Bytes()) || hex.EncodeToString(body.GetPreviewId()) != sidecar.ToolIdDigits(previewId) ||
		!bytes.Equal(body.GetApprovalId(), approval) || body.GetRestoredCount() != restored || body.GetConflictCount() != conflicts {
		t.Fatal("the phone's signed restore record did not match the observed operation")
	}
}
