//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FL-4 reads a signed file, its current index hit and a mail message through the same running relay.
package sidecare2e

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
)

// The same arguments are used before binding a process, on the gateway and after revocation.
type userFlDocument struct {
	networkId sidecar.Id
	repoId    sidecar.Id
	signerId  sidecar.Id
	text      string
	write     *sidecar.EvsWriteResult
	read      map[string]any
	search    map[string]any
}

// The writer and local indexer belong to the enrolled device running the relay. Only this new repo is searched.
func newUserFlDocument(t testing.TB, ctx context.Context, world *World, network *WorldNetwork) *userFlDocument {
	t.Helper()
	owner := network.Owner()
	repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, repoId)
	writer, err := owner.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the signed index format", func(context.Context) (bool, error) {
		return writer.Format2Admitted(), nil
	})
	running := owner.Sidecar()
	if err := running.BindSearchWrites(writer); err != nil {
		t.Fatal(err)
	}
	const path = "room.txt"
	const text = "Harpsichord rehearsal in the east hall"
	repo := writer.Repo(repoId)
	write, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
		Path: path, Content: strings.NewReader(text), Size: int64(len(text)), Versioning: sidecar.EvsVersioningOn,
	})
	if err != nil || write == nil || write.PathVersion == 0 {
		t.Fatalf("publish the private document: %v", err)
	}
	signerId := running.Identity().SidecarId
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, io.Discard)
	if err != nil || info == nil || info.CommitVersion != write.Version || info.Version != write.PathVersion ||
		info.SignerSidecarId != signerId || info.PushId != write.PushId {
		t.Fatalf("verify the private document: %v", err)
	}
	running.BindMemberSearch(ctx, owner.EvsClient)
	running.SetSearchConditions(true, true, false)
	running.SetSearchForeground(true)
	window, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := running.RunSearchBackgroundSync(window); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the private signed index", func(context.Context) (bool, error) {
		status, err := running.GetSearchStatus(&repoId)
		return status != nil && status.IndexOn && status.FormatSupported && status.Uncovered == 0 && len(status.Excluded) == 0, err
	})
	return &userFlDocument{
		networkId: network.NetworkId, repoId: repoId, signerId: signerId, text: text, write: write,
		read: map[string]any{"repo": repoId.String(), "path": path},
		search: map[string]any{
			"query": "harpsichord", "scope": "repo", "repos": []string{repoId.String()}, "latest": true, "verify": "local", "wait_ms": 3000,
		},
	}
}

// A credential refusal, a miss, an incomplete index or a hit for another ref all fail the positive control.
func (self *userFlDocument) check(t testing.TB, ctx context.Context, session *userEnc3McpRelay, other string) {
	t.Helper()
	var read struct {
		Trust mcp.McpTrust
		Data  struct {
			Content  string
			Version  uint64
			SignerId string `json:"signer_id"`
		}
	}
	userEnc3McpResult(ctx, t, session, "evs_read", self.read, other, &read)
	if read.Trust != mcp.McpTrustOwn || read.Data.Content != self.text || read.Data.Version != self.write.PathVersion || read.Data.SignerId != self.signerId.String() {
		t.Fatal("the enrolled device's signed file is missing")
	}
	var search struct{ Data sidecar.SearchToolResult }
	userEnc3McpResult(ctx, t, session, "search", self.search, other, &search)
	result := &search.Data
	if !result.Status.Complete || result.Status.TooBroad || len(result.Hits) != 1 {
		t.Fatal("the signed search did not yield one hit")
	}
	hit := result.Hits[0]
	if hit == nil || hit.Stub || hit.Network != self.networkId.String() || hit.RepoId != self.repoId.String() ||
		hit.Ref == "" || hit.Source != "index" || hit.Indexer != "" || hit.Match != "confirmed" || hit.Version != self.write.PathVersion ||
		hit.Open == nil || hit.Open.Tool != "evs_read" || hit.Open.Arguments["path"] != self.read["path"] || len(hit.Doc.Key) != 32 {
		t.Fatal("the search hit did not open the same verified local version")
	}
	for _, row := range result.Coverage {
		if row != nil && row.RepoId == hit.RepoId && row.RefId == hit.Ref && row.State == "searched" && row.IndexedThrough >= self.write.Version {
			return
		}
	}
	t.Fatal("the delivered search hit had no matching signed coverage")
}

// The ordinary W grant still works without a gateway handle. Verify the committed push on the other admitted device.
func checkUserFlWrite(t testing.TB, ctx context.Context, world *World, session *userEnc3McpRelay, network *WorldNetwork, other string) {
	t.Helper()
	repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, repoId)
	const path = "notes.txt"
	const text = "The rehearsal starts just after noon."
	var wrote struct {
		Data struct {
			Status  string
			Version uint64
			PushId  string `json:"push_id"`
		}
	}
	userEnc3McpResult(ctx, t, session, "evs_write", map[string]any{
		"repo": repoId.String(), "path": path, "content": text, "base_version": 0,
	}, other, &wrote)
	pushId, err := sidecar.ParseId(wrote.Data.PushId)
	if err != nil || pushId == (sidecar.Id{}) || wrote.Data.Status != "written" || wrote.Data.Version != 1 {
		t.Fatal("the read floor interfered with an authorized independent write")
	}
	evs, err := network.Clients[1].EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	var body strings.Builder
	info, err := evs.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	if err != nil || info == nil || info.PushId != pushId || info.Version != wrote.Data.Version || body.String() != text {
		t.Fatalf("verify the independent write: %v", err)
	}
}
