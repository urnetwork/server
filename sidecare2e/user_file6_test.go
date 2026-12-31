//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FILE-6: a link never shows a file to someone who can't read it. Dana and Sam are members of team acme. Dana reads the
// team's hr repo and Sam doesn't. Her program's run named salaries.csv, which is hr's.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userFile6Name    = "salaries.csv"
	userFile6Agent   = "pay-review"
	userFile6Rows    = "name,pay\nsynthetic person,1\n"
	userFile6Work    = "Read the pay sheet of March."
	userFile6Mention = "Check " + userFile6Name + " against the budget of the heron team."
	userFile6Fits    = "It fits the budget."
	userFile6Closed  = "a file you can't open"
)

// Team acme: its owner, and the members Dana and Sam, each with one computer.
type userFile6Team struct {
	*WorldTeam
	owner *sidecart3.T3Device
	dana  *WorldTeamMember
	sam   *WorldTeamMember
}

// Opens the team, and answers Dana's computer as the network the case's desk is on, with her credential.
func openUserFile6Team(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*userFile6Team, *WorldNetwork, string) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags, settings.OwnerDeviceSettings = "acme", 1, nil, configure
	settings.Grants = []string{
		// no read or write, which would open every general repo to every member
		`{"src": ["autogroup:member", "autogroup:untagged"], "dst": ["*"], "allow": ["dial", "route", "send"]}`,
		`{"src": ["autogroup:member"], "dst": ["model:*"], "allow": ["infer"]}`,
	}
	settings.SidecarLimits = maps.Clone(settings.SidecarLimits)
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		world.FailProgress(t, "create team acme", err, nil)
	}
	self := &userFile6Team{WorldTeam: team, owner: team.Owner.Devices()[0]}
	join := func(name string) *WorldTeamMember {
		person, err := world.NewPerson(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, self.owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		defer invite.invite.Erase()
		member, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, self.owner, member); err != nil {
			t.Fatal(err)
		}
		devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: member.Root, MemberId: member.MemberId, Count: 1, Name: name, Settings: configure})
		if err != nil {
			t.Fatal(err)
		}
		if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
			t.Fatalf("admit %s's computer: %v", name, err)
		}
		return member
	}
	self.dana, self.sam = join("dana"), join("sam")
	world.awaitApiProjection(ctx, self.dana.Devices()[0])
	return self, self.of(self.dana), strings.TrimPrefix(self.dana.Root, "Bearer ")
}

// The team as one member's computers.
func (self *userFile6Team) of(member *WorldTeamMember) *WorldNetwork {
	return &WorldNetwork{T3Network: self.T3Network, Clients: member.Devices()}
}

// Has the team's owner let a member write a repo, or take that back, and waits for reader's device to follow it.
func (self *userFile6Team) letIn(ctx context.Context, t testing.TB, repoId sidecar.Id, member *WorldTeamMember, in bool, readers ...*sidecar.Sidecar) {
	t.Helper()
	var pin *bridge.AuthPin
	var err error
	if in {
		pin, err = self.Grant(ctx, self.owner, repoId, member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	} else {
		pin, err = self.FileStatement(ctx, self.owner, bridge.SignedType_SIGNED_REPO_REVOKE, &protocol.RepoRevoke{RepoId: repoId.Bytes(), Subject: member.MemberId.Bytes()})
	}
	if err != nil {
		t.Fatalf("set whether %s reads the repo, %t: %v", member.Name, in, err)
	}
	for _, reader := range readers {
		if _, err := reader.ConfigFollower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("follow the team's grant: %v", err)
		}
	}
}

// Waits until network's devices hold the key the team's owner writes the repo with now. One that lost the repo and got
// it back still holds the key from before, which opens nothing saved while it was out.
func (self *userFile6Team) awaitNewestKey(ctx context.Context, t testing.TB, network *WorldNetwork, repoId sidecar.Id) {
	t.Helper()
	newest, err := self.owner.Gkm.CurrentRepoKey(ctx, repoId)
	if err != nil {
		t.Fatalf("the key the team's owner writes the repo with: %v", err)
	}
	for _, device := range network.Clients {
		if _, err := worldKeysAwaitGeneration(ctx, device, repoId, newest.Generation(), defaultWorldKeysSettings()); err != nil {
			t.Fatalf("a repo Dana reads again: %v", err)
		}
	}
}

// A link shows its file to its reader alone, whoever holds the words it stands on.
func TestE2eUserFile6(t *testing.T) {
	var acme *userFile6Team
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-6", name: "acme",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckRecord: "the case reads the run's own entries, in Dana's vault and in the team's record",
			sidecartest.CaseCheckOnce:   "each step is a question of who may see a name, and nothing of the case acts twice",
		},
		configure: func(settings *userToolWorldSettings) {
			settings.Timeout = 8 * time.Minute
			settings.Person = func(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*WorldNetwork, string) {
				team, network, root := openUserFile6Team(ctx, t, world, configure)
				acme = team
				return network, root
			}
		},
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		desk, closing := reach.desk, reach.closing
		closing.Plant(closing.currentCapture(), "a prompt", userFile6Mention)
		reach.keepHistory(t)
		owner := openUserFileWriter(ctx, t, acme.owner)
		created, err := acme.CreateRepo(ctx, acme.owner, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create the team's hr repo: %v", err)
		}
		acme.letIn(ctx, t, created.RepoId(), acme.dana, true, desk.core, reach.phone.app.Core())
		awaitWorldRepoKeys(t, ctx, reach.World, reach.network, created.RepoId())
		hr := &userFileRepo{id: created.RepoId(), remote: userFileRemote(t, desk.core, reach.writer, created.RepoId()), repo: owner.Repo(created.RepoId())}
		hr.save(ctx, t, userFile6Name, userFile6Rows)
		hr.save(ctx, t, "handbook.md", "A handbook.\n")
		salaries := hr.url(userFile6Name)

		for _, methods := range [][]*sidecar.DaemonMethod{sidecar.ProgramDaemonMethods(desk.daemon), sidecar.ProgramExportDaemonMethods(desk.daemon)} {
			for _, method := range methods {
				if err := desk.daemon.RegisterMethod(method); err != nil {
					t.Fatal(err)
				}
			}
		}
		program, agent := startUserFile6Program(ctx, t, reach, hr)
		runId := agent.Run().Id()
		nodes := awaitUserFileSession(ctx, t, desk.record, reach.vaultId, runId, userFile6Mention)
		node, link := userFile6Link(t, nodes, hr.id)

		// Dana's mention shows her the file while she reads hr
		tap := map[string]any{"run": runId.String(), "node": node.String(), "link": link}
		if card := userFileCard(t, reach, tap); card.Path != salaries || !strings.Contains(card.Preview, "synthetic person") {
			t.Fatalf("Dana's mention of the file she reads shows %+v", card)
		}
		// 3. The team's record of her run, read before anything is taken from her.
		checkUserFile6Record(ctx, t, reach, acme, agent, hr)

		// 1. Her grant goes. The mention still says what she typed, and no more.
		held := userFileLinks(nodes)
		acme.letIn(ctx, t, hr.id, acme.dana, false, desk.core, reach.phone.app.Core())
		closed := userFileCard(t, reach, tap)
		if closed.ReadOnly != userFile6Closed || closed.Path != "" || closed.Location != "" || closed.Preview != "" || closed.Why != "" || closed.Size != 0 || closed.Name != userFile6Name {
			t.Errorf("Dana's mention of a file she can't open shows %+v", closed)
		}
		closing.Screens().Says("laptop", "a file's card", userFile6Closed)
		for _, request := range []map[string]any{{"query": "salaries"}, {"query": "heron budget"}, {"pattern": "**/*.csv"}} {
			if found := findUserFiles(t, desk.app, request); len(found.Files) != 0 {
				t.Errorf("Dana's find of %v still gives %v", request, userFoundPaths(found))
			}
		}
		if output, beside, err := desk.run(ctx, "find", "salaries"); strings.Contains(output+beside, hr.id.String()) || strings.Contains(output, userFile6Name) {
			t.Errorf("ur find tells Dana of the file she can't open: %q, %q, %v", output, beside, err)
		}
		// the file changes while she is out, and nothing about it reaches her
		hr.save(ctx, t, "salaries-april.csv", userFile6Rows)

		sam := openUserFile6Sam(ctx, t, reach, acme)
		// 2. Dana exports the program with its history, and Sam imports it.
		file := exportUserFile6Program(t, reach, program, userFileLinks(nodes), salaries)
		sam.importProgram(ctx, t, file)
		sam.quotes(ctx, t)
		// 4. Sam's harness finds nothing of Dana's history.
		sam.finds(ctx, t, hr)

		// Also: Dana reads hr again, and her mention resolves again, to the file as it is now. Her vault gained no link and
		// her finds no name while she could not.
		if now := userFileLinks(awaitUserFileSession(ctx, t, desk.record, reach.vaultId, runId, userFile6Mention)); len(now) != len(held) {
			t.Errorf("Dana's session holds %d links after she lost the repo, %d before", len(now), len(held))
		}
		if kept := findUserFiles(t, desk.app, map[string]any{"query": "salaries april"}); len(kept.Files) != 0 {
			t.Errorf("Dana's laptop knows %v of the repo she can't read", userFoundPaths(kept))
		}
		acme.letIn(ctx, t, hr.id, acme.dana, true, desk.core, reach.phone.app.Core())
		acme.awaitNewestKey(ctx, t, reach.network, hr.id)
		if card := userFileCard(t, reach, tap); card.Path != salaries || card.ReadOnly == userFile6Closed {
			t.Errorf("Dana reads the repo again, and her mention shows %+v", card)
		}
		awaitPassiveVaultT3(t, ctx, "Dana's find to see the repo as it is now", func(context.Context) (bool, error) {
			return userFoundFile(findUserFiles(t, desk.app, map[string]any{"query": "salaries"}), hr.url("salaries-april.csv")) != nil, nil
		})
	})
}

// Dana's program of one agent, run from the app: it reads the sheet, and then she names it by its bare name.
func startUserFile6Program(ctx context.Context, t testing.TB, reach *userFileReach, hr *userFileRepo) (sidecar.Id, sidecar.HarnessAgent) {
	t.Helper()
	desk := reach.desk
	store, err := desk.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: userFile6Agent, Description: "Checks the pay sheet", Entry: userFile6Agent, Trusted: true,
		Agents: []sidecar.ProgramAgent{{Role: "Checker", Spec: sidecar.HarnessAgentSpec{Name: userFile6Agent, Profile: sidecar.HarnessProfileLocal,
			Model: computetest.ScriptedModelDefaultName, Instructions: "Check what Dana asks for.", Tools: []string{sidecar.HarnessToolEvsRead},
			// no reviewer of its deliveries, whose model this world has none of
			Reviewer: &sidecar.HarnessReviewer{Model: "auto"}, SingleAttempt: true}}},
		Inputs: []sidecar.ProgramInput{{Name: "work", Kind: sidecar.ProgramInputText, Prompt: "What to check"}}}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save Dana's program: %v", err)
	}
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	desk.script(
		userFileStep(&computetest.ScriptedMatch{UserText: userFile6Work}, userToolScriptedCall(t, "sheet", sidecar.HarnessToolEvsRead, map[string]any{"repo": hr.id.String(), "path": userFile6Name})),
		userFileSays(&computetest.ScriptedMatch{ToolCallId: "sheet", ToolResultText: "synthetic person"}, "I read the sheet."),
		userFileSays(&computetest.ScriptedMatch{UserText: userFile6Mention}, userFile6Fits),
	)
	inputs, err := json.Marshal(map[string]string{"work": userFile6Work})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := desk.app.Programs().Run(program.Id.String(), string(inputs))
	started := userReviewJson[sidecar.ProgramRunResult](t, raw, err)
	agent, ok := desk.harness.Agent(started.Agent)
	if !ok {
		t.Fatalf("Dana's program started no agent: %s", raw)
	}
	t.Cleanup(func() { agent.Close() })
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if opened, err := desk.view.NewAgent(`{"name":"` + agent.Name() + `"}`); err != nil || opened != agent.Id().String() {
		t.Fatalf("Dana's app did not open her program's run: %v", err)
	}
	from := desk.events.count()
	desk.prompt(ctx, agent, userFile6Mention)
	// the app opened the run as its first turn ended, whose settling it may show after her prompt is sent
	desk.events.await(ctx, t, "the answer to Dana's mention", &from, func(event *sidecar.HarnessEvent) bool {
		message := event.Message()
		return event.Type == sidecar.HarnessEventMessageEnd && message != nil && message.Text() == userFile6Fits
	})
	reach.closing.Screens().Showed("laptop", "the app's view of the runs", desk.events.shown())
	reach.closing.Screens().Says("laptop", "the app's view of the runs", userFile6Fits)
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	return program.Id, agent
}

// The node of Dana's words that links the hr repo's file, and the link's place in it.
func userFile6Link(t testing.TB, nodes []*sidecar.SessionReadNode, repoId sidecar.Id) (sidecar.Id, int) {
	t.Helper()
	for _, node := range nodes {
		for at, link := range node.Body.GetLinks() {
			if link.GetWritten() == userFile6Name && link.GetLength() != 0 && bytes.Equal(link.GetRepoId(), repoId.Bytes()) {
				id, ok := node.NodeId()
				if !ok {
					t.Fatal("Dana's words have no node")
				}
				return id, at
			}
		}
	}
	t.Fatalf("no node of Dana's links %s, which she typed", userFile6Name)
	return sidecar.Id{}, 0
}

// The team's record holds what Dana's run changed, and no file that only the links in her vault name. A team's run card
// folds these entries and no others (RECORD.md 7.4).
func checkUserFile6Record(ctx context.Context, t testing.TB, reach *userFileReach, acme *userFile6Team, agent sidecar.HarnessAgent, hr *userFileRepo) {
	t.Helper()
	recordId := acme.WorldTeam.RecordId()
	if _, err := acme.Grant(ctx, acme.owner, recordId, acme.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("give the team's owner an ingester on its record: %v", err)
	}
	project := createUserDayTeamRepo(ctx, t, acme.WorldTeam, acme.owner, protocol.RepoKind_REPO_KIND_GENERAL).RepoId()
	acme.letIn(ctx, t, project, acme.dana, true, reach.desk.core)
	ownerRecord, _ := userDayTeamRecord(ctx, t, acme.owner)
	run := userDayTeamAgent{agentId: agent.Id(), runId: agent.Run().Id(), name: agent.Name()}
	change := recordUserDayTeamCommit(ctx, t, reach.desk.device, reach.desk.record, recordId, project, run, strings.Repeat("6f", 20))
	ingestUserDayTeamRecord(ctx, t, acme.owner, ownerRecord, &change)
	entries, _ := ownerRecord.Reader().EntriesOfKinds(recordId, 0, sidecar.IndexRunCardSources(protocol.RepoKind_REPO_KIND_TEAM_RECORD)...)
	ofRun := 0
	for _, entry := range entries {
		if !bytes.Equal(entry.Header.Header.GetRunId(), run.runId.Bytes()) {
			continue
		}
		ofRun++
		header, err := proto.Marshal(entry.Header.Header)
		if err != nil {
			t.Fatal(err)
		}
		for what, value := range map[string][]byte{"the file's name": []byte(userFile6Name), "hr's id": hr.id.Bytes(), "hr's address": []byte(hr.id.String())} {
			if bytes.Contains(entry.Body, value) || bytes.Contains(header, value) {
				t.Errorf("the team's record of Dana's run holds %s", what)
			}
		}
	}
	if ofRun == 0 {
		t.Error("the team's record holds nothing of Dana's run")
	}
}

// Dana's export of the program with its history: her words are in its sessions, and none of their links.
func exportUserFile6Program(t testing.TB, reach *userFileReach, program sidecar.Id, links []*protocol.FileLink, resolved string) []byte {
	t.Helper()
	programs := reach.desk.app.Programs()
	raw, err := programs.ReviewExport(program.String(), `{"history":true}`)
	review := userReviewJson[sidecar.ProgramExportReview](t, raw, err)
	reach.closing.Screens().Showed("laptop", "the program's export sheet", raw)
	reach.closing.Screens().Says("laptop", "the program's export sheet", `"name":"`+userFile6Agent+`"`, `"history":true`)
	path := filepath.Join(t.TempDir(), userFile6Agent+".agentx")
	if _, err := programs.Export(review.ReviewId, path); err != nil {
		t.Fatalf("export the program: %v", err)
	}
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	members, err := computetest.ReadProgramArchive(file)
	if err != nil {
		t.Fatal(err)
	}
	words := ""
	for _, member := range members {
		if strings.HasPrefix(member.Header.Name, "sessions/") {
			words += string(member.Data)
		}
		private := map[string][]byte{"a list of links": []byte(`"links"`), "the resolved path": []byte(resolved)}
		for _, link := range links {
			if id, err := sidecar.IdFromBytes(link.GetFileId()); err == nil && id != (sidecar.Id{}) {
				private["the file's id "+id.String()] = []byte(id.String())
			}
		}
		for what, value := range private {
			if bytes.Contains(member.Data, value) {
				t.Errorf("the exported %s holds %s", member.Header.Name, what)
			}
		}
	}
	if !strings.Contains(words, userFile6Mention) {
		t.Errorf("the exported sessions do not hold what Dana typed: %d members, %s", len(members), words)
	}
	return file
}

// Sam at his own computer.
type userFile6Sam struct {
	*userFileReach
	desk *userToolDesk
}

// Opens Sam's own computer in the Team, with a vault of his and the files that Dana shares.
func openUserFile6Sam(ctx context.Context, t testing.TB, reach *userFileReach, acme *userFile6Team) *userFile6Sam {
	t.Helper()
	network := acme.of(acme.sam)
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatalf("create Sam's vault: %v", err)
	}
	awaitWorldRepoKeys(t, ctx, reach.World, network, vaultId)
	device := network.Owner()
	reach.public.awaitPolicy(ctx, device.Sidecar())
	self := &userFile6Sam{userFileReach: reach, desk: openUserToolDesk(ctx, t, reach.World, device, reach.desk.cli.executable, userFileReachMethods(device)...)}
	self.desk.model.own = reach.desk.model.own
	for _, methods := range [][]*sidecar.DaemonMethod{sidecar.ProgramDaemonMethods(self.desk.daemon), sidecar.ProgramImportDaemonMethods(self.desk.daemon)} {
		for _, method := range methods {
			if err := self.desk.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
	}
	return self
}

// Imports the file as Sam does. The history it carries stays in it (QD-1645), so his vault gains no session of Dana's.
func (self *userFile6Sam) importProgram(ctx context.Context, t testing.TB, file []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "from-dana.agentx")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	programs := self.desk.app.Programs()
	raw, err := programs.ReviewImport(path)
	sheet := userReviewJson[sidecar.ProgramImportReview](t, raw, err)
	raw, err = programs.Import(sheet.ReviewId, "")
	imported := userReviewJson[sidecar.ProgramImportResult](t, raw, err)
	if imported.Name != userFile6Agent || imported.Trusted {
		t.Errorf("Sam imported %+v", imported)
	}
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
		t.Fatal(err)
	}
}

// Has Sam send Dana's words to an agent of his own. His sidecar links them again in his reach, which holds a file of his
// and not the one she meant.
func (self *userFile6Sam) quotes(ctx context.Context, t testing.TB) {
	t.Helper()
	const own = "heron.md"
	agent := self.desk.newAgent(ctx, "sam-reads", sidecar.AgentToolWorkPlan, "write", "read")
	first, quote := "Write a note on the heron team.", "Dana wrote: "+userFile6Mention+" My note is "+own+"."
	self.desk.script(userToolPlanned(t,
		userFileStep(&computetest.ScriptedMatch{UserText: first}, userToolScriptedCall(t, "note", "write", map[string]any{"path": own, "content": "A note.\n"})),
		userFileSays(&computetest.ScriptedMatch{ToolCallId: "note"}, "Written."),
		userFileSays(&computetest.ScriptedMatch{UserText: quote}, "I can't open her sheet."))...)
	self.desk.prompt(ctx, agent, first)
	self.desk.prompt(ctx, agent, quote)
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
		t.Fatal(err)
	}
	vaultId, err := self.desk.record.SessionReader().VaultId()
	if err != nil {
		t.Fatal(err)
	}
	written := []string{}
	for _, link := range userFileLinks(awaitUserFileSession(ctx, t, self.desk.record, vaultId, agent.Run().Id(), quote)) {
		if link.GetLength() != 0 {
			written = append(written, link.GetWritten())
		}
	}
	if slices.Contains(written, userFile6Name) || !slices.Contains(written, own) {
		t.Errorf("Sam's sidecar links %v in the words he quotes, want his own %s alone", written, own)
	}
	self.desk.model.check(t)
}

// Sam's harness, his terminal and his app find nothing by a name only Dana's history and hr hold.
func (self *userFile6Sam) finds(ctx context.Context, t testing.TB, hr *userFileRepo) {
	t.Helper()
	outside := *self.userFileReach
	world := *self.userToolWorld
	world.desk = self.desk
	outside.userToolWorld = &world
	found := userFileEvsFind(ctx, t, outside.openMcp(ctx, t), map[string]any{"query": "salaries"})
	if len(found.Files) != 0 || found.Remaining != 0 || found.Withheld != 0 {
		t.Errorf("Sam's evs_find of salaries gives %v, %d more, %d withheld", userFoundPaths(found), found.Remaining, found.Withheld)
	}
	if said := strings.Join(found.Coverage, " "); strings.Contains(said, hr.id.String()) {
		t.Errorf("Sam's evs_find names the repo he can't read: %s", said)
	}
	if found := findUserFiles(t, self.desk.app, map[string]any{"query": "salaries"}); len(found.Files) != 0 {
		t.Errorf("Sam's app finds %v", userFoundPaths(found))
	}
	output, beside, _ := self.desk.run(ctx, "find", "salaries")
	if strings.Contains(output+beside, hr.id.String()) || strings.Contains(output, userFile6Name) {
		t.Errorf("ur find tells Sam %q and %q", output, beside)
	}
	request, err := json.Marshal(map[string]any{"path": hr.url(userFile6Name)})
	if err != nil {
		t.Fatal(err)
	}
	if answer, err := self.desk.app.Files().Card(string(request)); err == nil && !strings.Contains(answer, `"cards":[]`) {
		t.Errorf("Sam's app opens a card on the file he can't read: %s", answer)
	}
}
