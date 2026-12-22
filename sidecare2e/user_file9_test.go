//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Names on every device, and offline (INTEGRATION.md FILE-9). Dana's laptop holds the names of all her repos, and her
// phone those of the ones she opened last, up to a number of bytes: the case checks the phone starts with §39.18's 32 MiB,
// and gives it room for two of its three repos instead, as 600,000 paths would. build1 is the enclave of PAR's desk
// (user_par_enclave_test.go), whose container's files the laptop and the phone reach over the attach link alone. The phone
// stands on a link of its own (case_device_test.go), so it is the phone that goes offline and not the store.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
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

	userFile9Prompt = "Write the pump report to out/report.txt."
	userFile9Report = "out/report.txt"
	userFile9Other  = "out/valves.txt"
	userFile9Body   = "Pump 3 holds pressure.\n"
)

// What an offline find says of the repos it answered for: each with the time it last knew them current.
var userFile9Offline = regexp.MustCompile(`^Offline: (.+)$`)

// The time in it, after the day where that is not today.
var userFile9AsOf = regexp.MustCompile(`^(\S+) as of (?:[A-Z][a-z]{2} \d{1,2} )?(\d\d:\d\d)$`)

func TestE2eUserFile9(t *testing.T) {
	closing := newCaseClose(t, "FILE-9", nil)
	closing.leaveOut("build1's model is its own and no step of the case spends", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case only finds; the files it finds are its fixture's, and the one the agent writes is in the container", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case reads no run's record: the container's names are in none", sidecartest.CaseCheckRecord)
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

		// 3. build1's agent writes a file in its container, and a session attached to it finds it there.
		closing.Plant(closing.currentCapture(), "a file's name in the container", userFile9Report)
		agent := desk.build.open(ctx, t, "reporter", userParDeskModelName(userFile9Model))
		desk.planned(t,
			agent.prompted(userFile9Prompt,
				parDeskCall(t, "report", "write", map[string]any{"path": userFile9Report, "content": userFile9Body}),
				parDeskCall(t, "valves", "write", map[string]any{"path": userFile9Other, "content": "Valve 2 sticks.\n"})),
			agent.after("valves", &computetest.ScriptedTurn{Text: []string{"The report is in " + userFile9Report + "."}}))
		agent.settled(t, agent.prompt(t, userFile9Prompt))
		if held, err := os.ReadFile(filepath.Join(desk.build.container.root, userFile9Report)); err != nil || string(held) != userFile9Body {
			t.Fatalf("the container holds the report as %q: %v", held, err)
		}
		target := "device:" + desk.build.core.Identity().SidecarId.String()
		cores := []*sidecar.Sidecar{desk.build.core, desk.laptop.core, phone.app.Core()}
		phoneView, err := phone.app.NewHarness(`{}`)
		if err != nil {
			t.Fatalf("open the Harness on the phone: %v", err)
		}
		for index, view := range []*sdk.SidecarHarness{desk.build.view, desk.laptop.view, phoneView} {
			registerUserParKey(ctx, t, view, cores[index], cores)
		}
		runId := agent.Run().Id().String()
		attachUserFile9(ctx, t, desk, desk.laptop.core, desk.laptop.view, runId, agent.id)
		cards := findUserFile9Cards(t, desk.laptop.app, closing, target)
		if len(cards) != 1 || cards[0].Path != userFile9Report || cards[0].Location != target || !strings.Contains(cards[0].Preview, strings.TrimSpace(userFile9Body)) {
			t.Errorf("/open report in a session on build1 gave %s", userProgramJson(t, cards))
		}
		// Also: only that answer left the enclave. The laptop's own find has no name of the container's, and says so.
		name := userFile9HostName(ctx, t, desk.laptop.core, target)
		if found := findUserFiles(t, desk.laptop.app, map[string]any{"pattern": "report.txt"}); len(found.Files) != 0 || !slices.Contains(found.Coverage, name+" not searched") {
			t.Errorf("the laptop's own find gave %v, %v, want none and %q not searched", userFoundPaths(found), found.Coverage, name)
		}
		desk.laptop.view.Unmanage(target)
		if answer, err := desk.laptop.app.Files().Card(string(userProgramJson(t, map[string]any{"host": target, "query": "report"}))); err == nil {
			t.Errorf("with the session closed the laptop still lists build1's files: %s", answer)
		}

		// 4. Offline, the phone answers from the names it holds and says as of when, and that build1 was not asked.
		attachUserFile9(ctx, t, desk, phone.app.Core(), phoneView, runId, agent.id)
		phoneView.Unmanage(target)
		if _, err := phone.link.Down(); err != nil {
			t.Fatal(err)
		}
		found := findUserFiles(t, phone.app, map[string]any{"pattern": "*-000.md"})
		closing.Screens().Showed("phone", "the find offline", string(userProgramJson(t, found)))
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

// What /open report lists in a session on build1.
func findUserFile9Cards(t testing.TB, app *sdk.Sidecar, closing *caseClose, target string) []*sidecar.FileCard {
	t.Helper()
	answer, err := app.Files().Card(string(userProgramJson(t, map[string]any{"host": target, "query": "report"})))
	if err != nil {
		t.Fatalf("/open report in a session on build1: %v", err)
	}
	closing.Screens().Showed("laptop", "/open report on build1", answer)
	result := &sidecar.FileCardResult{}
	if err := json.Unmarshal([]byte(answer), result); err != nil {
		t.Fatal(err)
	}
	return result.Cards
}

// What core's person calls target.
func userFile9HostName(ctx context.Context, t testing.TB, core *sidecar.Sidecar, target string) string {
	t.Helper()
	list, err := core.RemoteHarnessList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range list.Harnesses {
		if row.Id == target {
			if row.Name == "" {
				t.Fatal("build1 has no name on the person's other devices")
			}
			return row.Name
		}
	}
	t.Fatal("the person's other devices do not list build1")
	return ""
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

// Step 2. ur.io's page Worker is a member device with its own copy of the names, but its build has none of the files'
// finds: the sidecar's file_find*.go and file_names_cache.go leave out sidecar_http, and the sdk's sidecar_files*.go js.
func TestE2eUserFile9InTheBrowser(t *testing.T) {
	t.Skip("ur.io's page Worker has no file find: sidecar/file_find*.go and file_names_cache.go are !sidecar_http and sdk/sidecar_files*.go is !js; its 32 MiB of names is set (ApplyWorkerEvsSettings) and nothing reads it")
}
