//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PICK-14: nothing of a person's picker leaves their devices but the vault's sealed push. The world is
// user_pick_tee_world_test.go's, with a Team whose member the person is, and the close's own copy of every request the
// services take.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// An id in a request's path, which differs from call to call.
var userPick14Id = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{32,}`)

// A Team with a record of its own, whose Owner is its admin, and a member with two devices and credit.
type userPick14Team struct {
	admin   *sidecart3.T3Device
	record  *sidecar.SidecarRecord
	logId   sidecar.Id
	vault   sidecar.Id
	callers []*directComputeCaller
}

// Makes Ana's Team with Dana in it, who has two devices and a vault, and turns the Team's record on.
func newUserPick14Team(t testing.TB, ctx context.Context, world *userPickTeeWorld) *userPick14Team {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "ana-picks", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.OwnerDeviceSettings = world.configureDirectDevice
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	self := &userPick14Team{admin: team.Owner.Devices()[0]}
	log, err := team.RecordRepo(self.admin)
	if err != nil {
		t.Fatalf("create the Team's record: %v", err)
	}
	self.logId = log.RepoId()
	if _, err := team.Grant(ctx, self.admin, self.logId, team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("grant the admin the Team's record: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.admin, self.logId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("the admin's key of the Team's record: %v", err)
	}
	self.record, _ = userDayTeamRecord(ctx, t, self.admin)
	if err := self.record.Log().On(ctx, &sidecar.RecordLogOnArgs{LogId: self.logId, Confirmed: true}); err != nil {
		t.Fatalf("turn the Team's record on: %v", err)
	}

	joining, err := world.NewPerson(ctx, "dana-picks")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, self.admin, joining.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, joining, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, self.admin, member); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "dana", Count: 2, Root: member.Root, MemberId: member.MemberId, Settings: world.configureDirectDevice})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		t.Fatal(err)
	}
	world.awaitApiProjection(ctx, devices[1])
	evs, err := devices[0].EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &member.MemberId, Confirmed: true})
	if err != nil {
		t.Fatal(err)
	}
	self.vault = vault.RepoId()
	if _, err := world.SaveAclPolicy(ctx, team.WorldNetwork, self.admin, world.tee.teeSettings.AclPolicy); err != nil {
		t.Fatalf("save the Team's compute policy: %v", err)
	}
	networkId := self.admin.Sidecar().Identity().NetworkId
	world.paidLot(ctx, networkId, world.tee.teeSettings.FundingNanoUsd)
	world.ledger.allowNetwork(networkId)
	for _, device := range devices {
		if _, err := device.EvsClient(); err != nil {
			t.Fatal(err)
		}
		// what a member's device writes itself: its owner's vault, and the directory, whose key an admin's device wraps for it
		// once it is admitted. The Team's record is no member's to read: they deposit in it and never hold its key
		for _, repo := range []sidecar.Id{self.vault, team.DirectoryId()} {
			if _, err := worldKeysAwaitGeneration(ctx, device, repo, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s's key of repo %s: %v", device.Name, repo, err)
			}
		}
		self.callers = append(self.callers, world.tee.attachDirectCaller(ctx, device))
	}
	return self
}

// Every entry of the Team's record, opened, as its admin reads them once their device has taken the member's.
func (self *userPick14Team) entries(t testing.TB, ctx context.Context, member *sidecart3.T3Device) []*sidecar.RecordReadEntry {
	t.Helper()
	if _, err := self.admin.Follower().Client().WaitFor(ctx, member.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	if err := self.record.Ingester().Ingest(ctx, self.logId); err != nil {
		t.Fatalf("take the member's entries: %v", err)
	}
	if err := flushCaseRecord(ctx, self.record); err != nil {
		t.Fatalf("land the member's entries: %v", err)
	}
	reader := self.record.Reader()
	if err := reader.Sync(ctx, self.logId); err != nil {
		t.Fatalf("read the Team's record: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, self.logId, nil); err != nil {
		t.Fatalf("open the Team's record: %v", err)
	}
	return reader.Entries(self.logId)
}

// What the services were asked, by the copy the case's close keeps of each request as its answer ends.
type userPick14Ingress struct {
	capture *sidecartest.PrivacyCapture
	seen    map[string]int
}

// One request to a service.
type userPick14Request struct {
	service, method, path string
	// the names of its headers, sorted
	headers []string
	// the header that tells the broker of a model call, beside the sealed envelope it relays unread
	call string
}

// The request in one line.
func (self userPick14Request) String() string {
	return self.service + " " + self.method + " " + self.path
}

// The requests that ended since the last call, by service. What the services ask api among themselves, each on a timer of
// its own, is left out: a path under /internal/ takes a service's bearer and no device's.
func (self *userPick14Ingress) since(t testing.TB) []userPick14Request {
	t.Helper()
	requests := []userPick14Request{}
	for _, service := range []string{"api", WorldBlockEvs, WorldBlockGkm, worldBlockComputeLedger} {
		heads := self.capture.Bodies(sidecartest.PrivacyClassHandler, service+" request head")
		for _, head := range heads[self.seen[service]:] {
			lines := strings.Split(strings.TrimSpace(string(head)), "\n")
			method, target, ok := strings.Cut(lines[0], " ")
			if !ok {
				t.Fatalf("%s keeps a request as %q", service, lines[0])
			}
			path, _, _ := strings.Cut(strings.TrimSpace(target), "?")
			if strings.HasPrefix(path, "/internal/") {
				continue
			}
			request := userPick14Request{service: service, method: method, path: path}
			for _, line := range lines[1:] {
				name, value, _ := strings.Cut(line, ":")
				request.headers = append(request.headers, name)
				if name == "Ur-Compute-Infer" {
					request.call = strings.TrimSpace(value)
				}
			}
			slices.Sort(request.headers)
			requests = append(requests, request)
		}
		self.seen[service] = len(heads)
	}
	return requests
}

// Waits until no service was asked anything for longer than what a device's start owes by itself may take: it reads a repo
// again once it leased it; any other holder of a repo's key answers its ask for the key after a random wait, even where a
// quicker one delivered it; and a writer that was told of a member still without the key looks once more after its own
// wait, the longest of the three. What is asked after that, a person's act asked for. The last of these may come a whole
// wait after the start, and what it delivers may owe one more, before the quiet begins.
func (self *userPick14Ingress) settle(t testing.TB, ctx context.Context) {
	t.Helper()
	keys := sidecar.DefaultGkmSettings()
	quiet := max(sidecar.DefaultEvsSettings().SubscribeRereadDelay, keys.LateDeliverJitter, keys.PendingCommitDelay+keys.PendingCommitJitter) + 2*time.Second
	begun := time.Now()
	asked := begun
	lately := []string{}
	userRecoveryWaitWithin(ctx, t, 3*quiet, "the devices to ask nothing more", func() (bool, error) {
		if requests := self.since(t); len(requests) != 0 {
			asked = time.Now()
			lately = append(lately, fmt.Sprintf("%.1f s in: %v", asked.Sub(begun).Seconds(), requests))
			lately = lately[max(0, len(lately)-12):]
		}
		if quiet <= time.Since(asked) {
			return true, nil
		}
		return false, fmt.Errorf("they last asked for\n%s", strings.Join(lately, "\n"))
	})
}

// The broker's requests among requests, without their ids and in no order.
func userPick14Broker(requests []userPick14Request) []string {
	shapes := []string{}
	for _, request := range requests {
		if request.service == worldBlockComputeLedger {
			shapes = append(shapes, fmt.Sprintf("%s %s %v", request.method, userPick14Id.ReplaceAllString(request.path, "{id}"), request.headers))
		}
	}
	slices.Sort(shapes)
	return shapes
}

// All that a run told the broker in the clear of the calls it prepared and made, in no order, without what is random in
// each: its ids, its nonce and the instance it took.
func userPick14Told(t testing.TB, prepares []*protocol.InferPrepareRequest, requests []userPick14Request) []string {
	t.Helper()
	told := []string{}
	tell := func(message proto.Message, agentId []byte) {
		if unknown := message.ProtoReflect().GetUnknown(); len(unknown) != 0 {
			t.Errorf("a call tells the broker what it has no field for: %x", unknown)
		}
		told = append(told, fmt.Sprintf("%s %v, by an agent's id of %d bytes", message.ProtoReflect().Descriptor().Name(), message, len(agentId)))
	}
	for _, prepare := range prepares {
		agentId := prepare.GetAgentId()
		prepare = proto.CloneOf(prepare)
		prepare.RequestId, prepare.AgentId = nil, nil
		tell(prepare, agentId)
	}
	for _, request := range requests {
		if request.call == "" {
			continue
		}
		header := &protocol.ComputeInferHeader{}
		encoded, err := base64.RawURLEncoding.DecodeString(request.call)
		if err == nil {
			err = proto.Unmarshal(encoded, header)
		}
		if err != nil {
			t.Fatalf("read what a call tells the broker: %v", err)
		}
		agentId := header.GetAgentId()
		header.InstanceId, header.E2ENonce, header.RequestId, header.AgentId = "", "", nil, nil
		tell(header, agentId)
	}
	slices.Sort(told)
	return told
}

// The tag every row of the picker shows is worked out on the device, from its release and the signed policy. No service
// learns what a person looks at or picks there, the broker sees a picked model's calls as any others, and a device with no
// network shows what it showed.
func TestE2eUserPick14(t *testing.T) {
	const (
		pair   = userPickGemma26b + userPickMentor + userPickQwenBig
		answer = "The March file has the most rows."
		asked  = "Which month's file has the most rows?"
	)
	qualification := readUserPlanQualification(t, "PICK-14", 2, "hosted")
	closing := newCaseClose(t, "PICK-14", nil)
	closing.leaveOut("the case reads the amount of each of its calls in the network's ledger, as the person's device lists its charges", sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	addUserPickFigures(t, sidecar.PickerHardBug, userPickFigure{combination: pair, successPct: 55, ratio: 4.55, minutes: 2})
	runUserPickTee(t, closing, []string{userPickTeeQwen, userPickTeeQwenBig}, func(ctx context.Context, t testing.TB, world *userPickTeeWorld) {
		team := newUserPick14Team(t, ctx, world)
		desktop := world.sit(t, ctx, closing, "dana's desktop", team.callers[0], userPickDesktop)
		phone := world.sit(t, ctx, closing, "dana's phone", team.callers[1], userPickPhone)
		seats := []*userPickSeat{desktop, phone}
		// what no service may see in the clear: two picks no call names, two types, and the words of a tag
		capture := world.T3().Net().Capture()
		for label, secret := range map[string]string{"Dana's pick for Hard bugs": pair, "Dana's pick for Quick fixes": userPickGemma26b,
			"a task type of Dana's, Hard bugs": string(sidecar.PickerHardBug), "a task type of Dana's, Quick fixes": string(sidecar.PickerQuickFix),
			"a projected tag": "×" + userPickProjected} {
			capture.Forbid(label, []byte(secret))
		}
		results, runs := userPickTeeBench(t, ctx)
		benched := *runs
		world.publishBench(t, ctx, results, seats...)
		cli := desktop.terminal(t, ctx)
		for _, seat := range seats {
			seat.awaitRows(t, ctx, userPickQwen, userPickQwenBig, userPickEngy)
			if row := seat.picker(t, sidecar.PickerOps, false).Entry(userPickQwen); row == nil || row.Tag.Display != "36×" || row.Tag.Projected {
				t.Fatalf("%s has the bench's Qwen3.8 27B as %+v", seat.name, row)
			}
		}

		// Step 1: each device has read what stands in Dana's vault once. She goes through every type with Show all off and on,
		// and opens what stands behind each row, and no service is asked anything.
		for range 2 {
			for _, seat := range seats {
				seat.tags(t)
			}
		}
		ingress := &userPick14Ingress{capture: capture, seen: map[string]int{}}
		ingress.settle(t, ctx)
		first := map[*userPickSeat]map[string]string{}
		for _, seat := range seats {
			for _, task := range sidecar.PickerTasks() {
				seat.picker(t, task, false)
			}
			first[seat] = seat.tags(t)
		}
		for _, task := range []sidecar.PickerTask{sidecar.PickerFiles, sidecar.PickerHardBug, sidecar.PickerOps} {
			closing.Screens().Showed(desktop.name, "ur models show", cli.planRun(t, ctx, "models", "show", userPickQwen, "--task="+string(task)))
		}
		closing.Screens().Says(desktop.name, "ur models show", "36×", "20×"+userPickProjected)
		if requests := ingress.since(t); len(requests) != 0 {
			t.Errorf("looking through the picker asked the services for %v", requests)
		}

		// Her three picks are each a push to her vault, and nothing else is asked of any service. A push of her vault first
		// asks gkm about the vault's key, and a device without a token for it asks api for one: another setting that she
		// keeps beside her picks shows those requests, and a pick makes no other.
		picked := map[sidecar.PickerTask]string{sidecar.PickerFiles: userPickQwen, sidecar.PickerHardBug: pair, sidecar.PickerQuickFix: userPickGemma26b}
		vaultPath := "/evs/v1/repos/" + fmt.Sprintf("%x", team.vault.Bytes()) + "/"
		inVault := func(request userPick14Request) bool {
			return request.service == WorldBlockEvs && strings.HasPrefix(request.path, vaultPath)
		}
		pushed := func(what string) []userPick14Request {
			t.Helper()
			requests := []userPick14Request{}
			userRecoveryWait(ctx, t, what+" in the vault", func() (bool, error) {
				requests = append(requests, ingress.since(t)...)
				return slices.ContainsFunc(requests, func(request userPick14Request) bool {
					return inVault(request) && request.method == http.MethodPost && request.path == vaultPath+"push"
				}), nil
			})
			return requests
		}
		if err := desktop.app.Models().SetSettings(`{"mcp_mail":false}`); err != nil {
			t.Fatalf("keep another setting: %v", err)
		}
		anyPush := map[string]bool{}
		for _, request := range pushed("another setting") {
			switch userPick14Id.ReplaceAllString(request.String(), "{id}") {
			case WorldBlockGkm + " GET /gkm/groups/{id}/gen", "api POST /oauth/token":
				anyPush[request.String()] = true
			default:
				if !inVault(request) {
					t.Errorf("a push of the vault asked the services for %s", request)
				}
			}
		}
		ingress.settle(t, ctx)
		for _, task := range sidecar.PickerTasks() {
			if picked[task] == "" {
				continue
			}
			if err := desktop.pick(task, desktop.picker(t, task, false).Entry(picked[task])); err != nil {
				t.Fatalf("pick %s for %s: %v", picked[task], task.Label(), err)
			}
			for _, request := range pushed("the pick for " + task.Label()) {
				if !inVault(request) && !anyPush[request.String()] {
					t.Errorf("the pick for %s asked the services for %s", task.Label(), request)
				}
			}
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)
		userRecoveryWait(ctx, t, "the picks on the phone", func() (bool, error) {
			picks := phone.picks(t)
			return len(picks) == len(picked) && !slices.ContainsFunc(sidecar.PickerTasks(), func(task sidecar.PickerTask) bool { return picks[string(task)] != picked[task] }), nil
		})

		// Step 2: a run on the Files pick, between two that name the model themselves in a run of no type. The first of them
		// opens the evidence each later call has at hand.
		called := userPickQwen + " " + sidecar.RecordModelCallRouteTee
		shapes, told := [][]string{}, [][]string{}
		for index, run := range []struct {
			name, model string
			task        sidecar.PickerTask
		}{{"desk-warm", userPickQwen, ""}, {"desk-named", userPickQwen, ""}, {"desk-files", "", sidecar.PickerFiles}} {
			world.answerTee(t, answer)
			ingress.since(t)
			prepared := len(capture.Bodies(sidecartest.PrivacyClassHandler, worldBlockComputeLedger+" request body"))
			chat := desktop.agent(t, ctx, run.name, run.task, run.model)
			desktop.exchange(t, ctx, chat, userPickQuestion, asked, answer)
			if calls := world.tee.chutes.Calls(); len(calls) != index+1 {
				t.Fatalf("after %s Chutes has %d calls", run.name, len(calls))
			}
			// A run prepares its call, and as the answer ends the call that may follow (D-CACHE-21), each by the name of the
			// model at its effort. A request is kept as its handler ends, which may be a moment after the run has its answer.
			prepares := func() []*protocol.InferPrepareRequest {
				named := []*protocol.InferPrepareRequest{}
				for _, body := range capture.Bodies(sidecartest.PrivacyClassHandler, worldBlockComputeLedger+" request body")[prepared:] {
					request := &protocol.InferPrepareRequest{}
					if proto.Unmarshal(body, request) == nil && request.GetModel() == userPickQwen {
						named = append(named, request)
					}
				}
				return named
			}
			requests := []userPick14Request{}
			userRecoveryWait(ctx, t, "the broker to have relayed "+run.name+"'s call and prepared the next", func() (bool, error) {
				named := len(prepares())
				requests = append(requests, ingress.since(t)...)
				return 2 <= named && slices.ContainsFunc(requests, func(request userPick14Request) bool {
					return request.service == worldBlockComputeLedger && strings.HasSuffix(request.path, "/v1/infer")
				}), fmt.Errorf("it prepared %d calls on %s and was asked for %v", named, userPickQwen, requests)
			})
			shapes = append(shapes, userPick14Broker(requests))
			named := prepares()
			if len(named) != 2 {
				t.Errorf("%s prepared %d calls on %s, want its own and the next", run.name, len(named), userPickQwen)
			}
			told = append(told, userPick14Told(t, named, requests))
		}
		if len(shapes[1]) == 0 || !slices.Equal(shapes[1], shapes[2]) {
			t.Errorf("a picked run asked the broker for\n%s\nwhere a run that names its model asks for\n%s", strings.Join(shapes[2], "\n"), strings.Join(shapes[1], "\n"))
		}
		if len(told[1]) != 3 || !slices.Equal(told[1], told[2]) {
			t.Errorf("a picked run told the broker\n%s\nwhere a run that names its model tells it of its two prepares and its call\n%s", strings.Join(told[2], "\n"), strings.Join(told[1], "\n"))
		}
		networkId := desktop.device.Sidecar().Identity().NetworkId
		world.bookNetworks(ctx, networkId)
		charges, err := world.client(desktop.device.T3Device).Charges(ctx, "")
		if err != nil || len(charges.Charges) != 3 {
			t.Fatalf("the network's charges are %+v, want three: %v", charges, err)
		}
		for _, row := range charges.Charges {
			if row.Charge.AmountNanoUsd != 1000*30+800*1250 {
				t.Errorf("a call was charged %d nano-USD", row.Charge.AmountNanoUsd)
			}
		}

		// Holds: the runs changed no tag, and the bench made none of its own for them.
		for _, seat := range seats {
			if changed := userPickChanged(first[seat], seat.tags(t)); len(changed) != 0 {
				t.Errorf("Dana's runs changed what %s shows:\n%s", seat.name, strings.Join(changed, "\n"))
			}
		}
		if *runs != benched {
			t.Errorf("the bench ran %d times more", *runs-benched)
		}

		// Also: Ana reads her Team's record, which has what each of Dana's runs cost and none of her picks. The calls
		// themselves are in Dana's vault alone (RECORD.md 6.3), which is not Ana's to read.
		world.checkCalls(t, ctx, closing, phone.device, team.vault, called, called, called)
		record, err := desktop.device.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		var entries []*sidecar.RecordReadEntry
		userRecoveryWait(ctx, t, "what Dana's three runs cost in the Team's record", func() (bool, error) {
			if err := flushCaseRecord(ctx, record); err != nil {
				return false, err
			}
			entries = team.entries(t, ctx, desktop.device.T3Device)
			kinds, costs := map[sidecar.RecordKind]int{}, map[string]bool{}
			for _, entry := range entries {
				kinds[entry.Header.Kind()]++
				cost := &protocol.RunCostBody{}
				if entry.Header.Kind() != sidecar.RecordKindCost || proto.Unmarshal(entry.Body, cost) != nil || len(cost.GetUsage()) != 1 {
					continue
				}
				if usage := cost.GetUsage()[0]; usage.GetModel() == userPickQwen && usage.GetCalls() == 1 {
					costs[string(entry.Header.Header.GetRunId())] = true
				}
			}
			return len(costs) == 3, fmt.Errorf("it holds %v, with one call on %s in %d runs", kinds, userPickQwen, len(costs))
		})
		for _, entry := range entries {
			for _, secret := range []string{pair, userPickGemma26b, string(sidecar.PickerHardBug), string(sidecar.PickerQuickFix), userPickProjected} {
				if bytes.Contains(entry.Body, []byte(secret)) || bytes.Contains(entry.SignedBytes, []byte(secret)) {
					t.Errorf("a %s entry of the Team's record holds %q", entry.Header.Kind(), secret)
				}
			}
		}
		admin, err := team.admin.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		var config bytes.Buffer
		if _, err := admin.Repo(team.vault).ReadHead(ctx, &sidecar.EvsReadArgs{Path: sidecar.MemberHarnessConfigPath, Fresh: true, MaxByteCount: 1024 * 1024}, &config); err == nil || config.Len() != 0 {
			t.Errorf("the Team's admin read %d bytes of Dana's settings: %v", config.Len(), err)
		}
		qualification.at(t, ctx, world.userPlanWorld, 1, phone.device)

		// Step 4: a policy whose document says that Qwen passed every run, under the signature of the true one.
		altered := userPick14Altered(t, world.policy.Policy)
		table, err := sidecar.NewPickerTable(*userPickRelease(), altered.Tags)
		if err != nil {
			t.Fatal(err)
		}
		if tag := table.Lookup(sidecar.PickerOps, userPickQwen); tag.Display != "48×" {
			t.Fatalf("the altered bench gives Qwen %q, which tells it from the true one's 36× no better", tag.Display)
		}
		truth := *world.policy.Policy
		truth.Version = altered.Version
		signed, err := world.fakePolicy.Sign(&truth, computetest.FakePolicySignerPolicy)
		if err != nil {
			t.Fatal(err)
		}
		document, err := world.fakePolicy.Document(altered)
		if err != nil {
			t.Fatal(err)
		}
		world.tickets.Publish(&computetest.FakeSignedPolicy{Version: altered.Version, Policy: altered, Document: document, Signature: signed.Signature, Signer: signed.Signer})
		for _, seat := range seats {
			if err := seat.device.policy.Fetcher.Fetch(ctx); !errors.Is(err, sidecar.ErrComputePolicyRefused) {
				t.Errorf("%s fetched the altered policy: %v", seat.name, err)
			}
			if changed := userPickChanged(first[seat], seat.tags(t)); len(changed) != 0 {
				t.Errorf("the altered policy changed what %s shows:\n%s", seat.name, strings.Join(changed, "\n"))
			}
		}

		// Step 3: no service answers the phone any more and its catalog is due. It shows the rows and tags it did.
		api := world.T3().Api()
		api.SetApiHook(func(*http.Request, func() (*http.Response, error)) (*http.Response, error) {
			return nil, errors.New("the phone has no network")
		})
		defer api.SetApiHook(nil)
		blocks := []string{worldBlockComputeLedger, WorldBlockEvs, WorldBlockGkm}
		for _, block := range blocks {
			if err := world.Stop(block); err != nil {
				t.Fatalf("take %s away: %v", block, err)
			}
		}
		world.clock.Advance(sidecar.DefaultInferSettings().RemoteCatalogMaxAge + time.Second)
		for _, when := range []string{"at once", "again"} {
			if changed := userPickChanged(first[phone], phone.tags(t)); len(changed) != 0 {
				t.Errorf("with no network the phone shows, %s:\n%s", when, strings.Join(changed, "\n"))
			}
		}
		if view := phone.picker(t, sidecar.PickerFiles, false); view.Pick != userPickQwen {
			t.Errorf("with no network the phone's pick for Files and data is %q", view.Pick)
		}
		phone.show(t, "the picker with no network", phone.picker(t, sidecar.PickerFiles, false))
		closing.Screens().Says(phone.name, "the picker with no network", "20×"+userPickProjected)
		api.SetApiHook(nil)
		slices.Reverse(blocks)
		for _, block := range blocks {
			if err := world.Start(block); err != nil {
				t.Fatalf("bring %s back: %v", block, err)
			}
		}
		world.awaitBroker(ctx)

		closing.finish(ctx, t)
		qualification.complete()
	})
}

// policy as its next version, in which every run of Qwen's passed as its first did.
func userPick14Altered(t testing.TB, policy *sidecar.ComputePolicy) *sidecar.ComputePolicy {
	t.Helper()
	altered := *policy
	altered.Version++
	encoded, err := json.Marshal(policy.Tags)
	if err != nil {
		t.Fatal(err)
	}
	altered.Tags = &sidecar.PickerResults{}
	if err := json.Unmarshal(encoded, altered.Tags); err != nil {
		t.Fatal(err)
	}
	for index := range altered.Tags.Cells {
		cell := &altered.Tags.Cells[index]
		for trial := range cell.Trials {
			if cell.Combination == userPickQwen {
				cell.Trials[trial].Counts = cell.Trials[0].Counts
			}
		}
	}
	return &altered
}
