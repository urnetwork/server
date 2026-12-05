//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The retained history's read-only MCP preview through the hosted EVS block.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server/sidecart3"
)

const userStoreRetentionMcpTool = "evs_drop_preview"

// Compares the MCP preview with the separate app preview and verifies the
// durable ref, drop list, segments and history before any person signs a drop.
func checkUserStoreRetentionMcpPreview(ctx context.Context, t testing.TB, worker *evsConcurrencyWorker, clusterId string, repoId sidecar.Id,
	policyPin *bridge.AuthPin,
	admin *sidecart3.T3Device, adminClient *sidecar.EvsClient, reader *sidecar.Sidecar, readerClient *sidecar.EvsClient,
	appPreview *sdk.SidecarDropPreview, versions []userStoreRetentionVersion,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	adminSession, closeAdmin := openUserStoreRetentionMcp(ctx, t, admin.Sidecar(), admin.Settings, adminClient, repoId, policyPin, "retention-admin", true)
	defer closeAdmin()
	readerSession, closeReader := openUserStoreRetentionMcp(ctx, t, reader, admin.Settings, readerClient, repoId, policyPin, "retention-reader", false)
	defer closeReader()
	checkUserStoreRetentionMcpCatalog(ctx, t, adminSession)

	readerRepo := readerClient.Repo(repoId)
	refId, err := readerRepo.RefIdOf(ctx, sidecar.EvsMainRefName)
	if err != nil {
		t.Fatalf("resolve the independent reader's ref: %v", err)
	}
	cluster, err := worker.host.Blobs.Cluster(clusterId)
	if err != nil {
		t.Fatal(err)
	}
	settings := evsservice.DefaultEvsSettings()
	settings.InstanceFormat = sidecar.EvsRepoFormat2
	headStore := evsservice.NewHeadStore(worker.host.ClockOrReal(), nil, nil, settings, sidecar.NewNoopLogger())
	lastWrite := versions[len(versions)-1].written
	snapshot := func() [sha256.Size]byte {
		drops, err := readerRepo.Drops(ctx, &sidecar.EvsDropsArgs{})
		if err != nil || len(drops) != 0 {
			t.Fatalf("the independent drop list before confirmation: %d drops, %v", len(drops), err)
		}
		stored, err := headStore.ReadCluster(ctx, cluster, repoId, refId)
		if err != nil || stored == nil || stored.Head == nil || stored.Version() != lastWrite.Version ||
			!bytes.Equal(stored.Head.GetPushId(), lastWrite.PushId.Bytes()) {
			t.Fatalf("the stored ref before confirmation does not name the last acknowledged write: %v", err)
		}
		chain, err := sidecar.EvsChainFromBytes(stored.Head.GetChain())
		if err != nil {
			t.Fatalf("read the stored ref chain: %v", err)
		}
		pin, ok := readerClient.RefHead(repoId, refId)
		if !ok || pin.Head.GetVersion() != lastWrite.Version || !bytes.Equal(pin.Head.GetChain(), chain[:]) {
			t.Fatal("the independent reader's verified pin and the stored ref chain disagree")
		}
		return chain
	}
	beforeChain := snapshot()
	segments := userStoreRetentionSegments(ctx, t, worker.host, repoId)
	if len(segments) == 0 {
		t.Fatal("the retained history has no immutable segments to compare")
	}
	call := &mcpclient.CallToolParams{
		Name:      userStoreRetentionMcpTool,
		Arguments: map[string]any{"repo": repoId.String(), "path": appPreview.ConfirmPath},
	}
	reply, err := adminSession.CallTool(ctx, call)
	checkUserStoreRetentionMcpReply(t, repoId, appPreview, reply, err)

	refused, err := readerSession.CallTool(ctx, call)
	code, retryable, ok := mcp.McpErrorCode(err)
	var policyError *jsonrpc.Error
	if refused != nil || !ok || code != mcp.McpCodeRefused || retryable || !errors.As(err, &policyError) ||
		policyError.Message != "the network's policy does not allow this call for this sidecar" {
		t.Fatalf("the enrolled non-admin did not receive the MCP policy refusal: %v", err)
	}
	for _, version := range versions {
		info := userStoreRetentionRead(ctx, t, readerRepo, version, admin.Sidecar().Identity().SidecarId)
		if info.CommitVersion != version.written.Version || info.HeadVersion != lastWrite.Version || info.Drop != nil {
			t.Fatalf("preview changed the independent read of %s version %d", version.path, version.written.PathVersion)
		}
	}
	if afterChain := snapshot(); beforeChain != afterChain {
		t.Fatal("preview changed the durable ref chain")
	}
	if !maps.Equal(segments, userStoreRetentionSegments(ctx, t, worker.host, repoId)) {
		t.Fatal("preview changed the immutable segments")
	}
	t.Logf("MCP matched the app's %d-version dry run, refused the non-admin and left all %d independently read versions and the durable drop list intact",
		appPreview.VersionCount, len(versions))
}

// Runs the stock MCP catalog over a private pipe bound to one enrolled device.
// The signed policy and hosted EVS calls use that device's actual projection.
func openUserStoreRetentionMcp(ctx context.Context, t testing.TB, running *sidecar.Sidecar, settings *sidecar.SidecarSettings,
	evs *sidecar.EvsClient, repoId sidecar.Id, policyPin *bridge.AuthPin, label string, wantAdmin bool,
) (*mcpclient.ClientSession, func()) {
	t.Helper()
	identity := running.Identity()
	follower := running.ConfigFollower()
	if identity == nil || follower == nil || follower.Client() == nil {
		t.Fatalf("the %s device has no verified config follower", label)
	}
	client := follower.Client()
	verified, err := client.WaitFor(ctx, policyPin.GetVersion())
	if err != nil || verified == nil || !verified.OnChain(policyPin) {
		t.Fatalf("the %s device did not verify the signed policy at %d: %v", label, policyPin.GetVersion(), err)
	}
	var engine *sidecar.AclEngine
	awaitPassiveVaultT3(t, ctx, "the "+label+" device's installed repo policy", func(context.Context) (bool, error) {
		engine, _ = follower.StandingPolicy()
		if engine == nil {
			return false, nil
		}
		acl := engine.State()
		if acl == nil || acl.Pin().GetVersion() < policyPin.GetVersion() {
			return false, nil
		}
		state := client.State()
		if state == nil || !state.OnChain(acl.Pin()) || !acl.HasDocument() {
			return false, fmt.Errorf("the policy installed at %d does not hold the verified ACL document", acl.Pin().GetVersion())
		}
		access := acl.EvsAccess(sidecar.AclSidecarSubject(identity.SidecarId), repoId, sidecar.AclTokenAudienceEvs, settings.ClockOrReal().Now())
		read, admin := access.Rights.Has(sidecar.AclEvsRead), access.Rights.Has(sidecar.AclEvsAdmin)
		if !read || admin != wantAdmin {
			return false, fmt.Errorf("the signed policy at %d grants read=%t and admin=%t, want read=true and admin=%t", acl.Pin().GetVersion(), read, admin, wantAdmin)
		}
		return true, nil
	})
	daemon := &agentsMcpDaemon{networkId: identity.NetworkId, network: mcp.McpEvsNetworkOf(running, engine, evs)}
	server := mcp.NewMcpServer(daemon, mcp.NewMcpServerSettings(settings, sidecar.Version))
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	serverConn, clientConn := net.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer serverConn.Close()
		_ = server.Serve(ctx, &sidecar.DaemonHello{
			Mode: sidecar.DaemonModeMcp, Version: sidecar.Version, Harness: "retention-fixture", Agent: label,
		}, serverConn)
	}()
	mcpClient := mcpclient.NewClient(&mcpclient.Implementation{Name: label, Version: "1"}, nil)
	session, err := mcpClient.Connect(ctx, &mcpclient.IOTransport{Reader: clientConn, Writer: clientConn}, nil)
	closeSession := func() {
		clientConn.Close()
		if session != nil {
			session.Close()
		}
		<-served
	}
	if err != nil {
		closeSession()
		t.Fatalf("connect the %s MCP session: %v", label, err)
	}
	return session, closeSession
}

// The installed catalog advertises exactly one history-drop tool, a read-only preview.
func checkUserStoreRetentionMcpCatalog(ctx context.Context, t testing.TB, session *mcpclient.ClientSession) {
	t.Helper()
	var cursor string
	var previews int
	for range 16 {
		page, err := session.ListTools(ctx, &mcpclient.ListToolsParams{Cursor: cursor})
		if err != nil || page == nil {
			t.Fatalf("list installed MCP tools: %v", err)
		}
		for _, tool := range page.Tools {
			if !strings.Contains(tool.Name, "drop") {
				continue
			}
			if tool.Name != userStoreRetentionMcpTool || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint ||
				tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
				t.Fatalf("the MCP catalog contains an unexpected history-drop tool %q", tool.Name)
			}
			previews++
		}
		if page.NextCursor == "" {
			if previews != 1 {
				t.Fatalf("the MCP catalog listed %d history previews", previews)
			}
			return
		}
		if page.NextCursor == cursor {
			t.Fatal("the MCP tool list stopped advancing")
		}
		cursor = page.NextCursor
	}
	t.Fatal("the MCP tool list did not finish")
}

// Checks the live MCP envelope and dry-run counts against the SDK's separate preview.
func checkUserStoreRetentionMcpReply(t testing.TB, repoId sidecar.Id, appPreview *sdk.SidecarDropPreview, reply *mcpclient.CallToolResult, err error) {
	t.Helper()
	if err != nil || reply == nil || reply.IsError {
		t.Fatalf("the repo-admin MCP preview failed: %v", err)
	}
	encoded, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Source    string `json:"source"`
		Truncated bool   `json:"truncated"`
		Data      struct {
			PreviewId   string `json:"preview_id"`
			Versions    int64  `json:"versions"`
			FreesBytes  int64  `json:"frees_bytes"`
			SharedBytes int64  `json:"shared_bytes"`
			InlineBytes int64  `json:"inline_bytes"`
			Young       int64  `json:"young"`
			ListMatch   bool   `json:"list_match"`
		} `json:"data"`
	}
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		t.Fatalf("decode the MCP preview: %v", err)
	}
	preview := envelope.Data
	idBytes, err := hex.DecodeString(preview.PreviewId)
	if err != nil {
		t.Fatalf("decode the MCP preview id: %v", err)
	}
	previewId, err := sidecar.IdFromBytes(idBytes)
	if err != nil || previewId == (sidecar.Id{}) || envelope.Source != "evs:"+repoId.String() || envelope.Truncated || !preview.ListMatch {
		t.Fatalf("the MCP response lacks a complete matched EVS preview: %v", err)
	}
	if preview.Versions != appPreview.VersionCount || preview.FreesBytes != appPreview.FreedBytes ||
		preview.SharedBytes != appPreview.SharedBytes || preview.InlineBytes != appPreview.InlineBytes || preview.Young != appPreview.YoungBytes ||
		preview.FreesBytes+preview.SharedBytes+preview.InlineBytes+preview.Young <= 0 {
		t.Fatalf("the MCP dry run differs from the app's history and byte counts: %+v", preview)
	}
}
