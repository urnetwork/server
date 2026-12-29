//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-6 at the terminals. Ana and Ben each have the stock `ur` alone: she names her repo in the team's directory, he
// finds it and asks to read it and to write it, and she lets him read and declines the rest. What a person wrote is shown
// on a terminal and withheld from a pipe, which may feed an agent.
//
// A daemon reads the directory at most every 30 seconds (SidecarDirectorySettings.ViewCoalesce), so the case asks for
// what one read can bring at once.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userTeam6TerminalPath   = "tides/spring.txt"
	userTeam6TerminalBody   = "High water at the harbor is at 06:12.\n"
	userTeam6TerminalAbout  = "The harbor's tide tables, as Ana keeps them."
	userTeam6TerminalReason = "Ben checks the tables against the ferries."
	userTeam6TerminalNote   = "Ask again once the spring tides are in."
	// what a pipe is told in place of a person's words
	userTeam6TerminalWithheld = "withheld: untrusted text prints only on a terminal"
)

// Ana's team with Ben in it, a laptop and a stock ur of each, and the repo Ana keeps.
type userTeam6Terminals struct {
	closing *caseClose
	// Ana's running sessions of Claude Code
	sessions []*userTeam6Session
	world    *World

	ana, benLaptop           *sidecart3.T3Device
	benId                    sidecar.Id
	anaTerminal, benTerminal *userVariantNative
	repoId                   sidecar.Id
	tables                   userTeam5Version
}

// See the file's comment. At the end Ana opts out of the directory, and Ben finds nothing of hers.
func TestE2eUserTeam6Terminals(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-6", 2, "")
	closing := newCaseClose(t, "TEAM-6", nil)
	closing.leaveOut("the case asks for and grants access, and moves no metered file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each request, decision and grant where it is signed", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		variant := DefaultUserVariantSettings(userVariantHosted)
		variant.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		variant.Configure = append(variant.Configure, func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		base := newUserVariantBase(t, variant)
		terminals := &userTeam6Terminals{closing: closing, world: base.World}
		ctx, cancel := terminals.world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()

		terminals.open(ctx, t, base)
		terminals.announce(ctx, t)
		terminals.ask(ctx, t, qualification)
		terminals.optOut(ctx, t)

		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Makes the team with Ana and Ben, a stock `ur` for each, and the repo Ana administers from hers, with one file in it.
func (self *userTeam6Terminals) open(ctx context.Context, t testing.TB, base *userVariantWorld) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount = "tide-team", 1
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.SidecarLimits[sidecar.DirectoryLimitRequestsPending] = 20
	settings.SidecarLimits[sidecar.DirectoryLimitRequestsPerDay] = 50
	settings.SidecarLimits[sidecar.DirectoryLimitTargetPending] = 100
	team, err := self.world.AddTeamNetwork(ctx, settings)
	if err != nil {
		self.world.FailProgress(t, "create Ana's team", err, nil)
	}
	self.ana = team.Owner.Devices()[0]
	ben := joinTeamAuditMember(ctx, t, self.world, team, self.ana, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
	self.benLaptop, self.benId = ben.Devices()[0], ben.MemberId
	for _, each := range []struct {
		native   **userVariantNative
		name     string
		member   *WorldTeamMember
		approver *sidecart3.T3Device
	}{
		{native: &self.anaTerminal, name: "ana-laptop", member: team.Owner, approver: self.ana},
		{native: &self.benTerminal, name: "ben-laptop", member: ben, approver: self.benLaptop},
	} {
		handles := *base
		handles.Network, handles.Credential = team.T3Network, strings.TrimPrefix(each.member.Root, "Bearer ")
		native := handles.openNative(ctx, t, each.name)
		approveUserStartSelectionDevice(ctx, t, each.approver, native.Binding, each.member.MemberId)
		native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		*each.native = native
	}

	repo, err := team.CreateRepo(ctx, self.ana, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatalf("create Ana's repo: %v", err)
	}
	self.repoId = repo.RepoId()
	admin, err := team.FileStatement(ctx, self.ana, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
		RepoId: self.repoId.Bytes(), SidecarId: self.anaTerminal.Binding.SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
	})
	if err != nil {
		t.Fatalf("let Ana administer the repo at her terminal: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.ana, self.repoId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("Ana's repo key: %v", err)
	}
	self.tables = userTeam5Version{
		path: userTeam6TerminalPath, content: userTeam6TerminalBody, signer: self.ana.Sidecar().Identity().SidecarId,
		ack: writeUserTeam5Version(ctx, t, repo, userTeam6TerminalPath, userTeam6TerminalBody),
	}
	self.anaTerminal.AwaitConfig(ctx, t, admin.GetVersion())
	capture := self.world.T3().Net().Capture()
	for kind, text := range map[string]string{
		"a file of the repo": strings.TrimSpace(userTeam6TerminalBody), "what Ana says of her repo": userTeam6TerminalAbout,
		"why Ben asks": userTeam6TerminalReason, "why Ana declines": userTeam6TerminalNote,
	} {
		self.closing.Plant(capture, kind, text)
	}
}

// `ur directory arguments` at native's terminal, answered yes at question. Answers its last words.
func (self *userTeam6Terminals) confirm(ctx context.Context, t testing.TB, native *userVariantNative, question string, arguments ...string) string {
	t.Helper()
	command := native.Terminal(ctx, t, append([]string{"directory"}, arguments...)...)
	command.Await(question)
	command.Await("[y/N] ")
	command.Answer("yes")
	return command.Finish()
}

// Ana's `ur directory arguments` at her terminal on Ben's request for access to the repo, answered yes once she has read
// what she decides: which request it is, who asks for which access to what, says, and then question.
func (self *userTeam6Terminals) decide(ctx context.Context, t testing.TB, requestId string, access string, says string, question string, arguments ...string) {
	t.Helper()
	command := self.anaTerminal.Terminal(ctx, t, append([]string{"directory"}, arguments...)...)
	command.Await("Request " + requestId + ": ")
	command.Await(self.benId.String())
	command.Await(self.benTerminal.Binding.SidecarId.String())
	command.Await(" asks for " + access + " access to repo:" + self.repoId.String())
	command.Await(says)
	command.Await(question)
	command.Await("[y/N] ")
	command.Answer("yes")
	command.Finish()
}

// `ur directory arguments` at native's terminal, again until it shows every one of wants.
func (self *userTeam6Terminals) shows(ctx context.Context, t testing.TB, native *userVariantNative, wants []string, arguments ...string) string {
	t.Helper()
	words := ""
	self.until(ctx, t, native.Name+"'s ur directory "+arguments[0], func() error {
		words = native.Terminal(ctx, t, append([]string{"directory"}, arguments...)...).Finish()
		if missing := slices.IndexFunc(wants, func(want string) bool { return !strings.Contains(words, want) }); 0 <= missing {
			return fmt.Errorf("it does not show %q:\n%s", wants[missing], words)
		}
		return nil
	})
	self.closing.Screens().Showed(native.Name, "ur directory "+arguments[0], words)
	return words
}

// Runs check once a second until it answers nil, for as long as an answer may take through both daemons' reads.
func (self *userTeam6Terminals) until(ctx context.Context, t testing.TB, what string, check func() error) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, userTeam6DecideTimeout)
	defer cancel()
	again := time.NewTicker(time.Second)
	defer again.Stop()
	for {
		err := check()
		if err == nil {
			return
		}
		select {
		case <-wait.Done():
			t.Fatalf("waiting for %s: %v, %v", what, wait.Err(), err)
		case <-again.C:
		}
	}
}

// The same command where its output is a pipe: it shows want, and none of words.
func (self *userTeam6Terminals) piped(ctx context.Context, t testing.TB, native *userVariantNative, want string, words string, arguments ...string) {
	t.Helper()
	output, err := native.run(ctx, append([]string{"directory"}, arguments...)...)
	if err != nil || !strings.Contains(output, want) || !strings.Contains(output, userTeam6TerminalWithheld) {
		t.Errorf("ur directory %s into a pipe does not show %q and what it withheld: %v\n%s", arguments[0], want, err, output)
	}
	if strings.Contains(output, words) {
		t.Errorf("ur directory %s gives a pipe a person's words:\n%s", arguments[0], output)
	}
}

// Ana names her repo to the team and shows it her computer, and Ben finds both.
func (self *userTeam6Terminals) announce(ctx context.Context, t testing.TB) {
	t.Helper()
	repo := "repo " + self.repoId.String()
	self.shows(ctx, t, self.anaTerminal, []string{"no announcement shows"}, "ls", "--kind=repo")
	words := self.confirm(ctx, t, self.anaTerminal, "Announce "+repo+" in the team directory, its name and description to every member and agent?",
		"announce", "repo", self.repoId.String(), "--description="+userTeam6TerminalAbout, "--topics=tides,harbor", "--requests=open")
	if !strings.Contains(words, repo+" is announced") {
		t.Fatalf("Ana's ur directory announce: %s", words)
	}
	self.shows(ctx, t, self.anaTerminal, []string{"worker item: on"}, "worker", "on")
	self.shows(ctx, t, self.benTerminal, []string{repo, "topics tides harbor", fmt.Sprintf("untrusted: %q", userTeam6TerminalAbout)}, "ls", "--kind=repo")
	self.piped(ctx, t, self.benTerminal, repo, userTeam6TerminalAbout, "ls", "--kind=repo")
	self.shows(ctx, t, self.benTerminal, []string{"sidecar " + self.anaTerminal.Binding.SidecarId.String()}, "ls", "--kind=worker")
}

// Ben files a request for the repo in role. Answers its id.
func (self *userTeam6Terminals) request(ctx context.Context, t testing.TB, role string) sidecar.Id {
	t.Helper()
	target := "repo:" + self.repoId.String()
	words := self.confirm(ctx, t, self.benTerminal, "File a request for access to "+target+", signed as your own?",
		"request", target, "--role="+role, "--reason="+userTeam6TerminalReason)
	_, rest, _ := strings.Cut(words, "request ")
	id, pending, _ := strings.Cut(rest, ": ")
	requestId, err := sidecar.ParseId(id)
	if err != nil || !strings.HasPrefix(pending, "pending until ") {
		t.Fatalf("Ben's ur directory request: %v\n%s", err, words)
	}
	return requestId
}

// Ben asks to read the repo and to write it. Ana finds both with his words, lets him read and declines the rest with a
// note, which he reads. His laptop opens her file, and he may still not write.
func (self *userTeam6Terminals) ask(ctx context.Context, t testing.TB, qualification *userTeamQualification) {
	t.Helper()
	readId, writeId := self.request(ctx, t, "reader").String(), self.request(ctx, t, "writer").String()
	screens := self.closing.Screens()
	screens.Says(self.anaTerminal.Name, "ur directory requests", userTeam6TerminalReason)
	screens.Says(self.benTerminal.Name, "ur directory requests", userTeam6TerminalNote)
	screens.Says(self.benTerminal.Name, "ur directory ls", userTeam6TerminalAbout)
	incoming := []string{"requests", "--incoming", "--state=pending"}
	self.shows(ctx, t, self.anaTerminal, []string{readId + " pending", writeId + " pending", fmt.Sprintf("untrusted reason: %q", userTeam6TerminalReason)}, incoming...)
	self.piped(ctx, t, self.anaTerminal, readId+" pending", userTeam6TerminalReason, incoming...)
	watch := watchUserTeam6Grant(t, self.benLaptop.Follower().Client())
	// a chaos run loses api's answer to the grant she signs, or evs's to the push of her no: neither is done twice
	granting := qualification.disturb(t, self.world, userLostStatement(self.anaTerminal.Binding.ClientId))
	self.decide(ctx, t, readId, "reader", "A yes gives it to all their devices, until it is taken back.", "Approve it?", "approve", readId)
	granting()
	// her one yes grants Ben once, on all his devices as he asked in person, and her no nothing: the network's log says so
	self.closing.Effects().Did(userTeam6ReadEffect, self.benId.String()+" reader")
	self.closing.Effects().Read(userTeam6ReadEffect, func(ctx context.Context) ([]string, error) {
		return self.grants(ctx, watch, self.benId)
	})
	directoryIds, err := worldTeamReposOf(self.benLaptop.Follower().Client().State(), protocol.RepoKind_REPO_KIND_DIRECTORY)
	if err != nil || len(directoryIds) != 1 {
		t.Fatalf("the team's directories are %v: %v", directoryIds, err)
	}
	denying := qualification.disturb(t, self.world, userLostPushBy(self.anaTerminal.Binding.ClientId, directoryIds[0]))
	self.decide(ctx, t, writeId, "writer", "Their words: "+strconv.Quote(userTeam6TerminalReason), "Deny it?", "deny", writeId, "--note="+userTeam6TerminalNote)
	denying()

	self.shows(ctx, t, self.benTerminal, []string{readId + " approved", writeId + " denied", fmt.Sprintf("untrusted note: %q", userTeam6TerminalNote)},
		"requests", "--mine")
	self.piped(ctx, t, self.benTerminal, writeId+" denied", userTeam6TerminalNote, "requests", "--mine")
	evs, err := self.benLaptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	userTeam1AwaitReadable(ctx, t, evs.Repo(self.repoId), self.tables.path, self.tables.ack.PathVersion)
	readUserTeam5Version(ctx, t, evs.Repo(self.repoId), self.tables)
	self.closing.Screens().Showed(self.benTerminal.Name, "the tide tables", self.tables.content)
	config := self.benLaptop.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	acl, err := config.State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	subject := sidecar.AclSidecarSubject(self.benTerminal.Binding.SidecarId)
	if rights := acl.EvsAccess(subject, self.repoId, sidecar.AclTokenAudienceEvs, time.Now()).Rights; !rights.Has(sidecar.AclEvsRead) || rights.Has(sidecar.AclEvsWrite) {
		t.Errorf("Ben holds %v of the repo, want reading alone", rights)
	}
}

// Each grant of the repo to subject that watch saw the network's log apply: the subject and what it may do.
func (self *userTeam6Terminals) grants(ctx context.Context, watch *userTeam6GrantWatch, subject sidecar.Id) ([]string, error) {
	if err := watch.config.CatchUp(ctx); err != nil {
		return nil, err
	}
	watch.stateLock.Lock()
	defer watch.stateLock.Unlock()
	granted := []string{}
	for _, entry := range watch.entries {
		grant := &protocol.RepoGrant{}
		if err := proto.Unmarshal(entry.Signed.GetBody(), grant); err != nil {
			return nil, err
		}
		if !bytes.Equal(grant.GetRepoId(), self.repoId.Bytes()) || !bytes.Equal(grant.GetSubject(), subject.Bytes()) {
			continue
		}
		granted = append(granted, subject.String()+" "+map[protocol.RepoGrantRole]string{
			protocol.RepoGrantRole_REPO_GRANT_ROLE_READER: "reader", protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER: "writer",
		}[grant.GetRole()])
	}
	return granted, nil
}

// Claude Code as the sidecar sees it: a process of its own in the project's folder, which runs ur for a session and lives
// on. The daemon takes the process above a hook for the harness, so the case itself cannot run one: Ana's terminal would
// be under it.
type userTeam6Session struct {
	process *exec.Cmd
	asks    io.WriteCloser
	answers *bufio.Reader
}

// Runs a command for each line it reads, and answers its exit code and output on one.
const userTeam6SessionScript = `import json, subprocess, sys
for line in sys.stdin:
    ask = json.loads(line)
    run = subprocess.run(sys.argv[1:] + ask["arguments"], input=ask["input"].encode(), stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    print(json.dumps({"code": run.returncode, "output": run.stdout.decode(errors="replace")}), flush=True)
`

// Ana starts Claude Code in folder, whose hook tells her sidecar of the session. A required hook fails where the daemon
// did not take it.
func (self *userTeam6Terminals) startSession(ctx context.Context, t testing.TB, folder string, sessionId string) *userTeam6Session {
	t.Helper()
	session := newUserTeam6Session(ctx, t, self.anaTerminal.command(ctx), folder)
	self.sessions = append(self.sessions, session)
	event := fmt.Sprintf(`{"session_id":%q,"cwd":%q,"hook_event_name":"SessionStart","source":"startup"}`, sessionId, folder)
	if code, output := session.ur(t, event, "hook", "claude", "--required"); code != 0 {
		t.Fatalf("Ana starts %s: exit %d\n%s", sessionId, code, output)
	}
	return session
}

// A process in folder that runs ur, a device's own command, for a session.
func newUserTeam6Session(ctx context.Context, t testing.TB, ur *exec.Cmd, folder string) *userTeam6Session {
	t.Helper()
	process := exec.CommandContext(ctx, "python3", "-I", "-c", userTeam6SessionScript, ur.Path)
	process.Env, process.Dir, process.WaitDelay = ur.Env, folder, ur.WaitDelay
	asks, err := process.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	answers, err := process.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatalf("start Claude Code: %v", err)
	}
	return &userTeam6Session{process: process, asks: asks, answers: bufio.NewReader(answers)}
}

// The session runs ur, given input.
func (self *userTeam6Session) ur(t testing.TB, input string, arguments ...string) (code int, output string) {
	t.Helper()
	answer := struct {
		Code   int    `json:"code"`
		Output string `json:"output"`
	}{}
	line, err := []byte(nil), json.NewEncoder(self.asks).Encode(map[string]any{"arguments": arguments, "input": input})
	if err == nil {
		line, err = self.answers.ReadBytes('\n')
	}
	if err == nil {
		err = json.Unmarshal(line, &answer)
	}
	if err != nil {
		t.Fatalf("Claude Code runs ur %q: %v", arguments, err)
	}
	return answer.Code, answer.Output
}

// Every session's process ends, as Ana closes them.
func (self *userTeam6Terminals) endSessions(t testing.TB) {
	t.Helper()
	for _, session := range self.sessions {
		if err := errors.Join(session.asks.Close(), session.process.Wait()); err != nil {
			t.Errorf("Claude Code ends: %v", err)
		}
	}
	self.sessions = nil
}

// Ben's directory lists a run of Ana's for each of shown's projects, and none for hidden's.
func (self *userTeam6Terminals) runsOf(ctx context.Context, t testing.TB, shown []string, hidden []string) {
	t.Helper()
	self.until(ctx, t, fmt.Sprintf("Ben's directory to list Ana's runs in %q and none in %q", shown, hidden), func() error {
		words := self.benTerminal.Terminal(ctx, t, "directory", "ls", "--kind=run", "--active").Finish()
		for _, project := range shown {
			if !strings.Contains(words, project) {
				return fmt.Errorf("it does not list %s:\n%s", project, words)
			}
		}
		for _, project := range hidden {
			if strings.Contains(words, project) {
				return fmt.Errorf("it lists %s:\n%s", project, words)
			}
		}
		return nil
	})
}

// Each session of Ana's is announced until she opts out: for one project at her terminal, which takes its running session
// back at once, then for every project on her other computer, which her terminal then follows. A project she turns on
// again is announced alone.
func (self *userTeam6Terminals) optOutRuns(ctx context.Context, t testing.TB) {
	t.Helper()
	const tides, moorings, ferries = "tide-notes", "mooring-notes", "ferry-notes"
	defer self.endSessions(t)
	root := t.TempDir()
	folder := func(project string) string { return filepath.Join(root, project) }
	for _, project := range []string{tides, moorings, ferries} {
		if err := os.Mkdir(folder(project), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runs := func(wants string, project string, value ...string) {
		t.Helper()
		words := self.shows(ctx, t, self.anaTerminal, []string{wants}, slices.Concat([]string{"runs"}, value, []string{"--project=" + folder(project)})...)
		if strings.Contains(words, "only this computer keeps the value") {
			t.Errorf("Ana's other computers keep announcing %s:\n%s", project, words)
		}
	}
	self.startSession(ctx, t, folder(tides), "tides-1")
	self.runsOf(ctx, t, []string{tides}, nil)

	// less is announced at once
	runs(": off (", tides, "off")
	self.runsOf(ctx, t, nil, []string{tides})
	// the next session there starts before one elsewhere, whose announcement therefore comes after any of its own
	self.startSession(ctx, t, folder(tides), "tides-2")
	self.startSession(ctx, t, folder(moorings), "moorings-1")
	self.runsOf(ctx, t, []string{moorings}, []string{tides})

	_, directory := userDayTeamRecord(ctx, t, self.ana)
	if err := directory.SetRuns(ctx, "", sidecar.DirectoryRunClaimsOff); err != nil {
		t.Fatalf("Ana opts out on her other computer: %v", err)
	}
	runs(": off ("+sidecar.SidecarClaimsSourceMember+")", ferries)

	// more only on her yes, for this project alone
	words := self.confirm(ctx, t, self.anaTerminal, "Announce this project's runs in the team directory under auto, wider than its off now?",
		"runs", "auto", "--project="+folder(tides))
	if !strings.Contains(words, ": auto (") || strings.Contains(words, "only this computer keeps the value") {
		t.Errorf("Ana's ur directory runs auto: %s", words)
	}
	self.startSession(ctx, t, folder(ferries), "ferries-1")
	session := self.startSession(ctx, t, folder(tides), "tides-3")
	self.runsOf(ctx, t, []string{tides}, []string{ferries})

	// her agent may announce less here, and decides nothing for her other computers
	kept := func() string {
		config, err := self.ana.Sidecar().MemberHarnessConfig()
		if err != nil {
			t.Fatal(err)
		}
		read, err := config.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		claims, found := read.Key("claims")
		if !found {
			t.Fatal("Ana's other computer reads no choice of hers")
		}
		return string(claims)
	}
	before := kept()
	if code, output := session.ur(t, "", "directory", "runs", "off"); code != 0 || !strings.Contains(output, "only this computer keeps the value") {
		t.Errorf("Ana's agent runs ur directory runs off: exit %d\n%s", code, output)
	}
	if after := kept(); after != before {
		t.Errorf("Ana's agent changed what her computers announce from %s to %s", before, after)
	}
	self.runsOf(ctx, t, nil, []string{tides, ferries})
}

// Ana opts out of announcing her runs, takes her computer out of the directory and takes back the name of her repo. Ben
// finds none of them any more.
func (self *userTeam6Terminals) optOut(ctx context.Context, t testing.TB) {
	t.Helper()
	self.optOutRuns(ctx, t)

	self.shows(ctx, t, self.anaTerminal, []string{"worker item: off"}, "worker", "off")
	repo := "repo " + self.repoId.String()
	words := self.confirm(ctx, t, self.anaTerminal, "Revoke "+repo+"'s announcement, so the directory stops naming it and its copies are erased?",
		"revoke", self.repoId.String())
	if !strings.Contains(words, repo+": private marker version") {
		t.Errorf("Ana's ur directory revoke: %s", words)
	}
	worker := "sidecar " + self.anaTerminal.Binding.SidecarId.String()
	self.until(ctx, t, "Ana's computer and her repo's name to leave Ben's directory", func() error {
		repos := self.benTerminal.Terminal(ctx, t, "directory", "ls", "--kind=repo").Finish()
		workers := self.benTerminal.Terminal(ctx, t, "directory", "ls", "--kind=worker").Finish()
		if strings.Contains(repos, userTeam6TerminalAbout) || strings.Contains(repos, "topics") || strings.Contains(workers, worker) {
			return fmt.Errorf("it shows:\n%s%s", repos, workers)
		}
		return nil
	})
}
