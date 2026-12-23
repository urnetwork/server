//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What FILE-6 to FILE-11 share: one person's laptop, whose terminal finds, opens and redacts as ur daemon answers it,
// their phone, a shared repo whose saves carry the names index, a folder of their own the laptop watches, and the checks
// 10.3 closes each case with.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a case's world is made with.
type userFileReachArgs struct {
	caseId string
	// The person's network name.
	name string
	// Why the case proves nothing with each check of the close it leaves out, beside the money one.
	leftOut map[sidecartest.CaseCheck]string
	// Adjusts the world before it starts, nil for nothing.
	configure func(settings *userToolWorldSettings)
}

// A person's laptop and phone while a case runs.
type userFileReach struct {
	*userToolWorld
	closing *caseClose
	// The laptop's files client, whose saves carry the repo's index.
	writer *sidecar.EvsClient
}

// Runs a case in its world, reads the laptop's last run on the phone, and closes it.
func runUserFileReach(t *testing.T, args *userFileReachArgs, run func(ctx context.Context, t testing.TB, reach *userFileReach)) {
	t.Helper()
	qualification := readUserToolQualification(t, args.caseId)
	closing := newCaseClose(t, args.caseId, nil)
	closing.leaveOut("the case's models are the laptop's own and no step of it spends", sidecartest.CaseCheckMoney)
	for check, reason := range args.leftOut {
		closing.leaveOut(reason, check)
	}
	if err := closing.Surprises().Expect("a device ends a session it turns out not to need, one that was still opening logs so at either end", sidecartest.CaseSurpriseError,
		`\] \[tls\]`+caseRedisId+` (client|server) c=false `+caseRedisId+` completeHandshake failed: context canceled$`, 0, 4); err != nil {
		t.Fatal(err)
	}
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.ConfigureWorld, settings.DeskMethods = args.name, closing.join, userFileReachMethods
	if args.configure != nil {
		args.configure(settings)
	}
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		reach := &userFileReach{userToolWorld: world, closing: closing, writer: openUserFileWriter(ctx, t, world.desk.device)}
		// a turn that wrote a page leaves a memory, which a later prompt of like words begins with; a tainted run leaves none
		world.desk.model.own = []string{"memory"}
		run(ctx, t, reach)
		world.readLastRun(ctx, t, qualification)
		closing.finish(ctx, t)
		qualification.hold()
	})
}

// Runs the loop of the laptop's record, as ur daemon does: each push of what Dana says and does there is read back, and
// is history to her finds from then on. The world's desk only pushes it.
func (self *userFileReach) keepHistory(t testing.TB) {
	t.Helper()
	remove, err := self.desk.core.AddComponent(sidecar.NewRecordComponent(self.desk.record))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
}

// The methods behind ur find, ur rg, ur open and ur redact, as ur daemon registers them.
func userFileReachMethods(device *sidecart3.T3Device) []*sidecar.DaemonMethod {
	core := device.Sidecar()
	hosted := func() []sidecar.DaemonNetwork {
		return []sidecar.DaemonNetwork{{NetworkId: core.Identity().NetworkId, Sidecar: core}}
	}
	return slices.Concat(
		[]*sidecar.DaemonMethod{sidecar.DaemonFileFindMethod(), sidecar.DaemonRgMethod(), sidecar.DaemonSidecarEnrollmentMethod()},
		sidecar.DaemonFileEditorMethods(hosted),
		sidecar.RedactionsDaemonMethods(func(ctx context.Context, call *sidecar.DaemonCall) bool {
			return core.HarnessAncestor(ctx, int(call.Hello.PeerPid))
		}),
	)
}

// The files client of a device, admitted to write and with the index writer ur daemon installs on it.
func openUserFileWriter(ctx context.Context, t testing.TB, device *sidecart3.T3Device) *sidecar.EvsClient {
	t.Helper()
	writer, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, device.Name+"'s format-2 admission", func(context.Context) (bool, error) {
		return writer.Format2Admitted(), nil
	})
	if err := device.Sidecar().BindSearchWrites(writer); err != nil {
		t.Fatal(err)
	}
	return writer
}

// A repo the person and their devices share.
type userFileRepo struct {
	id    sidecar.Id
	appId *sdk.Id
	// As ur names it.
	remote string
	repo   *sidecar.EvsRepo
}

// Makes a repo in the phone's app and opens it on the laptop.
func (self *userFileReach) addRepo(ctx context.Context, t testing.TB, name string) *userFileRepo {
	t.Helper()
	appId := userStoreCreateRepo(ctx, t, self.network, self.phone.app.GetEvs(), name)
	userStoreCatchUp(ctx, t, self.phone)
	repoId := userDayRepoId(t, appId)
	awaitWorldRepoKeys(t, ctx, self.World, self.network, repoId)
	return &userFileRepo{id: repoId, appId: appId, remote: userFileRemote(t, self.desk.core, self.writer, repoId), repo: self.writer.Repo(repoId)}
}

// How core's person names repoId, as its finds print it.
func userFileRemote(t testing.TB, core *sidecar.Sidecar, client *sidecar.EvsClient, repoId sidecar.Id) string {
	t.Helper()
	remote := core.EvsRepoRemotes(client, map[sidecar.Id]protocol.RepoKind{repoId: protocol.RepoKind_REPO_KIND_GENERAL})[repoId]
	if remote.Url == "" {
		t.Fatal("the laptop names no address for its repo")
	}
	return remote.Url
}

// What the phone calls a file of the repo, by the label its app has read.
func (self *userFileReach) phoneUrl(ctx context.Context, t testing.TB, repo *userFileRepo, path string) string {
	t.Helper()
	core := self.phone.app.Core()
	awaitUserFilePhoneLabel(ctx, t, core)
	return userFileRemote(t, core, core.EvsClient(), repo.id) + "/" + path
}

// Waits for the label a phone's app reads from api at its first client generation: from then on it names each repo by it,
// and by the network's id before.
func awaitUserFilePhoneLabel(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	table, err := core.NetworkLabels()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the phone to know its network's label", func(context.Context) (bool, error) {
		for _, row := range table.Networks() {
			if row.NetworkId == core.Identity().NetworkId && row.Label != "" {
				return true, nil
			}
		}
		return false, nil
	})
}

// Saves a file, answering the save.
func (self *userFileRepo) save(ctx context.Context, t testing.TB, path, text string) *sidecar.EvsWriteResult {
	t.Helper()
	wrote, err := self.repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))})
	if err != nil {
		t.Fatalf("save %s: %v", path, err)
	}
	return wrote
}

// How the repo names path.
func (self *userFileRepo) url(path string) string { return self.remote + "/" + path }

// The person's own folder on the laptop, holding files by their paths, once the laptop's index of its names stands.
func (self *userFileReach) watchFolder(ctx context.Context, t testing.TB, name string, files map[string]string) string {
	t.Helper()
	folder := filepath.Join(self.desk.cli.home, name)
	for path, text := range files {
		writeUserFile(t, filepath.Join(folder, path), text)
	}
	if err := self.desk.core.WatchFilePaths(folder, self.desk.cli.home, watchUserFileFolder); err != nil {
		t.Fatalf("watch %s: %v", name, err)
	}
	t.Cleanup(func() { self.desk.core.UnwatchFileFolder(folder) })
	awaitPassiveVaultT3(t, ctx, "the laptop's index of ~/"+name, func(context.Context) (bool, error) {
		ids := self.desk.core.FileFolderIds(folder)
		for path := range files {
			if _, held := ids[path]; !held {
				return false, nil
			}
		}
		return true, nil
	})
	return folder
}

// Writes a file and the folders above it.
func writeUserFile(t testing.TB, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// What an app's person finds, and what the find says it did not search.
func findUserFiles(t testing.TB, app *sdk.Sidecar, request map[string]any) *sidecar.FileFindResult {
	t.Helper()
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	files := app.Files()
	if files == nil {
		t.Fatal("the app has no files")
	}
	answer, err := files.Find(string(encoded))
	if err != nil {
		t.Fatalf("find %s in the app: %v", encoded, err)
	}
	found := &sidecar.FileFindResult{}
	if err := json.Unmarshal([]byte(answer), found); err != nil {
		t.Fatal(err)
	}
	return found
}

// The paths a find gave, in its order.
func userFoundPaths(found *sidecar.FileFindResult) []string {
	paths := []string{}
	for _, file := range found.Files {
		paths = append(paths, file.Path)
	}
	return paths
}

// The match of path, nil where the find did not give it.
func userFoundFile(found *sidecar.FileFindResult, path string) *sidecar.FileFindMatch {
	for _, file := range found.Files {
		if file.Path == path {
			return file
		}
	}
	return nil
}

// What ur find prints for args: its rows, and beside them what it withheld or did not search.
func (self *userFileReach) urFind(ctx context.Context, t testing.TB, args ...string) (rows []string, beside string) {
	t.Helper()
	output, errorOutput, err := self.desk.run(ctx, append([]string{"find"}, args...)...)
	if err != nil {
		t.Fatalf("ur find %s: %v\n%s%s", strings.Join(args, " "), err, output, errorOutput)
	}
	self.closing.Screens().Showed("laptop", "ur find", output+errorOutput)
	return strings.Split(strings.TrimSuffix(output, "\n"), "\n"), errorOutput
}

// The nodes of a signed session as a device reads them, once one of them says text.
func awaitUserFileSession(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId, runId sidecar.Id, text string) []*sidecar.SessionReadNode {
	t.Helper()
	var nodes []*sidecar.SessionReadNode
	awaitPassiveVaultT3(t, ctx, "the phone to read the run's session", func(step context.Context) (bool, error) {
		entries, err := readUserToolSession(step, record.SessionReader(), vaultId, runId)
		if err != nil {
			return false, err
		}
		nodes = nil
		said := false
		for _, entry := range entries {
			nodes = append(nodes, entry.node)
			said = said || strings.Contains(entry.message.Text(), text)
		}
		return said, nil
	})
	return nodes
}

// The links of a session's nodes.
func userFileLinks(nodes []*sidecar.SessionReadNode) []*protocol.FileLink {
	links := []*protocol.FileLink{}
	for _, node := range nodes {
		links = append(links, node.Body.GetLinks()...)
	}
	return links
}

// The links of the files that calls of a run touched, by the call: the record's own entry of each call holds them
// (§39.8), and this is how the phone reads it.
func (self *userFileReach) awaitCallLinks(ctx context.Context, t testing.TB, runId sidecar.Id, callIds ...string) map[string][]*protocol.FileLink {
	t.Helper()
	links := map[string][]*protocol.FileLink{}
	awaitPassiveVaultT3(t, ctx, "the phone to read what the run's calls touched", func(step context.Context) (bool, error) {
		reader := self.phoneRecord.Reader()
		if err := reader.Sync(step, self.vaultId); err != nil {
			if churnLoadTransient(err) != "" {
				return false, nil
			}
			return false, err
		}
		clear(links)
		rows, _ := reader.EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindToolCall)
		for _, callId := range callIds {
			actionId, err := sidecar.RecordToolActionId(runId, callId)
			if err != nil {
				return false, err
			}
			for _, row := range rows {
				if row.State != sidecar.RecordEntryLive || !bytes.Equal(row.Header.Header.GetActionId(), actionId[:]) {
					continue
				}
				body := &protocol.ToolCallBody{}
				if err := proto.Unmarshal(row.Body, body); err != nil {
					return false, err
				}
				if links[callId] != nil {
					t.Fatalf("the record holds the call %s twice", callId)
				}
				links[callId] = append([]*protocol.FileLink{}, body.GetLinks()...)
			}
		}
		return len(links) == len(callIds), nil
	})
	return links
}

// How many zero bytes data ends with.
func userFileZeroTail(data []byte) int {
	return len(data) - len(bytes.TrimRight(data, "\x00"))
}

// How long a step of the FILE cases may wait for another device to hear a change.
const userFileHearTimeout = time.Minute

// Gives the laptop models of the strengths a case's agents run on, before any agent starts.
func (self *userFileReach) useModels(t testing.TB, models []*sidecar.InferManifestModel) {
	t.Helper()
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
	if err != nil {
		t.Fatal(err)
	}
	self.desk.model = &userToolModel{ScriptedModel: model, runs: self.desk.model.runs, own: self.desk.model.own}
	if err := self.desk.core.SetInferLocalEngine(self.desk.model); err != nil {
		t.Fatal(err)
	}
}

// One step of an agent's turn: the calls it makes after it read what match names, or the text it ends with.
func userFileStep(match *computetest.ScriptedMatch, calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: match, ToolCalls: calls}
}

func userFileSays(match *computetest.ScriptedMatch, text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: match, Text: []string{text}}
}

// A tool's result as the model reads it, without the meter each turn ends with (§7.4).
func userFileResult(text string) string {
	result, _, _ := strings.Cut(text, "\n[sidecar] turn ")
	return result
}

// The bytes evs has answered the case's devices of repo so far. What they read of Dana's vault meanwhile is not in it.
func (self *userFileReach) evsAnswered(repo *userFileRepo) int {
	return self.closing.currentCapture().AnsweredByteCount(WorldBlockEvs, "/evs/v1/repos/"+sidecar.EvsKeyId(repo.id)+"/")
}

// An agent outside the laptop's Harness, on the shipped ur mcp. It ends with the case.
func (self *userFileReach) openMcp(ctx context.Context, t testing.TB) *mcpclient.ClientSession {
	t.Helper()
	server := mcp.NewMcpServer(mcp.DaemonOf(self.desk.daemon), mcp.NewMcpServerSettings(sidecar.DefaultSidecarSettings(), sidecar.Version))
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	if err := self.desk.daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		t.Fatal(err)
	}
	command := self.desk.cli.command(ctx, self.desk.cli.executable, "mcp")
	command.WaitDelay = 5 * time.Second
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "claude-code", Version: "2.1.0"}, nil)
	session, err := client.Connect(ctx, &mcpclient.CommandTransport{Command: command}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("connect the agent outside the Harness: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// What evs_find answers an agent outside the Harness.
func userFileEvsFind(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, args map[string]any) *sidecar.FileFindResult {
	t.Helper()
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "evs_find", Arguments: args})
	if err != nil || reply == nil {
		t.Fatalf("evs_find %v: %v", args, err)
	}
	encoded, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if reply.IsError {
		t.Fatalf("evs_find %v was refused: %s", args, encoded)
	}
	var answer struct {
		Data *sidecar.FileFindResult `json:"data"`
	}
	if err := json.Unmarshal(encoded, &answer); err != nil || answer.Data == nil {
		t.Fatalf("evs_find %v answered %s: %v", args, encoded, err)
	}
	return answer.Data
}
