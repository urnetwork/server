//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-20, over the world of user_import_room_world_test.go with the product's own rooms: what URnetwork's servers see
// while Dana has an import, whose archives her vault keeps for it. The recorder is the shared close's capture
// (case_close_test.go), which holds each request and answer of every block and of api, the stores, Redis, the logs and
// the metrics.
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// An enclave create as the broker was sent it.
type userImportCreate struct {
	request *protocol.EnclaveCreateRequest
	action  *sidecar.StoredCanonicalAction
}

// Every enclave create the recorder holds, by its enclave. A retry sends the same action again.
func userImportCreates(t testing.TB, capture *sidecartest.PrivacyCapture) map[sidecar.Id]*userImportCreate {
	t.Helper()
	creates := map[sidecar.Id]*userImportCreate{}
	for _, body := range capture.Bodies(sidecartest.PrivacyClassHandler, worldBlockComputeLedger+" request body") {
		request := &protocol.EnclaveCreateRequest{}
		if proto.Unmarshal(body, request) != nil || len(request.Action) == 0 || len(request.Bootstrap) == 0 {
			continue
		}
		action, err := sidecar.ParseStoredCanonicalAction(request.Action)
		if err != nil || action.Action.GetKind() != uint32(sidecar.SidecarActionEnclaveCreate) {
			continue
		}
		enclaveId, err := sidecar.IdFromBytes(action.Action.GetEnclave().GetEnclaveId())
		if err != nil {
			t.Fatalf("a create names the enclave %x: %v", action.Action.GetEnclave().GetEnclaveId(), err)
		}
		if known := creates[enclaveId]; known != nil && !bytes.Equal(known.action.Bytes, action.Bytes) {
			t.Fatalf("the broker was sent two creates of the enclave %s", enclaveId)
		}
		creates[enclaveId] = &userImportCreate{request: request, action: action}
	}
	return creates
}

// The create in clear, without what is one enclave's own: its id, bootstrap, approval and sealed detail.
func (self *userImportCreate) clear() (*protocol.EnclaveCreateRequest, *protocol.CanonicalAction) {
	request, action := proto.CloneOf(self.request), proto.CloneOf(self.action.Action)
	request.Bootstrap, request.BootstrapSha256, request.Decisions, request.Action = nil, nil, nil, nil
	action.SealedDetail, action.Enclave.EnclaveId = nil, nil
	return request, action
}

// The routes of the broker's that name each enclave, by the enclave's id as a path spells it: "GET /v1/enclaves/*/evidence".
func userImportRoutes(t testing.TB, log []string) map[string]map[string]bool {
	t.Helper()
	routes := map[string]map[string]bool{}
	for _, line := range log {
		// "compute GET /compute/v1/enclaves/<id> 0"
		fields := strings.Fields(line)
		if len(fields) != 4 || fields[0] != worldBlockComputeLedger {
			continue
		}
		target, err := url.Parse(fields[2])
		if err != nil {
			t.Fatalf("the recorder's %q: %v", line, err)
		}
		_, tail, enclave := strings.Cut(target.Path, "/v1/enclaves/")
		if !enclave {
			continue
		}
		id, rest, _ := strings.Cut(tail, "/")
		if routes[id] == nil {
			routes[id] = map[string]bool{}
		}
		routes[id][fields[1]+" /v1/enclaves/*/"+rest] = true
	}
	return routes
}

// How many pushes evs took for a repository.
func userImportPushes(log []string, repoId sidecar.Id) int {
	count, push := 0, "/evs/v1/repos/"+sidecar.EvsKeyId(repoId)+"/push"
	for _, line := range log {
		// "evs POST /evs/v1/repos/<id>/push 512"
		if fields := strings.Fields(line); len(fields) == 4 && fields[0] == WorldBlockEvs && fields[2] == push {
			count++
		}
	}
	return count
}

// Everything Dana's phone reads in the signed history of a run.
func (self *userImportRoomWorld) historyText(ctx context.Context, t testing.TB, runId sidecar.Id) string {
	t.Helper()
	view, err := self.phoneRecord.SessionReader().Open(ctx, self.vaultId, runId)
	if err != nil {
		t.Fatalf("open the import's history on the phone: %v", err)
	}
	return sessionRunText(view)
}

// IMP-20: through the whole life of an import, URnetwork's servers see an enclave like any other and sealed writes. What it
// was made from, what Dana types to it and what it answers reach no request, answer, store, log or metric of theirs.
func TestE2eUserImp20(t *testing.T) {
	stock := newUserVariantRun(t, "IMP-20", "default")
	closing := newCaseClose(t, "IMP-20", nil)
	settings := defaultUserImportRoomWorldSettings()
	settings.Packs = []string{computetest.FakePackStack, computetest.FakePackDocs, computetest.FakePackInfra}
	settings.ProviderHourNanoUsd, settings.ChargeInterval = 30_000_000_000, time.Second
	settings.ConfigureWorld, settings.Product, settings.RemoteModel = closing.join, true, true
	// the policy its holders update is a whole one: their builder signs none whose room image says no payload root
	settings.SaysRoomImage = true
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, dana *userImportRoomWorld) {
		const stack, source, plain, stopped = computetest.FakePackStack, "stackpack/stackpack", "build1", "build2"
		const docs, infra = computetest.FakePackDocs, computetest.FakePackInfra
		const keepsSetup, keepsHost = "setup", "host:" + computetest.FakePackAddedHost
		capture := closing.currentCapture()
		dana.public.expectImportWindows(closing)
		sam := dana.addPerson(ctx, t, "sam")
		defer sam.phone.close(t)
		apps := map[string]*sdk.Sidecar{"dana's laptop": dana.desk.app, "dana's phone": dana.phone.app, "sam's laptop": sam.desk.app, "sam's phone": sam.phone.app}
		features := func(when string, want ...string) {
			t.Helper()
			for app, shown := range apps {
				if featured := userImportPanel(t, shown); !slices.Equal(featured, want) {
					t.Fatalf("%s, %s features %q, want %q", when, app, featured, want)
				}
			}
		}

		// 3. each device reads the featured list from its release, before it asks any server for one
		docsPin, infraPin := docs+"@"+dana.head(ctx, t, dana.pack(t, docs).Repo), infra+"@"+dana.head(ctx, t, dana.pack(t, infra).Repo)
		dana.release(t, "0.4.2-1", &computetest.FakeFeaturedSkill{Pack: dana.pack(t, docs), Commit: strings.TrimPrefix(docsPin, docs+"@")},
			&computetest.FakeFeaturedSkill{Pack: dana.pack(t, infra), Commit: strings.TrimPrefix(infraPin, infra+"@")})
		features("with the release", docsPin, infraPin)
		// which no device reports: its panel's skills are in no request
		closing.Plant(capture, "skill a panel lists", infra)
		panel, err := dana.phone.app.Programs().Featured("")
		if err != nil {
			t.Fatal(err)
		}
		closing.Screens().Showed("phone", "Featured skills", panel)
		closing.Screens().Says("phone", "Featured skills", infra)

		// 1. Get and setup, and a conversation in words of its own
		dana.readsNotice(t, directFixtureDisclosure)
		dana.public.addSite(computetest.FakePackAddedHost, netip.MustParseAddr("203.0.113.140"), map[string]*computetest.FakeWebPage{"/diff-reader.tgz": {Body: []byte("the diff reader")}})
		first := dana.head(ctx, t, source)
		closing.Plant(capture, "import's source", source)
		closing.Plant(capture, "import's commit", first)
		closing.Plant(capture, "import's name", stack)
		closing.Plant(capture, userImportPackText, userImportSkillText)
		closing.settings.Privacy.UnshownKindReasons[userImportPackText] = "a review names a pack's files and shows no text of theirs"
		// she turns the pack's setup script on, which is off until a person does, and keeps it on the update that changes it
		room := dana.get(ctx, t, stack, source, "--harness", "claude", "--on", keepsSetup)
		dana.takeCards(t, userImportCreateCard)
		// an agents' enclave of Dana's own, which her import should look like
		other := dana.launchAgents(ctx, t, plain)
		dana.takeCards(t, userImportCreateCard)
		dana.expectRoomEnds(closing, room, other)
		installed := dana.installed(t, stack).Reference
		// the store took what the setup left, with the pack's own text in it, which the scan at the end looks for too
		dana.requireSnapshot(ctx, t, dana.installed(t, stack))
		shown := dana.desk.mustRun(ctx, "import", "show", stack)
		closing.Screens().Showed("laptop", "ur import show", shown)
		closing.Screens().Says("laptop", "ur import show", stack, source, first)
		talks := func(room *userImportRoom, typed string, answer string) sidecar.Id {
			t.Helper()
			room.answers(answer)
			before := userImportPushes(capture.RequestLog(""), dana.vaultId)
			runId := dana.says(ctx, t, room, typed)
			for _, text := range []string{typed, answer} {
				dana.requireHistory(ctx, t, runId, text)
			}
			// the store took it as pushes to her vault, which the scan at the end reads as anything else a server was sent
			if after := userImportPushes(capture.RequestLog(""), dana.vaultId); after <= before {
				t.Errorf("the recorder holds %d pushes to Dana's vault after a conversation, and %d before it", after, before)
			}
			closing.Screens().Showed("phone", "the import's history", dana.historyText(ctx, t, runId))
			closing.Screens().Says("phone", "the import's history", typed, answer)
			return runId
		}
		// a chaos run loses evs's answer to one push of the conversation, which goes again as sealed as it was
		disturbed := stock.Disturb(t, dana.compute.World, 0, 1, userLostPush(1+int(stock.Seed%2), dana.vaultId))
		talks(room, "/ship "+capture.CanaryText("command Dana typed"), "Left before the release: "+capture.CanaryText("import's answer"))

		disturbed()

		// its gateway's call is metered as one that Dana's own enclave makes for an agent of its own, its running time as
		// any enclave's, by the second and the provider's price
		own := other.asksModel(ctx, t)
		meter := newUserImportMeter(t, dana)
		running, otherRunning := meter.window(ctx, t, room.at()), meter.window(ctx, t, other.at())
		at := running.RunningFrom.Truncate(time.Second).Add(5 * time.Second)
		if later := otherRunning.RunningFrom.Truncate(time.Second).Add(5 * time.Second); at.Before(later) {
			at = later
		}
		meter.run(ctx, t, at)
		meter.requireBills(ctx, t, &userImportBill{enclaveId: room.at().EnclaveId, name: stack, seconds: userImportSeconds(running, at),
			calls: 1, sidecarIds: []sidecar.Id{room.at().SidecarId}, agentId: room.billingAgentId()},
			&userImportBill{enclaveId: other.at().EnclaveId, name: plain, seconds: userImportSeconds(otherRunning, at),
				calls: 1, sidecarIds: []sidecar.Id{other.at().SidecarId}, agentId: own})

		// 3. a delisting comes with the signed policy to every device alike, and no device says which skills it has
		dana.delist(t, sidecar.ProgramFeaturedDelisting{Name: docs, Commits: []string{strings.TrimPrefix(docsPin, docs+"@")}, Code: "security",
			Reason: "a security problem in the version you have", Advice: "Remove it.", Date: time.Now().UTC().Format(time.DateOnly)})
		for _, person := range []*userImportRoomWorld{dana, sam} {
			person.readPolicy(ctx, t)
		}
		features("under the delisting", infraPin)

		// 1. an update, another turn, and the removal
		commits := dana.push(ctx, t, stack, 0, 2)
		second := commits[1]
		closing.Plant(capture, "import's commit", second)
		change := dana.changes(t, stack, keepsSetup, keepsHost)
		if change.After == nil || change.After.Reference.Fields.Commit != second {
			t.Fatalf("the update's changes: %+v", change)
		}
		if err := dana.update(stack, change, false, keepsSetup, keepsHost); err != nil {
			t.Fatalf("update %s: %v\n%s", stack, err, dana.enclaves.rooms.describe())
		}
		dana.takeCards(t, userImportCreateCard)
		updated := dana.roomNamed(t, dana.installed(t, stack).Reference.Enclave)
		if updated == room {
			t.Fatal("the update left the import in its first room")
		}
		awaitUserImportGone(ctx, t, room)
		dana.expectRoomEnds(closing, updated)
		closing.Screens().Showed("laptop", "ur import show", dana.desk.mustRun(ctx, "import", "show", stack))
		closing.Screens().Says("laptop", "ur import show", second)
		talks(updated, "/review "+capture.CanaryText("command Dana typed"), "The diff reads well: "+capture.CanaryText("import's answer"))
		raw, err := dana.desk.app.Programs().ReviewPackRemoval(stack)
		removal := decodeUserImport[sidecar.ProgramImportRemoval](t, "the removal", raw, err)
		if err := dana.desk.app.Programs().Remove(fmt.Sprintf(`{"input":%q,"reviewed":%q}`, stack, removal.Digest)); err != nil {
			t.Fatalf("remove %s: %v", stack, err)
		}
		dana.takeCards(t, userImportDeleteCard)
		awaitUserImportGone(ctx, t, updated)
		dana.requireGone(ctx, t, updated)
		dana.sponsor.change(ctx, other.at(), true)
		dana.takeCards(t, userImportDeleteCard)
		// the update stopped the import's first room, so a second enclave of Dana's own is stopped too
		another := dana.launchAgents(ctx, t, stopped)
		dana.expectRoomEnds(closing, another)
		dana.takeCards(t, userImportCreateCard)
		dana.sponsor.change(ctx, another.at(), false)
		dana.sponsor.awaitState(ctx, another.at().EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)

		// 1. the broker was sent creates of one shape, provider and price, each kept as the same row
		creates := userImportCreates(t, capture)
		rooms := map[string]*userImportRoom{plain: other, stopped: another, "the import": room, "the updated import": updated}
		if len(creates) != len(rooms) {
			t.Fatalf("the broker was sent %d creates, want %d", len(creates), len(rooms))
		}
		networkId := dana.desk.core.Identity().NetworkId
		wantRequest, wantAction := creates[other.at().EnclaveId].clear()
		wantRow := dana.enclaves.record(ctx, networkId, other.at())
		routes := userImportRoutes(t, capture.RequestLog(""))
		wantRoutes := map[string]bool{}
		for _, own := range []*userImportRoom{other, another} {
			maps.Copy(wantRoutes, routes[sidecar.EvsKeyId(own.at().EnclaveId)])
		}
		if wantAction.GetEnclave().GetShape() != enclaveWorldShape || wantAction.GetEnclave().GetProvider() != sidecar.EnclaveProviderCathedral ||
			wantAction.GetEnclave().GetPricePerHour() != uint64(dana.enclaves.hourNanoUsd()) || wantRow == nil || len(wantRoutes) == 0 {
			t.Fatalf("the broker's create of %s: %v, row %+v, routes %v", plain, wantAction, wantRow, wantRoutes)
		}
		for name, made := range rooms {
			create := creates[made.at().EnclaveId]
			if create == nil {
				t.Fatalf("the broker was sent no create of %s", name)
			}
			request, action := create.clear()
			if !proto.Equal(request, wantRequest) || !proto.Equal(action, wantAction) || len(create.request.Decisions) != 1 || len(create.action.Action.GetSealedDetail()) == 0 {
				t.Errorf("the broker was sent %v and %v for %s, and %v and %v for %s", request, action, name, wantRequest, wantAction, plain)
			}
			row := dana.enclaves.record(ctx, networkId, made.at())
			if row == nil || row.ShapeId != wantRow.ShapeId || row.Provider != wantRow.Provider || row.Role != wantRow.Role || row.Egress != wantRow.Egress ||
				row.PricePerHourNanoUsd != wantRow.PricePerHourNanoUsd || row.SponsorSidecarId != wantRow.SponsorSidecarId {
				t.Errorf("the broker holds %+v for %s, and %+v for %s", row, name, wantRow, plain)
			}
			took := routes[sidecar.EvsKeyId(made.at().EnclaveId)]
			if len(took) == 0 {
				t.Errorf("the recorder holds no call of the broker's that names %s", name)
			}
			for route := range took {
				if !wantRoutes[route] {
					t.Errorf("%s took the broker's %s, and Dana's own enclaves took %v", name, route, slices.Sorted(maps.Keys(wantRoutes)))
				}
			}
		}

		// Also: what kind 19 seals of an import opens on Dana's devices, and not on another person's
		sealed := creates[room.at().EnclaveId].action
		for device, core := range map[string]*sidecar.Sidecar{"laptop": dana.desk.core, "phone": dana.phone.app.Core()} {
			detail, err := core.OpenActionDetail5(sealed)
			if err != nil || detail.GetName() != stack || !proto.Equal(detail.GetImport(), installed.Fields) {
				t.Errorf("Dana's %s opens the import's detail as %v: %v", device, detail, err)
			}
			if detail, err = core.OpenActionDetail5(creates[other.at().EnclaveId].action); err != nil || detail.GetName() != plain || detail.GetImport() != nil {
				t.Errorf("Dana's %s opens %s's detail as %v: %v", device, plain, detail, err)
			}
		}
		for device, core := range map[string]*sidecar.Sidecar{"laptop": sam.desk.core, "phone": sam.phone.app.Core()} {
			if detail, err := core.OpenActionDetail5(sealed); err == nil {
				t.Errorf("Sam's %s opened Dana's import: %v", device, detail)
			}
		}

		// 2. and the scan: none of the planted words is in anything a server took, answered, kept, logged or counted
		dana.finishClose(ctx, t, closing, slices.Collect(maps.Values(rooms))...)
	})
	stock.Complete()
}

// IMP-20's step 1, the pull request: an import works in a repository of Dana's, whose store takes its branch sealed, and
// her desk opens the draft on her yes. Her git host reads what it says, through her own connection, and no server of
// URnetwork's does. It is a world of its own, since the push and the delivery take the time the other steps have.
func TestE2eUserImp20PullRequest(t *testing.T) {
	stock := newUserVariantRun(t, "IMP-20", "default")
	closing := newCaseClose(t, "IMP-20", nil)
	settings := defaultUserImportRoomWorldSettings()
	settings.ConfigureWorld, settings.Product, settings.HostsRepository = closing.join, true, true
	// the desk asks for the import's standing before each step of the delivery, which has to end inside the card's limit
	settings.ApprovalTimeout = 3 * time.Minute
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, dana *userImportRoomWorld) {
		const stack, source, typed = computetest.FakePackStack, "stackpack/stackpack", "/ship in " + userImportRepositoryName
		capture := closing.currentCapture()
		dana.public.expectImportWindows(closing)
		closing.Plant(capture, "import's name", stack)
		closing.Plant(capture, "command Dana typed", typed)
		repository := dana.publishRepository(ctx, t)
		dana.connectHost(ctx, t)
		room := dana.get(ctx, t, stack, source, "--harness", "claude")
		dana.takeCards(t, userImportCreateCard)
		dana.showsImport(ctx, t, closing, stack, room)

		work := &userImportWork{oneCommand: true, topic: "rate-limits", file: "limits.md", content: "100 a minute, " + capture.CanaryText("import's file") + ".\n",
			message: []string{"Add rate limits", "Keeps each key to 100 requests a minute, saffron."}}
		pushed := func() int { return userImportPushes(capture.RequestLog(""), repository.id) }
		before := pushed()
		// a chaos run loses evs's answer to the import's push of its branch
		disturbed := stock.Disturb(t, dana.compute.World, 0, 1, userLostPush(1, repository.id))
		room.ships(ctx, t, repository, work)
		disturbed()
		if after := pushed(); after <= before {
			t.Errorf("the recorder holds %d pushes to Dana's repository after the import's, and %d before it", after, before)
		}
		dana.requireHistory(ctx, t, room.currentRun(), typed)
		closing.Screens().Showed("phone", "the import's history", dana.historyText(ctx, t, room.currentRun()))
		closing.Screens().Says("phone", "the import's history", typed)
		card := dana.pullCard(ctx, t, repository, work)
		closing.showsImportCard(card, work.message...)

		pull := dana.opensPull(ctx, t, card, work)
		if !pull.Draft || pull.Title != work.message[0] || !strings.Contains(pull.Body, work.message[1]) || pull.HeadCommit != repository.tip(work.branch()) {
			t.Errorf("Dana's git host opened %+v", pull)
		}
		if pushes := dana.hostPushes(t); len(pushes) != 1 {
			t.Errorf("Dana's git host was pushed to %d times", len(pushes))
		}
		repository.git("fetch", "--quiet", "origin", "refs/heads/"+work.branch())
		file := repository.git("show", "FETCH_HEAD:"+work.file)
		if file != strings.TrimSpace(work.content) {
			t.Errorf("Dana's clone got %q", file)
		}
		closing.Screens().Showed("laptop", "git show", file)
		closing.Screens().Says("laptop", "git show", strings.TrimSpace(work.content))

		tokens := map[string]string{}
		for index, presentation := range dana.hostIssuer.Presentations() {
			tokens[fmt.Sprintf("the git host's %s, presented %d", presentation.Kind, index)] = presentation.Token
		}
		dana.requirePrivate(t, tokens)
		dana.finishClose(ctx, t, closing, room)
	})
	stock.Complete()
}
