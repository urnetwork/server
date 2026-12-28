//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Names on every device, and offline (INTEGRATION.md FILE-9). Dana's laptop holds the names of all her repos, and her
// phone those of the ones she opened last, up to a number of bytes: the case checks the phone starts with §39.18's 32 MiB,
// and gives it room for two of its three repos instead, as 600,000 paths would. The phone stands on a link of its own
// (case_device_test.go), so it is the phone that goes offline and not the store. An enclave answers for its container's
// files over an enclave's own link and no other, so step 3 runs over the enclaves of user_enclave_world_test.go.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userFile9Model = "file9-build"
	// How many files each repo holds, of one length of name, so that each takes as much of the phone's room.
	userFile9Count = 40
	userFile9Room  = 32 * 1024 * 1024

	// What each repo's files are named after.
	userFile9Launch   = "launch-plover"
	userFile9Handover = "handover-tern"
	userFile9Invoice  = "invoice-heron"

	// What an agent leaves in build1's container.
	userFile9Report = "out/report.txt"
	userFile9Other  = "out/heron-valves.txt"
	userFile9Body   = "The heron pump holds pressure.\n"
)

// What an offline find says of the repos it answered for: each with the time it last knew them current.
var userFile9Offline = regexp.MustCompile(`^Offline: (.+)$`)

// The time in it, after the day where that is not today.
var userFile9AsOf = regexp.MustCompile(`^(\S+) as of (?:[A-Z][a-z]{2} \d{1,2} )?(\d\d:\d\d)$`)

// FILE-9: finds on the laptop, the phone and the enclave, with names there and names left out, online and off.
func TestE2eUserFile9(t *testing.T) {
	closing := newCaseClose(t, "FILE-9", nil)
	closing.leaveOut("build1's model is its own and no step of the case spends", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case only finds, and the files it finds are its fixture's", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case reads no run's record: a repo's names are in none", sidecartest.CaseCheckRecord)
	models := []*sidecar.InferManifestModel{userParDeskModel(userFile9Model, sidecar.HarnessStrengthStrong)}
	withUserParDesk(t, "FILE-9", &userParDeskArgs{Who: "dana", Models: models, World: closing.join, Build: newUserParContainer(t)}, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		started := time.Now()
		writer := openUserFileWriter(ctx, t, desk.laptop.device)
		for _, method := range slices.Concat([]*sidecar.DaemonMethod{sidecar.DaemonFileFindMethod()}, sidecar.DaemonFileEditorMethods(desk.laptop.git.daemon.Sidecars)) {
			if err := desk.laptop.git.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		rowByteCount := userFile9RowByteCount(t)
		phone := openUserFile9Phone(ctx, t, desk, closing, int64(rowByteCount*userFile9Count*5/2))
		defer phone.close(t)

		// 1. The phone holds the two repos Dana opened last. A find for a file of the third says so, and Search more finds it.
		app := addUserFile9Repo(ctx, t, desk, writer, phone, "app", userFile9Launch)
		docs := addUserFile9Repo(ctx, t, desk, writer, phone, "docs", userFile9Handover)
		archive := addUserFile9Repo(ctx, t, desk, writer, phone, "archive", userFile9Invoice)
		closing.Plant(closing.currentCapture(), "a file's name", userFile9Path(userFile9Handover, 0))
		launch, handover, invoice := app.url(userFile9Path(userFile9Launch, 0)), docs.url(userFile9Path(userFile9Handover, 0)), archive.url(userFile9Path(userFile9Invoice, 0))
		userFindRead(ctx, t, phone.app.GetEvs(), docs.appId, userFile9Path(userFile9Handover, 0), 0)
		userFindRead(ctx, t, phone.app.GetEvs(), app.appId, userFile9Path(userFile9Launch, 0), 0)
		// a phone that never searched reads every repo's names once, and then keeps what it has room for
		if found := findUserFiles(t, phone.app, map[string]any{"pattern": "*-000.md"}); len(found.Files) != 3 {
			t.Fatalf("the phone's first find gave %v, %v", userFoundPaths(found), found.Coverage)
		}
		const notSearched = "1 repo not searched on this phone: Search more"
		checkUserFile9Find(t, phone, closing, map[string]any{"pattern": userFile9Invoice + "-000.md"}, "", notSearched)
		checkUserFile9Find(t, phone, closing, map[string]any{"pattern": userFile9Handover + "-000.md"}, handover, notSearched)
		checkUserFile9Find(t, phone, closing, map[string]any{"pattern": userFile9Invoice + "-000.md", "more": true}, invoice, "")
		// the repo she just searched is held now, in place of the one she opened longest ago
		checkUserFile9Find(t, phone, closing, map[string]any{"pattern": userFile9Invoice + "-000.md"}, invoice, notSearched)
		checkUserFile9Find(t, phone, closing, map[string]any{"pattern": userFile9Handover + "-000.md"}, "", notSearched)
		// the store goes away and comes back, and the names each device holds are what they were
		desk.outage(ctx, t, docs.id, userFile9Path(userFile9Handover, 0))
		// opening a file of it brings it back
		userFindRead(ctx, t, phone.app.GetEvs(), docs.appId, userFile9Path(userFile9Handover, 1), 0)
		if found := findUserFiles(t, phone.app, map[string]any{"pattern": userFile9Handover + "-000.md"}); !slices.Equal(userFoundPaths(found), []string{handover}) {
			t.Errorf("after Dana opened docs again the phone found %v, %v", userFoundPaths(found), found.Coverage)
		}
		// her laptop keeps every name
		if found := findUserFiles(t, desk.laptop.app, map[string]any{"pattern": "*-000.md"}); !slices.Equal(slices.Sorted(slices.Values(userFoundPaths(found))), slices.Sorted(slices.Values([]string{invoice, handover, launch}))) ||
			len(found.Coverage) != 0 {
			t.Errorf("the laptop found %v, %v", userFoundPaths(found), found.Coverage)
		}

		// 4. Dana leaves a session on build1 on her phone, which then goes offline. It answers from the names it holds and
		// says as of when, and that build1 was not asked.
		const prompt = "Is the pump up?"
		agent := desk.build.open(ctx, t, "reporter", userParDeskModelName(userFile9Model))
		desk.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: agent.model, UserText: prompt}, Text: []string{"It is up."}})
		agent.settled(t, agent.prompt(t, prompt))
		target := "device:" + desk.build.core.Identity().SidecarId.String()
		cores := []*sidecar.Sidecar{desk.build.core, phone.app.Core()}
		phoneView, err := phone.app.NewHarness(`{}`)
		if err != nil {
			t.Fatalf("open the Harness on the phone: %v", err)
		}
		for index, view := range []*sdk.SidecarHarness{desk.build.view, phoneView} {
			registerUserParKey(ctx, t, view, cores[index], cores)
		}
		attachUserFile9(ctx, t, desk, phone.app.Core(), phoneView, agent.Run().Id().String(), agent.id)
		const name = "build1"
		nameUserFile9Build(ctx, t, desk, phone, target, name)
		phoneView.Unmanage(target)
		if _, err := phone.link.Down(); err != nil {
			t.Fatal(err)
		}
		found := findUserFiles(t, phone.app, map[string]any{"pattern": "*-000.md"})
		closing.Screens().Showed("phone", "the find offline", string(userProgramJson(t, found)))
		closing.Screens().Says("phone", "the find offline", handover, "; "+name+" not searched")
		if !slices.Equal(slices.Sorted(slices.Values(userFoundPaths(found))), slices.Sorted(slices.Values([]string{invoice, handover}))) {
			t.Errorf("offline the phone found %v, want the files of the two repos it holds", userFoundPaths(found))
		}
		checkUserFile9Offline(t, found.Coverage, []string{archive.remote, docs.remote}, name, started)
		if !slices.Contains(found.Coverage, notSearched) {
			t.Errorf("offline the phone says %v, not that it holds no names of app", found.Coverage)
		}
		if _, err := phone.link.Move(phone.settings.Link.Start); err != nil {
			t.Fatal(err)
		}
		agent.closeFeed()
		closing.finish(ctx, t)
	})
}

// A repo's index'th file.
func userFile9Path(stem string, index int) string {
	return fmt.Sprintf("names/%s-%03d.md", stem, index)
}

// The room one name of the case's repos takes in the phone's store.
func userFile9RowByteCount(t testing.TB) int {
	t.Helper()
	return len(userProgramJson(t, &sidecar.FileName{Path: userFile9Path(userFile9Launch, 0), FileId: sidecar.NewId(), Kind: "file", Size: 20, Version: 1,
		ChangedSeconds: time.Now().Unix(), WriterId: sidecar.NewId()})) + 1
}

// Dana's phone, admitted from her laptop, with room for byteCount bytes of names once it is checked to start with 32 MiB.
func openUserFile9Phone(ctx context.Context, t testing.TB, desk *userParDesk, closing *caseClose, byteCount int64) *casePhone {
	t.Helper()
	settings := defaultCasePhoneSettings()
	settings.Core = func(settings *sidecar.SidecarSettings) {
		if settings.Evs.NamesCacheByteCount != userFile9Room || settings.Evs.NamesCacheWhere != "on this phone" {
			t.Errorf("the phone's app keeps %d bytes of names %q, want 32 MiB on this phone", settings.Evs.NamesCacheByteCount, settings.Evs.NamesCacheWhere)
		}
		settings.Evs.NamesCacheByteCount = byteCount
	}
	phone := openCasePhone(ctx, t, desk.world, closing, desk.network.T3Network, "phone", settings, sdk.SidecarComponentEvs)
	userFindAdmitPhone(ctx, t, desk.laptop.device, phone.app)
	awaitUserFilePhoneLabel(ctx, t, phone.app.Core())
	return phone
}

// Makes a repo in the phone's app and fills it from the laptop, in one save whose index files name every path.
func addUserFile9Repo(ctx context.Context, t testing.TB, desk *userParDesk, writer *sidecar.EvsClient, phone *casePhone, name, stem string) *userFileRepo {
	t.Helper()
	appId := userStoreCreateRepo(ctx, t, desk.network, phone.app.GetEvs(), name)
	userStoreCatchUp(ctx, t, phone.userSdkPhone)
	repoId := userDayRepoId(t, appId)
	awaitWorldRepoKeys(t, ctx, desk.world, desk.network, repoId)
	added := &userFileRepo{id: repoId, appId: appId, remote: userFileRemote(t, desk.laptop.core, writer, repoId), repo: writer.Repo(repoId)}
	writes := []*sidecar.EvsPathWrite{}
	for index := range userFile9Count {
		writes = append(writes, &sidecar.EvsPathWrite{Path: userFile9Path(stem, index), Content: bytes.NewReader([]byte(fmt.Sprintf("Page %03d of it.\n", index)))})
	}
	if _, err := added.repo.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: writes}); err != nil {
		t.Fatalf("fill %s: %v", name, err)
	}
	awaitPassiveVaultT3(t, ctx, "the laptop to read every name of "+name, func(step context.Context) (bool, error) {
		names, err := added.repo.FileNames(step, nil, false)
		return err == nil && len(names.Files) == userFile9Count, err
	})
	return added
}

// Finds one file by its name on the phone: it gives the path want, or nothing where want is empty, and says beside,
// or nothing where that is empty.
func checkUserFile9Find(t testing.TB, phone *casePhone, closing *caseClose, request map[string]any, want, beside string) {
	t.Helper()
	found := findUserFiles(t, phone.app, request)
	encoded := string(userProgramJson(t, request))
	closing.Screens().Showed("phone", "find "+encoded, string(userProgramJson(t, found)))
	paths, coverage := []string{}, []string{}
	if want != "" {
		paths = append(paths, want)
	}
	if beside != "" {
		coverage = append(coverage, beside)
	}
	if !slices.Equal(userFoundPaths(found), paths) || !slices.Equal(found.Coverage, coverage) {
		t.Errorf("find %s on the phone gave %v and said %q, want %v and %q", encoded, userFoundPaths(found), found.Coverage, paths, coverage)
	}
}

// Attaches view, of the person's other device, to a session on build1, over device SSH.
func attachUserFile9(ctx context.Context, t testing.TB, desk *userParDesk, caller *sidecar.Sidecar, view *sdk.SidecarHarness, runId, agentId string) {
	t.Helper()
	build := desk.build.core
	target := "device:" + build.Identity().SidecarId.String()
	callerId, networkId := caller.Identity().SidecarId, build.Identity().NetworkId
	endpoint, err := build.NewSshDeviceEndpoint(func(ctx context.Context, _ net.Conn) (sidecar.Id, sidecar.AclSubject, error) {
		return networkId, sidecar.AclSidecarSubject(callerId), ctx.Err()
	})
	if err != nil {
		t.Fatalf("serve build1's Harness: %v", err)
	}
	caller.UseDeviceSshDialForTest(t, func(dialCtx context.Context, _, deviceId sidecar.Id) (net.Conn, error) {
		if "device:"+deviceId.String() != target {
			return nil, sidecar.ErrRemoteHarnessUnavailable
		}
		callerEnd, buildEnd, err := userBot5Stream(dialCtx)
		if err != nil {
			return nil, err
		}
		go endpoint.Serve(ctx, buildEnd)
		return callerEnd, nil
	})
	// a device opens nothing on a configuration that moves meanwhile
	if _, err := caller.ConfigFollower().Client().WaitFor(ctx, build.ConfigFollower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	if attached, err := view.Attach(target, runId); err != nil || attached != agentId {
		t.Fatalf("attach to build1's session: %q, %v", attached, err)
	}
}

// Dana names build1 in her network's config, and her phone calls it so.
func nameUserFile9Build(ctx context.Context, t testing.TB, desk *userParDesk, phone *casePhone, target, name string) {
	t.Helper()
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ConfigNameTable{Names: []*protocol.ConfigName{
		{SidecarId: desk.build.core.Identity().SidecarId.Bytes(), Name: name}}})
	if err != nil {
		t.Fatal(err)
	}
	// opening the desk saved a base too, and the network takes one a minute
	pin, err := saveWorldBase(ctx, desk.world.settings.RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		return desk.laptop.device.Follower().Client().ConfirmedWriter().SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, encoded)
		})
	})
	if err != nil {
		t.Fatalf("name build1: %v", err)
	}
	if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatalf("follow build1's name on the phone: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the phone to call "+target+" by its name", func(step context.Context) (bool, error) {
		list, err := phone.app.Core().RemoteHarnessList(step)
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(list.Harnesses, func(row *sidecar.RemoteHarnessListEntry) bool { return row.Id == target && row.Name == name }), nil
	})
}

// The offline line names each repo that answered with a time since the case started, and then the host nobody asked.
func checkUserFile9Offline(t testing.TB, coverage, remotes []string, host string, started time.Time) {
	t.Helper()
	index := slices.IndexFunc(coverage, userFile9Offline.MatchString)
	if index < 0 {
		t.Errorf("offline the phone says only %q", coverage)
		return
	}
	line, asked := strings.CutSuffix(userFile9Offline.FindStringSubmatch(coverage[index])[1], "; "+host+" not searched")
	if !asked {
		t.Errorf("offline the phone says %q, not that %s was not searched", coverage[index], host)
	}
	minutes := []string{}
	for at := started.Truncate(time.Minute); !at.After(time.Now()); at = at.Add(time.Minute) {
		minutes = append(minutes, at.Format("15:04"))
	}
	named := []string{}
	for _, repo := range strings.Split(line, ", ") {
		parts := userFile9AsOf.FindStringSubmatch(repo)
		if parts == nil || !slices.Contains(minutes, parts[2]) {
			t.Errorf("offline the phone says %q, want a repo and a time of this case's", repo)
			continue
		}
		named = append(named, parts[1])
	}
	if !slices.Equal(slices.Sorted(slices.Values(named)), slices.Sorted(slices.Values(remotes))) {
		t.Errorf("offline the phone answers for %v, want %v", named, remotes)
	}
}

// Step 3 and the Also: an agent leaves its report in build1's container, and Dana's laptop lists it from build1's own
// index over the link she attached, and by no other way.
func TestE2eUserFile9Enclave(t *testing.T) {
	qualification := readUserToolQualification(t, "FILE-9")
	closing := newCaseClose(t, "FILE-9", nil)
	settings := newUserEncSettings("dana-file-9")
	settings.Measured, settings.Timeout = newUserTeeEnclaves(t), 9*time.Minute
	settings.ConfigureWorld = closing.join
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const (
			name = "build1"
			host = "enclave:" + name
			ask  = "Leave what the pumps did beside the build's output."
			said = "Both are there."
		)
		desk := world.desk
		world.public.expectImportWindows(closing)
		world.registerAgents(ctx, t)
		room, _ := world.create(ctx, t, name, false, "--egress=auto")
		world.expectRoomEnds(closing, room)
		world.openEdge(ctx, t, room)
		world.measure(ctx, t, room)
		par15RegisterSsh(t, ctx, desk.core)
		world.reach(ctx, t, room, desk.core)
		for _, method := range slices.Concat([]*sidecar.DaemonMethod{sidecar.DaemonFileFindMethod()}, sidecar.DaemonFileEditorMethods(desk.daemon.Sidecars)) {
			if err := desk.daemon.RegisterMethod(method); err != nil {
				t.Fatalf("serve %s: %v", method.Name, err)
			}
		}
		phone := world.manage(ctx, t, room, name)
		reporter := phone.launch(ctx, t, "reporter")
		if err := phone.model.Script(append(
			userEncPlannedCalls(t, &computetest.ScriptedMatch{UserText: ask}, ask,
				parDeskCall(t, "report", "write", map[string]any{"path": userFile9Report, "content": userFile9Body}),
				parDeskCall(t, "valves", "write", map[string]any{"path": userFile9Other, "content": "The heron valve sticks.\n"})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "valves"}, said),
		)...); err != nil {
			t.Fatal(err)
		}
		answered := phone.ask(ctx, t, reporter, ask)
		for _, id := range []string{"report", "valves"} {
			if call := answered.call(t, id); call.failed {
				t.Fatalf("the enclave's agent wrote its %s as %s", id, call.text)
			}
		}
		if held, err := os.ReadFile(room.path(userFile9Report)); err != nil || string(held) != userFile9Body || answered.answer != said {
			t.Fatalf("the container holds the report as %q, and the agent answered %q: %v", held, answered.answer, err)
		}
		built := phone.run(t, reporter)

		request := string(userProgramJson(t, map[string]any{"host": host, "query": "report"}))
		if answer, err := desk.app.Files().Card(request); err == nil {
			t.Errorf("before she attached to it the laptop lists build1's files: %s", answer)
		}
		// through ur daemon, as the app on a computer that runs `ur` does (owner decision 1681)
		attached, err := desk.app.NewHarness("{}")
		if err != nil {
			t.Fatalf("open the Harness on the laptop: %v", err)
		}
		if _, err := attached.Attach(host, built.Id().String()); err != nil {
			t.Fatalf("attach the laptop to the agent's session: %v", err)
		}
		defer attached.Unmanage(host)
		answer, err := desk.app.Files().Card(request)
		if err != nil {
			t.Fatalf("/open report in a session on build1: %v", err)
		}
		listed := &sidecar.FileCardResult{}
		if err := json.Unmarshal([]byte(answer), listed); err != nil {
			t.Fatal(err)
		}
		if len(listed.Cards) != 1 || listed.Cards[0].Path != userFile9Report || listed.Cards[0].Location != host || !strings.Contains(listed.Cards[0].Preview, strings.TrimSpace(userFile9Body)) {
			t.Errorf("/open report in a session on build1 gave %s", answer)
		}
		userEncShowed(closing, "laptop", "/open report", answer, map[string]string{"a file of build1's": userFile9Report, "its text": strings.TrimSpace(userFile9Body)})

		// Only that answer left the enclave. The laptop's own find has no name of the container's and says so, attached or
		// not, and with the session closed build1 answers for no file.
		checkAlone := func(when string) {
			t.Helper()
			for _, query := range []string{"report", "heron valves"} {
				if found := findUserFiles(t, desk.app, map[string]any{"query": query}); slices.ContainsFunc(found.Files, func(file *sidecar.FileFindMatch) bool {
					return strings.HasSuffix(file.Path, userFile9Report) || strings.HasSuffix(file.Path, userFile9Other)
				}) || !slices.Contains(found.Coverage, name+" not searched") {
					t.Errorf("%s the laptop's own find of %s gave %v, %v, want none of build1's and %s not searched", when, query, userFoundPaths(found), found.Coverage, name)
				}
			}
		}
		checkAlone("attached")
		attached.Unmanage(host)
		if answer, err := desk.app.Files().Card(request); err == nil {
			t.Errorf("with the session closed the laptop still lists build1's files: %s", answer)
		}
		checkAlone("detached")

		phone.check(t)
		phone.view.Unmanage(phone.harness)
		qualification.interruptRead(ctx, t, world.World, world.phoneRecord.SessionReader(), world.vaultId, built.Id())
		world.requireHistory(ctx, t, built.Id(), said)
		world.requirePrivate(t, map[string]string{"a name in build1's container": userFile9Other, "a text in it": strings.TrimSpace(userFile9Body)})
		closing.settings.Privacy.UnshownKindReasons["planted: a file nobody opened"] = "Dana asked for the report alone, and build1 answers for no other file"
		closing.Plant(closing.currentCapture(), "a file nobody opened", userFile9Other)
		userEncShowed(closing, "phone", "the enclave's agent's history", world.historyText(ctx, t, built.Id()), map[string]string{"prompt": ask, "answer": said})
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}
