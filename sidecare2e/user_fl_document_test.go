//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FL-4 reads a signed file and its current index hit through each session's relay.
package sidecare2e

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
)

// One document and the same two calls for it, whichever session makes them.
type userFlDocument struct {
	networkId sidecar.Id
	repoId    sidecar.Id
	signerId  sidecar.Id
	text      string
	write     *sidecar.EvsWriteResult
	read      *userFlToolCall
	search    *userFlToolCall
	// The same file as a resource.
	resource string
	// What a hit says found it, and how the search covered the file's repo.
	source string
	state  string
}

// The laptop, which runs the relay, writes the file in a repo of its own, and
// only this new repo is searched. On a hosted store the laptop indexes the
// file's words. An index needs storage format 2, which a store a device holds
// takes only once its owner turns it on (SidecarStorageSettings.Format2, and
// no command does), so there ur finds the file by its name (DESIGN 11.14's
// off row).
func (self *userFlPlace) newDocument(t testing.TB, ctx context.Context, text string) *userFlDocument {
	t.Helper()
	laptop := self.member.devices[0]
	repoId := self.share(t, ctx)
	running := laptop.Sidecar()
	writer := running.EvsClient()
	indexed := laptop.t3 != nil
	if indexed {
		awaitPassiveVaultT3(t, ctx, "the signed index format", func(context.Context) (bool, error) {
			return writer.Format2Admitted(), nil
		})
		// an app binds both itself, as its replica opens
		if err := running.BindSearchWrites(writer); err != nil {
			t.Fatal(err)
		}
		running.BindMemberSearch(ctx, laptop.t3.EvsClient)
	}
	const path = "room.txt"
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
	query, source, state := "room", "content", sidecar.SearchExcludedUnbuilt
	if indexed {
		query, source, state = "harpsichord", "index", "searched"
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
	}
	return &userFlDocument{
		source: source, state: state,
		networkId: self.networkId, repoId: repoId, signerId: signerId, text: text, write: write,
		resource: mcp.McpEvsUri(repoId, path),
		read:     &userFlToolCall{name: "evs_read", args: map[string]any{"repo": repoId.String(), "path": path}},
		search: &userFlToolCall{name: "search", args: map[string]any{
			"query": query, "scope": "repo", "repos": []string{repoId.String()}, "latest": true, "verify": "local", "wait_ms": 3000,
		}},
	}
}

// A credential refusal, a miss, an incomplete index or a hit for another ref all fail the positive control.
func (self *userFlDocument) check(t testing.TB, session *userFlSession) {
	t.Helper()
	var read struct {
		Trust mcp.McpTrust
		Data  struct {
			Content  string
			Version  uint64
			SignerId string `json:"signer_id"`
		}
	}
	session.toolAnswer(t, self.read, &read)
	if read.Trust != mcp.McpTrustOwn || read.Data.Content != self.text || read.Data.Version != self.write.PathVersion || read.Data.SignerId != self.signerId.String() {
		t.Fatal("the enrolled device's signed file is missing")
	}
	var search struct{ Data sidecar.SearchToolResult }
	session.toolAnswer(t, self.search, &search)
	result := &search.Data
	if !result.Status.Complete || result.Status.TooBroad || len(result.Hits) != 1 {
		t.Fatalf("the search yielded %d hits of the file, %+v, over %s", len(result.Hits), result.Status, userFlCoverage(result))
	}
	hit := result.Hits[0]
	if hit == nil || hit.Stub || hit.Network != self.networkId.String() || hit.RepoId != self.repoId.String() ||
		hit.Ref == "" || hit.Source != self.source || hit.Indexer != "" || hit.Match != "confirmed" || hit.Version != self.write.PathVersion ||
		hit.Open == nil || hit.Open.Tool != "evs_read" || hit.Open.Arguments["path"] != self.read.args["path"] || len(hit.Doc.Key) != 32 {
		t.Fatalf("the search hit did not open the same verified local version: %+v", hit)
	}
	for _, row := range result.Coverage {
		if row != nil && row.RepoId == hit.RepoId && row.RefId == hit.Ref && row.State == self.state &&
			(self.source != "index" || row.IndexedThrough >= self.write.Version) {
			return
		}
	}
	t.Fatalf("the delivered search hit had no matching coverage: %s", userFlCoverage(result))
}

// How a search covered each repo, for a failure to explain itself.
func userFlCoverage(result *sidecar.SearchToolResult) string {
	rows := []string{}
	for _, row := range result.Coverage {
		if row != nil {
			rows = append(rows, fmt.Sprintf("%+v", *row))
		}
	}
	return strings.Join(rows, "; ")
}

// The ordinary W grant still works without a gateway handle. Verify the
// committed push on the person's other device. Where another device holds the
// store, a write made behind a change that still waits for the holder (the
// session's own record, here) is queued under a queue_id, and has its version
// once it is delivered (D-MCP-36).
func (self *userFlPlace) checkWrite(t testing.TB, ctx context.Context, session *userFlSession) {
	t.Helper()
	repoId := self.share(t, ctx)
	const path = "notes.txt"
	const text = "The rehearsal starts just after noon."
	var wrote struct {
		Data struct {
			Status     string
			Version    uint64
			PushId     string `json:"push_id"`
			QueueId    string `json:"queue_id"`
			QueueCount int    `json:"queue_count"`
		}
	}
	session.toolAnswer(t, &userFlToolCall{name: "evs_write", args: map[string]any{
		"repo": repoId.String(), "path": path, "content": text, "base_version": 0,
	}}, &wrote)
	id, laptop := wrote.Data.PushId, self.member.devices[0]
	queued := laptop.t3 == nil && wrote.Data.Status == "queued" && wrote.Data.PushId == "" && wrote.Data.Version == 0 && 0 < wrote.Data.QueueCount
	if queued {
		id = wrote.Data.QueueId
	}
	changeId, err := sidecar.ParseId(id)
	if err != nil || changeId == (sidecar.Id{}) || !queued && (wrote.Data.Status != "written" || wrote.Data.Version != 1) {
		t.Fatalf("the read floor interfered with an authorized independent write: %+v", wrote.Data)
	}
	signerId := laptop.Sidecar().Identity().SidecarId
	reader := self.member.devices[1].Sidecar().EvsClient().Repo(repoId)
	var body strings.Builder
	var info *sidecar.EvsFileInfo
	read := func() error {
		body.Reset()
		info, err = reader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
		return err
	}
	if queued {
		userRecoveryWait(ctx, t, "the queued write on the other device", func() (bool, error) {
			err := read()
			return err == nil, err
		})
	} else if err := read(); err != nil {
		t.Fatalf("read the independent write: %v", err)
	}
	if info == nil || !queued && info.PushId != changeId || info.Version != 1 || info.SignerSidecarId != signerId || body.String() != text {
		t.Fatalf("the other device reads another write: %+v, %q", info, body.String())
	}
}
