//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-2's enclave, and what ends with Ed on Thursday: the enclave he sponsors is his device, so his removal revokes it
// with the others (owner decisions 83 and 775), and nothing of his reads, runs or spends after. The partner of
// Wednesday's demo reaches that one page while the share stands and nothing else of Acme's.
//
// The room is the broker's own record and meter over the provider's stand-in (user_pay_enclave_test.go), and the
// machine in it a device its sponsor admitted as that incarnation (user_merge_enclave_claim_test.go). ENC-1 to ENC-6
// hold a launch by its own guest.

package sidecare2e

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server/sidecart3"
)

// What the enclave's agent writes beside the project it checked.
const userDayTeamRoomReportPath = "reports/enclave.txt"

// Ed's enclave: the broker's room, the machine admitted as its incarnation and what its agent announced.
type userDayTeamRoom struct {
	rooms   *payEnclaves
	running *computeservice.EnclaveRecord
	machine *sidecart3.T3Device
	project *sidecar.EvsRepo
	claim   *sidecar.RecordAppendResult
}

// A member's own notes, which their device alone shows and no server may hold.
func writeUserDayTeamCanary(ctx context.Context, t testing.TB, closing *caseClose, device *sidecart3.T3Device, vaultId sidecar.Id) {
	t.Helper()
	const path = "private/notes.txt"
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	text := closing.currentCapture().CanaryText("private notes of " + device.Name)
	if _, err := evs.Repo(vaultId).Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))}); err != nil {
		t.Fatalf("write %s's private notes: %v", device.Name, err)
	}
	var read strings.Builder
	if _, err := evs.Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &read); err != nil || read.String() != text {
		t.Fatalf("%s does not read back its private notes: %v", device.Name, err)
	}
	closing.Screens().Showed(device.Name, "private notes", read.String())
	closing.Screens().Says(device.Name, "private notes", text)
}

// Ed starts an enclave, and its agent checks his last commit there: it takes the work in the directory, opens the
// project as his device and writes what it found.
func startUserDayTeamRoom(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, team *WorldTeam, ed *WorldTeamMember, edDevice *sidecart3.T3Device, edVault sidecar.Id,
	project *sidecar.EvsRepo, reader *sidecar.DirectoryClient, git, bundlePath, commit string) *userDayTeamRoom {
	t.Helper()
	grid := world.settings.EnclaveInterval
	world.clock.AdvanceTo(world.clock.Now().UTC().Truncate(grid).Add(grid))
	room := &userDayTeamRoom{rooms: newPayEnclaves(world.computeLedgerWorld, edDevice, userPay1RoomHourly)}
	room.running = room.rooms.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
	builder := &merge7Team{WorldTeam: team}
	room.machine = builder.enroll(ctx, t, "ed-enclave", ed)
	builder.admit(ctx, t, edDevice, room.machine, merge7Admission(room.machine, ed, room.running.Ref.EnclaveId))
	// the project, and the two logs its record writer reads before it signs: the directory's and its sponsor's
	for name, repoId := range map[string]sidecar.Id{"the project": project.RepoId(), "the directory": team.DirectoryId(), "Ed's vault": edVault} {
		if _, err := worldKeysAwaitGeneration(ctx, room.machine, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Ed's enclave did not receive the key of %s: %v", name, err)
		}
	}
	evs, err := room.machine.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	room.project = evs.Repo(project.RepoId())
	record, directory := userDayTeamRecord(ctx, t, room.machine)
	agent := newUserDayTeamAgent(ctx, t, edDevice, directory, project.RepoId(), "night-check")
	room.claim = claimUserDayTeamRun(ctx, t, room.machine, record, agent, "Check the demo overnight.")
	// a reader judges an announcement at the place in the config log its writer named, so the Team's devices reach it first
	if err := team.Sync(ctx, room.machine.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	readUserDayTeamRun(ctx, t, reader, *room.claim.AnnouncementId, room.machine.Sidecar().Identity().SidecarId, room.claim.Version, sidecar.DirectoryItemActive)
	worktree := openUserDayTeamBundle(ctx, t, git, room.project, bundlePath, edDevice)
	if head := runUserDayTeamGit(ctx, t, git, worktree, "rev-parse", "HEAD"); head != commit {
		t.Fatal("Ed's enclave did not open his last commit")
	}
	report := "commit=" + commit + "\nchecked in Ed's enclave\n"
	written, err := room.project.Write(ctx, &sidecar.EvsWriteArgs{Path: userDayTeamRoomReportPath, Content: strings.NewReader(report), Size: int64(len(report))})
	if err != nil {
		t.Fatalf("Ed's enclave did not write its report: %v", err)
	}
	assertUserHomeUpgradeFile(ctx, t, project, userDayTeamRoomReportPath, report, written, room.machine.Sidecar().Identity().SidecarId)
	return room
}

// The enclave ended with its sponsor: its admission is revoked, no colleague sees its work as running, and it reads and
// writes nothing more.
func (self *userDayTeamRoom) requireGone(ctx context.Context, t testing.TB, ana *sidecart3.T3Device, reader *sidecar.DirectoryClient, path string) {
	t.Helper()
	machineId := self.machine.Sidecar().Identity().SidecarId
	if row := ana.Follower().VerifiedState().SidecarRow(machineId); row == nil || row.GetRevokedAt() == 0 {
		t.Fatalf("Ed's enclave is still admitted after he left: %+v", row)
	}
	if item, err := reader.Get(*self.claim.AnnouncementId, &machineId); item != nil || !errors.Is(err, sidecar.ErrDirectoryItemNone) {
		t.Errorf("the directory still shows the run in Ed's enclave: %v", err)
	}
	userTeam1RefusedRead(ctx, t, self.project, path, "Ed's enclave")
	writeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	const late = "Written after Ed left."
	if written, err := self.project.Write(writeCtx, &sidecar.EvsWriteArgs{Path: userDayTeamRoomReportPath, Content: strings.NewReader(late), Size: int64(len(late))}); err == nil || writeCtx.Err() != nil {
		t.Errorf("Ed's enclave was not refused a write after he left: %+v, %v", written, err)
	}
}

// Ed's own device, still open on his desk, announces no run that a colleague sees and spends nothing of the Team's.
// Dee's reads the balance in the same moment.
func requireUserDayTeamLeaverIdle(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, projectId sidecar.Id,
	edDevice *sidecart3.T3Device, edDirectory *sidecar.DirectoryClient, edRecord *sidecar.SidecarRecord, reader *sidecar.DirectoryClient,
	agent userDayTeamAgent, colleague *sidecart3.T3Device) {
	t.Helper()
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	agent.runId = sidecar.NewId()
	announced := func() error {
		if err := edDirectory.Runs().Started(&sidecar.DirectoryRunStart{
			RunId: agent.runId, Claims: sidecar.DirectoryRunClaimsPrompt, AgentId: &agent.agentId, AgentLabel: agent.name,
			Harness: "codex", RepoId: &projectId, Project: "acme-project", Branch: "main",
		}); err != nil {
			return err
		}
		projection, err := edDevice.Sidecar().RecordProjection()
		if err != nil {
			return err
		}
		if _, err := projection.Append(bounded, &sidecar.RecordAppendArgs{
			Kind: sidecar.RecordKindClaim, RunId: &agent.runId, Targets: []string{"demo.txt"}, Text: "Work on after leaving.",
		}); err != nil {
			return err
		}
		return edRecord.Flush(bounded)
	}()
	if err := reader.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	edId := edDevice.Sidecar().Identity().SidecarId
	items, err := reader.List(&sidecar.DirectoryFilter{RepoId: &projectId, ActiveOnly: true})
	if err != nil {
		t.Fatalf("Ben lists the directory: %v", err)
	}
	for _, item := range items {
		if item.SignerSidecarId == edId {
			t.Errorf("Ben's directory shows a run of Ed's device after he left (%v)", announced)
		}
	}
	if announced == nil {
		t.Error("Ed's device announced a run after he left, and was told it landed")
	}
	if _, err := world.client(colleague).Balance(bounded); err != nil {
		t.Fatalf("Dee does not read the Team's balance: %v", err)
	}
	if balance, err := world.client(edDevice).Balance(bounded); err == nil || bounded.Err() != nil {
		t.Errorf("Ed's device was not refused the Team's compute after he left: %+v, %v", balance, err)
	}
}

// Cleo's app shows its thirty days' costs by member and by agent, whose last week is as her device reads it.
func readUserDayTeamSpendInApp(ctx context.Context, t testing.TB, device *sidecart3.T3Device, client *sidecar.ComputeClient) {
	t.Helper()
	app := net6SdkApp(t, ctx, device.Sidecar(), sidecar.DaemonComputeMethods(nil))
	for _, by := range []sidecar.ComputeSpendBy{sidecar.ComputeSpendByMember, sidecar.ComputeSpendByAgent} {
		spend, err := client.Spend(ctx, by)
		if err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(spend)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := app.Compute().Spend(`{"by":"` + string(by) + `"}`)
		if err != nil {
			t.Fatalf("Cleo's app shows no costs by %s: %v", by, err)
		}
		var shown, read map[string]any
		if json.Unmarshal([]byte(answer), &shown) != nil || json.Unmarshal(want, &read) != nil || len(spend.Days) == 0 ||
			!reflect.DeepEqual(userDayTeamSpendWeek(shown, read, len(spend.Days)), any(read)) {
			t.Errorf("Cleo's app shows other costs by %s than her device reads:\n%s\n%s", by, answer, want)
		}
		if closing := caseCloseRunning.Load(); closing != nil {
			closing.Screens().Showed(device.Name, "costs by "+string(by), answer)
			closing.Screens().Says(device.Name, "costs by "+string(by), string(sidecar.ComputeChargeKindEnclaveRun.Service()), string(sidecar.ComputeChargeKindWebSearch.Service()))
		}
	}
}

// The app's costs over the last dayCount of its days alone, the window week starts at.
func userDayTeamSpendWeek(shown map[string]any, week map[string]any, dayCount int) any {
	var last func(value any) any
	last = func(value any) any {
		switch value := value.(type) {
		case map[string]any:
			cut := map[string]any{}
			for key, field := range value {
				if days, ok := field.([]any); ok && (key == "days" || key == "all_days") && dayCount < len(days) {
					field = days[len(days)-dayCount:]
				}
				cut[key] = last(field)
			}
			return cut
		case []any:
			cut := []any{}
			for _, each := range value {
				cut = append(cut, last(each))
			}
			return cut
		}
		return value
	}
	cut := last(shown).(map[string]any)
	cut["window_start"] = week["window_start"]
	return cut
}

// Globex's page of the demo, by the address its alias gives.
func (self *userDayTeamShare) fetch(ctx context.Context, address netip.AddrPort) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := self.share.y.owner.currentWire().DialTcp(ctx, address)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return "", err
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address.String()+userDayTeamDemoPath, nil)
	if err != nil {
		return "", err
	}
	request.Close = true
	if err := request.Write(conn); err != nil {
		return "", err
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	if err == nil && response.StatusCode != http.StatusOK {
		err = fmt.Errorf("HTTP %d", response.StatusCode)
	}
	return string(body), err
}

// The partner has the demo's one port: another service of Ana's device, and any repo of Acme's, answers it nothing.
func (self *userDayTeamShare) requireNothingElse(ctx context.Context, t testing.TB, projectId sidecar.Id, path string, directoryId sidecar.Id) {
	t.Helper()
	board, err := newItBridgeService("Acme private board", self.share.x.settings.ReadByteCount)
	if err != nil {
		t.Fatal(err)
	}
	defer board.close()
	self.share.x.owner.dialer.AddTarget("tcp", board)
	if page, err := self.fetch(ctx, self.alias); err != nil || !strings.HasPrefix(page, "Acme Wednesday demo\n") {
		t.Fatalf("Globex does not read the demo: %q, %v", page, err)
	}
	address := netip.AddrPortFrom(self.alias.Addr(), board.TcpAddress().Port())
	if attempt := self.share.y.AttemptAt(ctx, "a port outside the share", self.share.y.owner, self.target, "tcp", address, false); attempt.Reached || len(board.Arrivals()) != 0 {
		t.Errorf("Globex reached Acme's private board: %+v", attempt)
	}
	evs, err := self.guest.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	userTeam1RefusedRead(ctx, t, evs.Repo(projectId), path, "Globex's device")
	for _, id := range []sidecar.Id{projectId, directoryId} {
		if self.guest.Follower().VerifiedState().Repo(id) != nil {
			t.Errorf("Globex's own configuration lists Acme's repo %s", id)
		}
	}
}

// Friday: the share ended, and the page Globex read on Wednesday no longer opens.
func (self *userDayTeamShare) requireEnded(ctx context.Context, t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		page, err := self.fetch(ctx, self.alias)
		if err != nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Errorf("the share ended, and Globex still reads %d bytes of the demo", len(page))
			return
		case <-tick.C:
		}
	}
}
