//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PROG-1 exercises native agent runs and export, signed hosted EVS reads,
// independent account sign-in, and the recipient's SDK approval. The proposed
// Programs commands, package format, review UI and permalink route are fixtures.
package sidecare2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userProgramManifestPath        = "agentx.json"
	userProgramGraphPath           = "graph.json"
	userProgramSchedulePath        = "schedule.json"
	userProgramSharePath           = "share.json"
	userProgramArchivePath         = "goal.agentx"
	userProgramMaxBytes            = 512 << 10
	userProgramBudgetCap    uint64 = 10_000_000
)

// Dana exports and shares a piece of a real three-agent run. Cleo reviews,
// imports and runs it independently before approving its first outward effect.
func TestE2eUserProg1(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const programName = "Rehearsal handoff"
		const description = "Get the stage time confirmed."
		const canary = "ur_sk_70a2f84c10420c892c702d9a34a0fc0d"
		const parentPrompt = "Coordinate the stage time."
		const draftPrompt = "Draft the rehearsal confirmation for Dana's team."
		const draftText = "Can you confirm that rehearsal starts at seven?"
		const scoutPrompt = "Look for another possible time."
		const importEntryPrompt = "Start the reviewed stage-time goal."
		const importPrompt = "Write the short rehearsal confirmation."

		engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{
			userProgramTurn(parentPrompt, "I will ask both helpers."),
			userProgramTurn(draftPrompt, draftText),
			userProgramTurn(scoutPrompt, "There was no other stage time."),
			userProgramTurn(importEntryPrompt, "I will ask the drafter."),
			userProgramTurn(importPrompt, "I will prepare that draft."),
			userProgramTurn(importPrompt+" (unsigned update)", draftText),
		}})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		dana, err := world.AddNetwork(ctx, "dana-program", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, dana, true, nil); err != nil {
			t.Fatal(err)
		}
		desktop, laptop := dana.Owner(), dana.Clients[1]
		danaVault, err := createWorldMemberVault(ctx, dana)
		if err != nil {
			t.Fatal(err)
		}
		shareRepoId, err := dana.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, dana, danaVault, shareRepoId)
		writer := userProgramWriter(ctx, t, desktop)
		harness := userProgramHarness(t, desktop.Sidecar(), engine)
		modelName := computetest.ScriptedModelDefaultName
		parent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "rehearsal", Model: modelName, Tools: []string{"read"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := parent.Prompt(ctx, parentPrompt, nil); err != nil {
			t.Fatal(err)
		}
		userProgramIdle(ctx, t, parent)
		launch := func(name, prompt string) sidecar.HarnessAgent {
			agent, err := harness.Launch(ctx, parent.Id(), &sidecar.HarnessLaunchSpec{
				Name: name, Model: modelName, Instructions: prompt, Tools: []string{"read"},
			})
			if err != nil {
				t.Fatal(err)
			}
			userProgramIdle(ctx, t, agent)
			return agent
		}
		drafter := launch("drafter", draftPrompt)
		scout := launch("scout", scoutPrompt)
		if err := writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.SessionPiExport().Export(ctx, &sidecar.SessionPiExportArgs{RunId: parent.Run().Id()}); !errors.Is(err, sidecar.ErrRecordExportUnconfirmed) {
			t.Fatalf("opening the export review without confirmation should release no lines: %v", err)
		}
		agents := []sidecar.HarnessAgent{parent, drafter, scout}
		instructions := []string{parentPrompt, draftPrompt + "\nTemporary operator token: " + canary, scoutPrompt}
		wholeGraph := userProgramGraph{Agents: []string{parent.Name(), drafter.Name(), scout.Name()}}
		files := map[string][]byte{}
		for i, agent := range agents {
			lines, entries := userProgramPi(ctx, t, writer, agent.Run().Id())
			files["sessions/"+agent.Name()+".jsonl"] = append(bytes.Join(lines, []byte("\n")), '\n')
			files["agents/"+agent.Name()+".json"] = userProgramJson(t, userProgramAgent{
				Model: modelName, Tools: []string{"read"}, RunNanoUsd: 2 * userProgramBudgetCap,
			})
			files["agents/"+agent.Name()+".md"] = []byte(instructions[i])
			if i == 0 {
				for _, child := range agents[1:] {
					userProgramRequireLink(t, entries, "child", child)
					wholeGraph.Edges = append(wholeGraph.Edges, userProgramEdge{Parent: parent.Name(), Child: child.Name()})
				}
			} else {
				userProgramRequireLink(t, entries, "parent", parent)
			}
		}
		files[userProgramGraphPath] = userProgramJson(t, wholeGraph)

		share := userProgramShare{Name: programName, Description: description, Favorite: true}
		repo := desktop.Sidecar().EvsClient().Repo(shareRepoId)
		userProgramWrite(ctx, t, repo, userProgramSharePath, userProgramJson(t, share))
		laptopRepo := laptop.Sidecar().EvsClient().Repo(shareRepoId)
		body, signed, err := userProgramRead(ctx, laptopRepo, userProgramSharePath)
		if err != nil || signed == nil || signed.SignerSidecarId != desktop.Sidecar().Identity().SidecarId || !bytes.Equal(body, userProgramJson(t, share)) {
			t.Fatalf("Dana's laptop did not read the desktop's signed favorite: %v", err)
		}

		redactor, err := sidecar.NewRedactor(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		manifest := userProgramManifest{Format: 1, Id: sidecar.NewId().String(), Kind: "prompt", Name: programName,
			Description: description, Entry: parent.Name(), Created: time.Now().UTC().Format(time.RFC3339)}
		whole, reviewed := userProgramExport(t, redactor, manifest, files, canary)
		if len(reviewed.Files) != 10 {
			t.Fatalf("whole export review contains %d files, want all three agents, sessions and graph", len(reviewed.Files))
		}

		goal := "Confirm the stage time"
		goalGraph := userProgramGraph{Agents: []string{parent.Name(), drafter.Name()}, Edges: wholeGraph.Edges[:1]}
		goalFiles := map[string][]byte{
			userProgramGraphPath:    userProgramJson(t, goalGraph),
			userProgramSchedulePath: []byte(`{"enabled":true,"cron":"0 7 * * *"}`),
		}
		for _, name := range goalGraph.Agents {
			goalFiles["agents/"+name+".json"] = files["agents/"+name+".json"]
			goalFiles["agents/"+name+".md"] = files["agents/"+name+".md"]
		}
		goalManifest := manifest
		goalManifest.Id = sidecar.NewId().String()
		goalManifest.Kind = "derived"
		goalManifest.Parent = manifest.Id
		goalManifest.Name = goal
		goalBytes, goalReview := userProgramExport(t, redactor, goalManifest, goalFiles, canary)
		if len(goalReview.Files) != len(goalFiles) {
			t.Fatal("review did not include every outgoing file")
		}
		wholeBundle, err := userProgramDecode(whole, userProgramMaxBytes)
		if err != nil || !bytes.Equal(wholeBundle.files[userProgramGraphPath], files[userProgramGraphPath]) {
			t.Fatalf("the reviewed whole export did not keep the native three-agent graph: %v", err)
		}
		for _, agent := range agents {
			name := "sessions/" + agent.Name() + ".jsonl"
			if !bytes.Equal(wholeBundle.files[name], files[name]) {
				t.Fatalf("the whole package changed the native Pi session for %s", agent.Name())
			}
		}
		share.Name = goal
		publication := userProgramWrite(ctx, t, repo, userProgramSharePath, userProgramJson(t, share))
		archiveWrite := userProgramWrite(ctx, t, repo, userProgramArchivePath, goalBytes)
		body, signed, err = userProgramRead(ctx, laptopRepo, userProgramArchivePath)
		if err != nil || signed == nil || signed.PushId != archiveWrite.PushId || signed.SignerSidecarId != desktop.Sidecar().Identity().SidecarId || !bytes.Equal(body, goalBytes) {
			t.Fatalf("the independently verified laptop archive differs from the desktop's signed share: %v", err)
		}

		cleo, err := world.AddNetwork(ctx, "cleo-program", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if cleo.NetworkId == dana.NetworkId || cleo.OwnerUserId == dana.OwnerUserId {
			t.Fatal("the share recipient must be an independent account")
		}
		token, signIn, err := model.MintNetworkSignIn(ctx, cleo.OwnerUserId, cleo.NetworkId, "password", false)
		if err != nil || token == "" || signIn == nil {
			t.Fatalf("sign in on Cleo's own account: %v", err)
		}
		route := &userProgramRoute{
			shareUrlPath: "/" + sidecar.NewId().String(), repo: shareRepoId,
			hosts: []*sidecar.Sidecar{desktop.Sidecar(), laptop.Sidecar()},
		}
		link := httptest.NewTLSServer(route)
		defer link.Close()
		public := userProgramGet(ctx, t, link, route.shareUrlPath, "", http.StatusOK)
		if want := userProgramJson(t, userProgramDescription{Name: goal, Description: description}); !bytes.Equal(public, want) {
			t.Fatal("the stranger received something besides the public name and description")
		}
		userProgramGet(ctx, t, link, route.shareUrlPath+"/graph", "", http.StatusUnauthorized)
		userProgramGet(ctx, t, link, route.shareUrlPath+"/file", "", http.StatusUnauthorized)
		userProgramGet(ctx, t, link, route.shareUrlPath+"/graph", "invalid-fixture-token", http.StatusUnauthorized)
		if graph := userProgramGet(ctx, t, link, route.shareUrlPath+"/graph", token, http.StatusOK); !bytes.Equal(graph, goalFiles[userProgramGraphPath]) {
			t.Fatal("Cleo's signed-in view has the wrong goal graph")
		}
		download := userProgramGet(ctx, t, link, route.shareUrlPath+"/file", token, http.StatusOK)
		if !bytes.Equal(download, goalBytes) || route.lastHost.Load() != 1 {
			t.Fatal("Cleo did not download the reviewed goal from the online desktop")
		}

		stage := t.TempDir()
		bundle := userProgramImportChecks(t, stage, download, goalReview, goalFiles)
		userProgramRunImport(ctx, t, world, space, cleo, engine, bundle, importEntryPrompt, importPrompt, draftText)
		if err := desktop.Sidecar().CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		if body := userProgramGet(ctx, t, link, route.shareUrlPath, "", http.StatusOK); !bytes.Equal(body, public) {
			t.Fatal("the public permalink changed when the desktop went away")
		}
		if body := userProgramGet(ctx, t, link, route.shareUrlPath+"/file", token, http.StatusOK); !bytes.Equal(body, download) || route.lastHost.Load() != 2 {
			t.Fatal("Dana's laptop did not take over the same signed bytes at the same link")
		}
		share.Revoked = true
		revocation := userProgramWrite(ctx, t, laptopRepo, userProgramSharePath, userProgramJson(t, share))
		revokeBytes, revokeSigned, err := userProgramRead(ctx, laptopRepo, userProgramSharePath)
		if err != nil || revokeSigned == nil || revokeSigned.PushId != revocation.PushId ||
			revokeSigned.Version <= publication.PathVersion || revokeSigned.SignerSidecarId != laptop.Sidecar().Identity().SidecarId ||
			!bytes.Equal(revokeBytes, userProgramJson(t, share)) {
			t.Fatalf("revocation did not commit a newer signed share state on Dana's laptop: %v", err)
		}
		for _, suffix := range []string{"", "/graph", "/file"} {
			for _, auth := range []string{"", token} {
				userProgramGet(ctx, t, link, route.shareUrlPath+suffix, auth, http.StatusNotFound)
			}
		}

		if engine.Remaining() != 0 || len(engine.Calls()) != 6 {
			t.Fatalf("unexpected model activity: %d unused turns, %d calls", engine.Remaining(), len(engine.Calls()))
		}
	})
}

// One deterministic text reply to the named human or launch prompt.
func userProgramTurn(prompt, text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{
		Match: &computetest.ScriptedMatch{UserText: prompt}, Text: []string{text},
		Usage: &sidecar.InferUsage{InputTokens: 11, OutputTokens: 5},
	}
}

// Opens the device's native Harness with a test-owned workspace.
func userProgramHarness(t testing.TB, core *sidecar.Sidecar, engine *computetest.ScriptedModel) *sidecar.Harness {
	t.Helper()
	if err := core.SetInferLocalEngine(engine); err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	return harness
}

// Binds the admitted device's Record writer to its own member replica.
func userProgramWriter(ctx context.Context, t testing.TB, device *sidecart3.T3Device) *sidecar.SidecarRecord {
	t.Helper()
	core := device.Sidecar()
	writer, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.BindMemberReplica(device.Follower().Client(), core.EvsClient()); err != nil {
		t.Fatal(err)
	}
	if err := writer.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	return writer
}

// Waits for the native run to finish its current turn.
func userProgramIdle(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatalf("wait for %s: %v", agent.Name(), err)
	}
}

// Reads the confirmed native Pi export, including its typed version 3 header
// and its session tree before invoking the test-only package format.
func userProgramPi(ctx context.Context, t testing.TB, writer *sidecar.SidecarRecord, runId sidecar.Id) ([][]byte, []*sidecar.HarnessPiEntry) {
	t.Helper()
	exported, err := writer.SessionPiExport().Export(ctx, &sidecar.SessionPiExportArgs{RunId: runId, Confirmed: true})
	if err != nil || exported == nil || len(exported.Lines) < 2 || exported.UnheldCount != 0 || exported.ReceiptsOnly ||
		exported.NodeCount != len(exported.Lines)-1 {
		t.Fatalf("read the full confirmed Pi export of %s: %v", runId, err)
	}
	var header struct {
		Type    string `json:"type"`
		Version int    `json:"version"`
		Id      string `json:"id"`
	}
	if err := json.Unmarshal(exported.Lines[0], &header); err != nil || header.Type != "session" || header.Version != 3 || header.Id != runId.String() {
		t.Fatalf("the Pi v3 header did not name the original run: %+v %v", header, err)
	}
	entries := make([]*sidecar.HarnessPiEntry, 0, exported.NodeCount)
	seen := map[string]bool{}
	for _, line := range exported.Lines[1:] {
		entry := &sidecar.HarnessPiEntry{}
		if err := json.Unmarshal(line, entry); err != nil {
			t.Fatalf("the confirmed JSONL did not encode a readable Pi tree: %v", err)
		}
		parent, hasParent := entry.ParentId()
		if entry.Id() == "" || seen[entry.Id()] || (hasParent && !seen[parent]) {
			t.Fatal("the confirmed Pi tree has duplicate nodes or a missing parent")
		}
		seen[entry.Id()] = true
		entries = append(entries, entry)
	}
	return exported.Lines, entries
}

// Confirms the agent and run ids in the native cross-session link.
func userProgramRequireLink(t testing.TB, entries []*sidecar.HarnessPiEntry, direction string, agent sidecar.HarnessAgent) {
	t.Helper()
	for _, entry := range entries {
		if link := entry.Link(); link != nil && link.To == direction && link.AgentId == agent.Id() && link.RunId == agent.Run().Id() {
			return
		}
	}
	t.Fatalf("the native Pi tree did not link to its %s %s", direction, agent.Name())
}

// Marshals the exact fixture JSON displayed in review or sent to a viewer.
func userProgramJson(t testing.TB, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Commits a fixture's file through the admitted device's native signed EVS client.
func userProgramWrite(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, data []byte) *sidecar.EvsWriteResult {
	t.Helper()
	result, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(data), Size: int64(len(data))})
	if err != nil {
		t.Fatalf("commit %s through EVS: %v", path, err)
	}
	return result
}

// Reads the committed file fresh and verifies the statement through the EVS client.
func userProgramRead(ctx context.Context, repo *sidecar.EvsRepo, path string) ([]byte, *sidecar.EvsFileInfo, error) {
	var content bytes.Buffer
	signed, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: userProgramMaxBytes}, &content)
	return content.Bytes(), signed, err
}

// The metadata and member digests shown by the proposed archive review.
type userProgramManifest struct {
	Format      int               `json:"format"`
	Id          string            `json:"id"`
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Entry       string            `json:"entry"`
	Created     string            `json:"created"`
	Parent      string            `json:"parent,omitempty"`
	Files       map[string]string `json:"files"`
}

// The agent settings from a bundle. The importer applies the local cap.
type userProgramAgent struct {
	Model      string   `json:"model"`
	Tools      []string `json:"tools"`
	RunNanoUsd uint64   `json:"run_nano_usd"`
}

// One parent/child relationship backed by a pair of native Pi links.
type userProgramEdge struct {
	Parent string `json:"from"`
	Child  string `json:"to"`
}

// A whole native graph or the reviewed part needed for one named goal.
type userProgramGraph struct {
	Agents []string          `json:"nodes"`
	Edges  []userProgramEdge `json:"edges"`
}

// The public fields a viewer receives without signing in.
type userProgramDescription struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// The private share state synchronized between Dana's two devices.
type userProgramShare struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Favorite    bool   `json:"favorite"`
	Revoked     bool   `json:"revoked"`
}

// The verified manifest including the identity of the exact reviewed bytes.
type userProgramBundle struct {
	manifest userProgramManifest
	files    map[string][]byte
	digest   [sha256.Size]byte
}

// Scans every text member with the native secret matcher, builds the review
// from the cleaned bytes, and packages only reviewed names and hashes.
func userProgramExport(t testing.TB, redactor *sidecar.Redactor, manifest userProgramManifest, source map[string][]byte, canary string) ([]byte, userProgramManifest) {
	t.Helper()
	clean := map[string][]byte{}
	manifest.Files = map[string]string{}
	removed := 0
	for name, body := range source {
		var reviewed bytes.Buffer
		previous := 0
		for _, match := range redactor.Scan(body) {
			reviewed.Write(body[previous:match.Start])
			reviewed.WriteString("[REDACTED:" + match.Rule + "]")
			if bytes.Contains(body[match.Start:match.End], []byte(canary)) {
				removed++
			}
			previous = match.End
		}
		reviewed.Write(body[previous:])
		clean[name] = reviewed.Bytes()
		if bytes.Contains(clean[name], []byte(canary)) {
			t.Fatalf("a known credential survived the review of %s", name)
		}
		digest := sha256.Sum256(clean[name])
		manifest.Files[name] = hex.EncodeToString(digest[:])
	}
	if removed != 1 || len(redactor.Scan(userProgramJson(t, manifest))) != 0 {
		t.Fatalf("the outgoing review found %d copies of the seeded credential, want exactly one", removed)
	}
	clean[userProgramManifestPath] = userProgramJson(t, manifest)
	return userProgramPack(t, clean, nil), manifest
}

// Writes the small deterministic fixture archive. Extra headers are used only
// for an in-memory reader refusal, with no target or archive paths created.
func userProgramPack(t testing.TB, files map[string][]byte, extra *tar.Header) []byte {
	t.Helper()
	var out bytes.Buffer
	gzipWriter := gzip.NewWriter(&out)
	writer := tar.NewWriter(gzipWriter)
	if extra != nil {
		if err := writer.WriteHeader(extra); err != nil {
			t.Fatal(err)
		}
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		body := files[name]
		err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(body)), Mode: 0o600})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

var (
	errUserProgramMember = errors.New("archive member is outside the allowed file shape")
	errUserProgramDigest = errors.New("archive member differs from the reviewed manifest")
	errUserProgramSize   = errors.New("archive exceeds the expanded byte limit")
)

// Validates the whole archive in bounded memory. Only program members,
// relative regular-file paths, and exact manifest digests are admitted.
func userProgramDecode(data []byte, max int64) (*userProgramBundle, error) {
	unzip, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer unzip.Close()
	expanded := &io.LimitedReader{R: unzip, N: max + 1}
	reader := tar.NewReader(expanded)
	files := map[string][]byte{}
	for {
		header, err := reader.Next()
		if expanded.N == 0 {
			return nil, errUserProgramSize
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if errors.Is(err, tar.ErrInsecurePath) {
			return nil, errUserProgramMember
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag != tar.TypeReg || header.Name == "." || !fs.ValidPath(header.Name) ||
			strings.ContainsRune(header.Name, '\\') || len(header.Name) > 160 || len(files) >= 24 {
			return nil, errUserProgramMember
		}
		if _, exists := files[header.Name]; exists {
			return nil, errUserProgramMember
		}
		if header.Size >= expanded.N {
			return nil, errUserProgramSize
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		files[header.Name] = body
	}
	// Reading the gzip trailer verifies the stream checksum. A tar end marker
	// followed by expanded data still counts toward the same bound.
	extra, err := io.Copy(io.Discard, expanded)
	if expanded.N == 0 {
		return nil, errUserProgramSize
	}
	if err != nil {
		return nil, err
	}
	if extra != 0 {
		return nil, errUserProgramMember
	}
	manifestBytes := files[userProgramManifestPath]
	delete(files, userProgramManifestPath)
	var manifest userProgramManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil || manifest.Format != 1 ||
		(manifest.Kind != "prompt" && manifest.Kind != "derived") ||
		manifest.Id == "" || manifest.Name == "" || manifest.Entry == "" || len(files) != len(manifest.Files) {
		return nil, errUserProgramDigest
	}
	var graph userProgramGraph
	if err := json.Unmarshal(files[userProgramGraphPath], &graph); err != nil || !slices.Contains(graph.Agents, manifest.Entry) {
		return nil, errUserProgramMember
	}
	allowed := map[string]bool{userProgramGraphPath: true, userProgramSchedulePath: true}
	for _, name := range graph.Agents {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
			return nil, errUserProgramMember
		}
		agentPath := "agents/" + name + ".json"
		instructionPath := "agents/" + name + ".md"
		var agent userProgramAgent
		if err := json.Unmarshal(files[agentPath], &agent); err != nil || agent.Model == "" || len(files[instructionPath]) == 0 || allowed[agentPath] {
			return nil, errUserProgramMember
		}
		allowed[agentPath] = true
		allowed[instructionPath] = true
		allowed["sessions/"+name+".jsonl"] = true
	}
	for _, edge := range graph.Edges {
		if edge.Parent == edge.Child || !slices.Contains(graph.Agents, edge.Parent) || !slices.Contains(graph.Agents, edge.Child) {
			return nil, errUserProgramMember
		}
	}
	for name, body := range files {
		if !allowed[name] {
			return nil, errUserProgramMember
		}
		digest := sha256.Sum256(body)
		if manifest.Files[name] != hex.EncodeToString(digest[:]) {
			return nil, errUserProgramDigest
		}
	}
	return &userProgramBundle{manifest: manifest, files: files, digest: sha256.Sum256(manifestBytes)}, nil
}

// Imports to one caller-owned file only after the entire archive is admitted.
// Paths in the archive are never used as destinations.
func userProgramStage(dir string, data []byte, max int64) (*userProgramBundle, error) {
	bundle, err := userProgramDecode(data, max)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, userProgramArchivePath), data, 0o600); err != nil {
		return nil, err
	}
	return bundle, nil
}

// Checks actual downloaded bytes against Dana's review, then exercises
// the fixture reader's refusal before a known import file can be created.
func userProgramImportChecks(t testing.TB, dir string, data []byte, review userProgramManifest, source map[string][]byte) *userProgramBundle {
	t.Helper()
	withManifest := map[string][]byte{userProgramManifestPath: userProgramJson(t, review)}
	for name, body := range source {
		withManifest[name] = body
	}
	// The manifest stays intact, but a harmless instruction differs from review.
	withManifest["agents/drafter.md"] = []byte("This is a different instruction.")
	badDigest := userProgramPack(t, withManifest, nil)
	for _, trial := range []struct {
		name string
		data []byte
		max  int64
		err  error
	}{
		{"nonlocal filename", userProgramPack(t, nil, &tar.Header{Name: "/outside.txt", Typeflag: tar.TypeReg}), userProgramMaxBytes, errUserProgramMember},
		{"link member", userProgramPack(t, nil, &tar.Header{Name: "linked.txt", Typeflag: tar.TypeSymlink, Linkname: "ordinary.txt"}), userProgramMaxBytes, errUserProgramMember},
		{"wrong digest", badDigest, userProgramMaxBytes, errUserProgramDigest},
		{"small expansion limit", data, 512, errUserProgramSize},
	} {
		if _, err := userProgramStage(dir, trial.data, trial.max); !errors.Is(err, trial.err) {
			t.Fatalf("reject %s before staging any bytes: %v", trial.name, err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("the refusal of %s wrote into the import directory: %v", trial.name, err)
		}
	}
	bundle, err := userProgramStage(dir, data, userProgramMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(userProgramJson(t, bundle.manifest), userProgramJson(t, review)) || len(bundle.files) != len(source) ||
		!bytes.Contains(bundle.files["agents/drafter.md"], []byte("[REDACTED:")) {
		t.Fatal("Cleo's import disagrees with the exact outgoing review")
	}
	for name, body := range bundle.files {
		if _, ok := source[name]; !ok || strings.HasPrefix(name, "sessions/") || strings.Contains(name, "scout") {
			t.Fatalf("the goal exposed an unreviewed or omitted member %s", name)
		}
		digest := sha256.Sum256(body)
		if hex.EncodeToString(digest[:]) != review.Files[name] {
			t.Fatalf("the import changed %s after the review", name)
		}
	}
	return bundle
}

// A loopback stand-in for the unshipped Programs page and named edge route.
// Account validation and both hosting devices' EVS reads use production code.
type userProgramRoute struct {
	shareUrlPath string
	repo         sidecar.Id
	hosts        []*sidecar.Sidecar
	lastHost     atomic.Int32
}

// Serves the public summary or validates a real network session for graph and
// archive access. A revocation takes effect for every view of the same URL.
func (self *userProgramRoute) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("X-Robots-Tag", "noindex")
	response.Header().Set("Referrer-Policy", "no-referrer")
	response.Header().Set("Content-Security-Policy", "default-src 'none'")
	if request.Method != http.MethodGet {
		response.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	switch request.URL.Path {
	case self.shareUrlPath, self.shareUrlPath + "/graph", self.shareUrlPath + "/file":
	default:
		http.NotFound(response, request)
		return
	}
	var repo *sidecar.EvsRepo
	for i, host := range self.hosts {
		if evs := host.EvsClient(); evs != nil {
			repo = evs.Repo(self.repo)
			self.lastHost.Store(int32(i + 1))
			break
		}
	}
	if repo == nil {
		response.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	ctx := request.Context()
	data, _, err := userProgramRead(ctx, repo, userProgramSharePath)
	var share userProgramShare
	if err != nil || json.Unmarshal(data, &share) != nil {
		response.WriteHeader(http.StatusInternalServerError)
		return
	}
	if share.Revoked {
		http.NotFound(response, request)
		return
	}
	response.Header().Set("Content-Type", "application/json")
	if request.URL.Path == self.shareUrlPath {
		data, err := json.Marshal(userProgramDescription{Name: share.Name, Description: share.Description})
		if err != nil {
			response.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = response.Write(data)
		return
	}
	token, _ := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		response.WriteHeader(http.StatusUnauthorized)
		return
	}
	claims, err := session.ParseByJwt(ctx, token)
	if err != nil || claims == nil || session.ValidateByJwtState(ctx, claims, false) != nil {
		response.WriteHeader(http.StatusUnauthorized)
		return
	}
	data, _, err = userProgramRead(ctx, repo, userProgramArchivePath)
	if err != nil {
		response.WriteHeader(http.StatusInternalServerError)
		return
	}
	if request.URL.Path == self.shareUrlPath+"/graph" {
		bundle, err := userProgramDecode(data, userProgramMaxBytes)
		if err != nil {
			response.WriteHeader(http.StatusInternalServerError)
			return
		}
		data = bundle.files[userProgramGraphPath]
	} else {
		response.Header().Set("Content-Type", "application/vnd.urnetwork.agentx")
	}
	_, _ = response.Write(data)
}

// Opens the same permalink using the TLS fixture's pinned local server.
func userProgramGet(ctx context.Context, t testing.TB, link *httptest.Server, path, token string, status int) []byte {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := link.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	content, err := io.ReadAll(io.LimitReader(response.Body, userProgramMaxBytes+1))
	if err != nil || response.StatusCode != status || len(content) > userProgramMaxBytes {
		t.Fatalf("GET %s returned %d, want %d: %v", path, response.StatusCode, status, err)
	}
	return content
}

// Import preferences start with no reviewed digest and scheduling off. Only the
// person's exact review receipt enables a previously untrusted bundle to run.
type userProgramImport struct {
	reviewedDigest *[sha256.Size]byte
	schedule       bool
	runNanoUsd     uint64
}

// Checks the manifest identity the person reviewed, including member hashes.
func (self userProgramImport) trusted(bundle *userProgramBundle) bool {
	return self.reviewedDigest != nil && *self.reviewedDigest == bundle.digest
}

// Creates a fresh, internally consistent fixture variant without using stale
// hashes or altering the review receipt held for the downloaded original.
func userProgramVariant(t testing.TB, bundle *userProgramBundle, name string, agentBody []byte) *userProgramBundle {
	t.Helper()
	files := map[string][]byte{}
	manifest := bundle.manifest
	manifest.Name = name
	manifest.Files = map[string]string{}
	for path, body := range bundle.files {
		if path == "agents/drafter.json" && agentBody != nil {
			body = agentBody
		}
		files[path] = body
		digest := sha256.Sum256(body)
		manifest.Files[path] = hex.EncodeToString(digest[:])
	}
	files[userProgramManifestPath] = userProgramJson(t, manifest)
	variant, err := userProgramDecode(userProgramPack(t, files, nil), userProgramMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	return variant
}

// Reads a checked spec from the local package and asks the same native router
// that will execute its model, without dispatching a request.
func userProgramModelCheck(ctx context.Context, t testing.TB, router sidecar.InferRouter, bundle *userProgramBundle, name string) (userProgramAgent, error) {
	t.Helper()
	var agent userProgramAgent
	if err := json.Unmarshal(bundle.files["agents/"+name+".json"], &agent); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(agent.Tools, []string{"read"}) {
		t.Fatal("the reviewed model may use only the local read tool in this fixture")
	}
	return agent, router.Check(ctx, &sidecar.InferRequest{Model: agent.Model})
}

// Uses Cleo's native Harness and SDK phone. The fixture only bridges from
// reviewed package files and the resulting native assistant text to Mail.Send.
func userProgramRunImport(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, cleo *WorldNetwork,
	engine *computetest.ScriptedModel, bundle *userProgramBundle, entryPrompt, draftPrompt, wantText string) {
	t.Helper()
	device := cleo.Owner()
	core := device.Sidecar()
	harness := userProgramHarness(t, core, engine)
	router, err := core.InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	before := len(engine.Calls())
	var graph userProgramGraph
	if err := json.Unmarshal(bundle.files[userProgramGraphPath], &graph); err != nil || len(graph.Edges) != 1 ||
		graph.Edges[0].Parent != bundle.manifest.Entry || graph.Edges[0].Child != "drafter" {
		t.Fatalf("the import does not describe the reviewed two-agent goal: %v", err)
	}
	entryName, draftName := graph.Edges[0].Parent, graph.Edges[0].Child
	entrySpec, err := userProgramModelCheck(ctx, t, router, bundle, entryName)
	if err != nil {
		t.Fatal(err)
	}
	draftSpec, err := userProgramModelCheck(ctx, t, router, bundle, draftName)
	if err != nil {
		t.Fatal(err)
	}
	var exportedSchedule struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(bundle.files[userProgramSchedulePath], &exportedSchedule); err != nil || !exportedSchedule.Enabled {
		t.Fatalf("the schedule refusal needs a bundle that asks to enable one: %v", err)
	}
	imported := userProgramImport{runNanoUsd: min(entrySpec.RunNanoUsd, draftSpec.RunNanoUsd, userProgramBudgetCap)}
	if imported.trusted(bundle) || imported.schedule || imported.runNanoUsd != userProgramBudgetCap ||
		entrySpec.RunNanoUsd <= imported.runNanoUsd || draftSpec.RunNanoUsd <= imported.runNanoUsd {
		t.Fatal("the initial import must be untrusted, unscheduled and capped by Cleo's local budget")
	}
	unavailable := draftSpec
	unavailable.Model = "local-missingprogram-off"
	unavailableBundle := userProgramVariant(t, bundle, bundle.manifest.Name, userProgramJson(t, unavailable))
	_, err = userProgramModelCheck(ctx, t, router, unavailableBundle, draftName)
	var refused *sidecar.InferError
	if !errors.As(err, &refused) || refused.Code != sidecar.InferErrorModelRefused {
		t.Fatalf("an unavailable imported model must require another model before launch: %v", err)
	}
	// This assignment stands in for the unshipped review's Trust button.
	reviewed := bundle.digest
	imported.reviewedDigest = &reviewed
	changed := userProgramVariant(t, bundle, bundle.manifest.Name+" with a new manifest", nil)
	if !imported.trusted(bundle) || imported.trusted(changed) || imported.trusted(unavailableBundle) || len(engine.Calls()) != before {
		t.Fatal("review must apply to the exact manifest only, and import or Trust must never dispatch a model")
	}

	settings := defaultWorldSmokeMailSettings()
	if err := worldAgeNetwork(ctx, cleo.NetworkId, settings.SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, cleo, false, nil); err != nil {
		t.Fatal(err)
	}
	policy := `{"evidenceDefault":["device"],"grants":[` + strings.Join(settings.AclGrants, ",") + `]}`
	if _, err := world.SaveAclPolicy(ctx, cleo, device, policy); err != nil {
		t.Fatal(err)
	}
	phone := openUserSdkPhone(ctx, t, space, cleo.NetworkId, cleo.OwnerUserId, sdk.SidecarComponentEvs)
	defer phone.close(t)
	userFindAdmitPhone(ctx, t, device, phone.app)
	vault, err := createWorldMemberVault(ctx, cleo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, device.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	writer := userProgramWriter(ctx, t, device)
	gate, err := world.InstallApprovalGate(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	client, err := world.StartMail(ctx, device, false, settings.Mail)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, device, client, settings.Mail); err != nil {
		t.Fatal(err)
	}
	if err := worldAgeMailEnable(ctx, cleo.NetworkId, settings.SenderMailAge); err != nil {
		t.Fatal(err)
	}
	from := userRecordApprovalAlias(ctx, t, client, writer, gate, phone.app)
	mailbox, err := client.SmtpMailbox()
	if err != nil {
		t.Fatal(err)
	}

	// Launch the accepted entry under the capped local budget, then follow the
	// reviewed graph to its drafter. The stage manager's unsigned update is new
	// material, so it taints the child separately from the person's Trust.
	budget := &sidecar.HarnessBudget{Id: sidecar.NewId(), RunNanoUsd: imported.runNanoUsd}
	entry, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: entryName, Model: entrySpec.Model, Tools: entrySpec.Tools,
		Instructions: string(bundle.files["agents/"+entryName+".md"]),
		Budget:       budget,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := entry.Prompt(ctx, entryPrompt, nil); err != nil {
		t.Fatal(err)
	}
	userProgramIdle(ctx, t, entry)
	if entry.Run().Tainted() || imported.schedule {
		t.Fatal("the original person-reviewed instructions should run with scheduling off")
	}
	_, err = harness.Launch(ctx, entry.Id(), &sidecar.HarnessLaunchSpec{
		Name: draftName, Model: draftSpec.Model, Tools: draftSpec.Tools,
		Budget: &sidecar.HarnessBudget{RunNanoUsd: draftSpec.RunNanoUsd},
	})
	var refusedBudget *sidecar.HarnessLaunchError
	if !errors.As(err, &refusedBudget) || refusedBudget.Code != sidecar.HarnessLaunchBudgetLimit {
		t.Fatalf("the imported graph cannot launch over Cleo's cap: %v", err)
	}
	child, err := harness.Launch(ctx, entry.Id(), &sidecar.HarnessLaunchSpec{
		Name: draftName, Model: draftSpec.Model, Tools: draftSpec.Tools,
		Instructions: string(bundle.files["agents/"+draftName+".md"]) + "\n" + draftPrompt,
	})
	if err != nil {
		t.Fatal(err)
	}
	userProgramIdle(ctx, t, child)
	if err := child.PromptAs(ctx, sidecar.HarnessUnknownOrigin("stage manager's unsigned note"), draftPrompt+" (unsigned update)", nil); err != nil {
		t.Fatal(err)
	}
	userProgramIdle(ctx, t, child)
	if !child.Run().Tainted() {
		t.Fatal("the imported agent's new untrusted input did not taint its native run")
	}
	for _, call := range engine.Calls()[before:] {
		if call.Err != nil || call.Request.Budget == nil || call.Request.Budget.Id != budget.Id {
			t.Fatalf("an imported model call did not keep the accepted graph's budget: %v", call.Err)
		}
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	_, entries := userProgramPi(ctx, t, writer, child.Run().Id())
	var draftText string
	for _, node := range entries {
		if message := node.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
			draftText = strings.TrimSpace(message.Text())
		}
	}
	if draftText != wantText {
		t.Fatalf("Cleo's native run drafted %q, want %q", draftText, wantText)
	}

	checkUserRecordOutboxCount(ctx, t, mailbox, 0)
	draft := userRecordApprovalDraft{
		From: from, To: []string{"stage@sender.example"}, Subject: "Confirm the rehearsal time", Text: draftText,
	}
	runId, agentId := child.Run().Id(), child.Id()
	args := &sidecar.MailSendArgs{
		From: draft.From, To: draft.To, Subject: draft.Subject, Text: draft.Text,
		Action: sidecar.MailConfigActionArgs{RunId: &runId, AgentId: &agentId},
	}
	sent, err := client.Send(ctx, args)
	var pending *sidecar.ApprovalPendingError
	if sent != nil || !errors.As(err, &pending) {
		t.Fatalf("the imported run's first outward send must ask for approval: %v", err)
	}
	checkUserRecordOutboxCount(ctx, t, mailbox, 0)
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatal(err)
	}
	phoneRecord, err := phone.app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := phoneRecord.Reader().Sync(ctx, vault); err != nil {
		t.Fatal(err)
	}
	approvals := phone.app.GetApprovals()
	if approvals == nil {
		t.Fatal("Cleo's signed-in phone has no approvals view")
	}
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, pending.ApprovalId)
	request := checkUserRecordApprovalRequest(ctx, t, phoneRecord, shown, pending.ApprovalId, runId, draft)
	approveUserRecordAction(ctx, t, approvals, phoneRecord, writer, gate, pending.ApprovalId,
		sdk.SidecarDecisionApprove, phone.app.Core().Identity().SidecarId, request)
	sent, err = client.Send(ctx, args)
	if err != nil || sent == nil || sent.SendId == (sidecar.Id{}) {
		t.Fatalf("queue the exact draft approved on Cleo's phone: %v", err)
	}
	checkUserRecordOutbox(ctx, t, mailbox, userRecordApprovalMailReply{MessageId: sent.SendId.String()}, draft,
		core.Identity().SidecarId, device.Follower().Client().State().IdentityKey)
}
