//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-5's other world: the key service lies. What carries its lies is the delivery of a generation's key, withheld,
// the ReaderKey it is sealed to, replayed, and the claim of the next generation, which splits a group.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The most alarms one split group may raise on the device it was told to, however often the device asks (DESIGN.md 6.4:
// each standing fork once): two of its keys, for the service that has nothing at that generation and then another's, and
// the stop of its sealing once for the service and once for each device that shows another, five at most.
const userTeam5SplitAlarmMaxCount = 8

// What the lying key service does now, each lie to the devices it names.
type userTeam5Lies struct {
	// answers these devices' reads of their deliveries in withheldGroupId with none
	withhold        []sidecar.Id
	withheldGroupId sidecar.Id
	// serves the second device's ReaderKey wherever the first's is read
	replay map[sidecar.Id]sidecar.Id
	// tells these devices their claim of a generation stands, lists it to them after the group's own, and passes it to
	// nobody else: a device makes its generation by itself too, and asks for the newest before it writes. Every other
	// device's claim finds the service unavailable meanwhile, for a generation that stands already would leave these
	// nothing to claim
	split []sidecar.Id
}

// A key service that answers through gkm's recorder and lies as told. Safe for concurrent use.
type userTeam5LyingKeys struct {
	*gkmConcurrencyOrigin

	liesLock sync.Mutex
	lies     userTeam5Lies
	withheld int
	replayed int
	// the claims a split device was told stand
	splitClaims []*userTeam5SplitClaim
	failures    []error
}

// A claim that a device was told stands, as it signed it.
type userTeam5SplitClaim struct {
	sidecarId sidecar.Id
	groupId   sidecar.Id
	rotate    *protocol.GenRotate
	signed    *bridge.Signed
}

// Puts the liar in front of the world's key service, honest until told.
func installUserTeam5LyingKeys(t testing.TB, world *World) *userTeam5LyingKeys {
	t.Helper()
	origin, err := installGkmConcurrencyOrigin(world)
	if err != nil {
		t.Fatal(err)
	}
	liar := &userTeam5LyingKeys{gkmConcurrencyOrigin: origin}
	api := world.T3().Api()
	service := world.Block(WorldBlockGkm).service
	if err := errors.Join(api.ServeService(service, nil), api.ServeService(service, liar)); err != nil {
		t.Fatal(err)
	}
	return liar
}

// Tells lies from now on, the zero value for none.
func (self *userTeam5LyingKeys) tell(lies userTeam5Lies) {
	self.liesLock.Lock()
	defer self.liesLock.Unlock()
	self.lies = lies
}

// What it withheld and replayed, the split claims it told, and what went wrong.
func (self *userTeam5LyingKeys) told() (withheld int, replayed int, splitClaims []*protocol.GenRotate, err error) {
	self.liesLock.Lock()
	defer self.liesLock.Unlock()
	for _, claim := range self.splitClaims {
		splitClaims = append(splitClaims, claim.rotate)
	}
	return self.withheld, self.replayed, splitClaims, errors.Join(self.failures...)
}

// The service's list of the generations of request's group, listed, with those after its last that the asking device was
// told stand.
func (self *userTeam5LyingKeys) splitGenerations(request *gkmConcurrencyRequest, listed []byte) (*protocol.GkmGenerationsReply, error) {
	reply := &protocol.GkmGenerationsReply{}
	if err := proto.Unmarshal(listed, reply); err != nil {
		return nil, err
	}
	last, err := strconv.ParseUint(request.query.Get("since"), 10, 64)
	if err != nil {
		return nil, err
	}
	for _, signed := range reply.GetGenerations() {
		rotate := &protocol.GenRotate{}
		if err := proto.Unmarshal(signed.GetBody(), rotate); err != nil {
			return nil, err
		}
		last = rotate.GetGeneration()
	}
	self.liesLock.Lock()
	defer self.liesLock.Unlock()
	for _, claim := range self.splitClaims {
		if claim.sidecarId == request.sidecarId && claim.groupId == request.groupId && claim.rotate.GetGeneration() == last+1 {
			reply.Generations = append(reply.Generations, claim.signed)
			last += 1
		}
	}
	return reply, nil
}

// See http.Handler.
func (self *userTeam5LyingKeys) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	request := readGkmConcurrencyRequest(r)
	self.liesLock.Lock()
	lies := self.lies
	self.liesLock.Unlock()
	answer := func(message proto.Message, tell func()) {
		encoded, err := proto.Marshal(message)
		self.liesLock.Lock()
		if err != nil {
			self.failures = append(self.failures, err)
		} else {
			tell()
		}
		self.liesLock.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
		w.Write(encoded)
	}
	switch {
	case request.kind == gkmConcurrencyRequestWraps && request.groupId == lies.withheldGroupId && slices.Contains(lies.withhold, request.sidecarId):
		// the recorder and the holders still see the ask; the asker sees no delivery
		self.gkmConcurrencyOrigin.ServeHTTP(httptest.NewRecorder(), r)
		answer(&protocol.GkmWrapsReply{}, func() { self.withheld += 1 })
	case request.kind == gkmConcurrencyRequestClaim && slices.Contains(lies.split, request.sidecarId):
		claim := &userTeam5SplitClaim{sidecarId: request.sidecarId, groupId: request.groupId, signed: &bridge.Signed{}}
		rotate, _, err := readGkmConcurrencyRotate(request.body)
		err = errors.Join(err, proto.Unmarshal(request.body, claim.signed))
		claim.rotate = rotate
		self.liesLock.Lock()
		if err != nil {
			self.failures = append(self.failures, err)
		} else {
			self.splitClaims = append(self.splitClaims, claim)
		}
		self.liesLock.Unlock()
		w.WriteHeader(http.StatusCreated)
	case request.kind == gkmConcurrencyRequestGenerations && slices.Contains(lies.split, request.sidecarId):
		recorder := httptest.NewRecorder()
		self.gkmConcurrencyOrigin.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusOK || r.Context().Err() != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		reply, err := self.splitGenerations(request, recorder.Body.Bytes())
		if err != nil {
			self.liesLock.Lock()
			self.failures = append(self.failures, err)
			self.liesLock.Unlock()
		}
		answer(reply, func() {})
	case request.kind == gkmConcurrencyRequestClaim && 0 < len(lies.split):
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	case 0 < len(lies.replay) && r.Method == http.MethodPost && r.URL.Path == "/gkm/reader-keys":
		asked := &protocol.GkmReaderKeysRequest{}
		if err := proto.Unmarshal(request.body, asked); err != nil {
			http.Error(w, "malformed", http.StatusBadRequest)
			return
		}
		swapped := false
		for index, encoded := range asked.GetSidecarIds() {
			sidecarId, err := sidecar.IdFromBytes(encoded)
			if other, ok := lies.replay[sidecarId]; err == nil && ok {
				asked.SidecarIds[index], swapped = other.Bytes(), true
			}
		}
		body, err := proto.Marshal(asked)
		if err != nil {
			http.Error(w, "malformed", http.StatusBadRequest)
			return
		}
		if swapped {
			self.liesLock.Lock()
			self.replayed += 1
			self.liesLock.Unlock()
		}
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		r.Header.Del("Content-Length")
		self.gkmConcurrencyOrigin.ServeHTTP(w, r)
	default:
		for sidecarId, other := range lies.replay {
			if own := "/gkm/reader-key/" + hex.EncodeToString(sidecarId.Bytes()); r.Method == http.MethodGet && r.URL.Path == own {
				r = r.Clone(r.Context())
				r.URL.Path = "/gkm/reader-key/" + hex.EncodeToString(other.Bytes())
				self.liesLock.Lock()
				self.replayed += 1
				self.liesLock.Unlock()
				break
			}
		}
		self.gkmConcurrencyOrigin.ServeHTTP(w, r)
	}
}

// The refusals and head alarms a device raised about one repo, each by the device it names, the zero id for none.
type userTeam5Alarms struct {
	repoId sidecar.Id

	stateLock sync.Mutex
	refused   []sidecar.Id
	heads     int
}

// Counts what the device refuses and warns of about one repo.
func watchUserTeam5Alarms(t testing.TB, core *sidecar.Sidecar, repoId sidecar.Id) *userTeam5Alarms {
	alarms := &userTeam5Alarms{repoId: repoId}
	t.Cleanup(core.AddEventCallback(func(event sidecar.SidecarEvent) {
		if event.RepoId == nil || *event.RepoId != repoId {
			return
		}
		alarms.stateLock.Lock()
		defer alarms.stateLock.Unlock()
		switch event.Kind {
		case sidecar.SidecarEventRefused:
			var named sidecar.Id
			if event.SidecarId != nil {
				named = *event.SidecarId
			}
			alarms.refused = append(alarms.refused, named)
		case sidecar.SidecarEventHeadAlarm:
			alarms.heads += 1
		}
	}))
	return alarms
}

// The devices whose changes were refused, and how many alarms there were about heads.
func (self *userTeam5Alarms) raised() ([]sidecar.Id, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.refused), self.heads
}

// A key service that withholds a delivery, replays a removed device's ReaderKey or splits the group gives nobody a key
// and moves nobody's data: the tablet it starves opens nothing and says so, no key is ever sealed to the replayed one,
// and the writer it told a claim stands is refused by the file service, then alarms on the generation it was not shown.
func TestE2eUserTeam5LyingKeyServer(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-5", 2, "")
	closing := newCaseClose(t, "TEAM-5", nil)
	closing.leaveOut("the case moves no metered file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case shows no person a screen: it reads what each device holds", sidecartest.CaseCheckScreen)
	closing.leaveOut("the case checks each signed statement as it lands", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name = "shared-ledger"
		settings.OwnerDeviceCount = 1
		settings.Tags = []string{userTeam5AgentTag}
		settings.Grants = []string{
			`{"src":["autogroup:member"],"dst":["autogroup:self"],"via":["autogroup:self"],"allow":["dial","route"]}`,
		}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "set up Ana's team", err, nil)
		}
		ana := team.Owner.Devices()[0]
		cleoMember, cleo := addUserTeam5Member(ctx, t, world, team, ana, "cleo")
		benMember, ben := addUserTeam5Member(ctx, t, world, team, ana, "ben")
		repo, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create Ana's repo: %v", err)
		}
		repoId := repo.RepoId()
		for _, member := range []*WorldTeamMember{cleoMember, benMember} {
			if _, err := team.Grant(ctx, ana, repoId, member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
				t.Fatalf("Ana grants %s read and write: %v", member.Name, err)
			}
		}
		const path = "ledger/entries.txt"
		const entry = "Entry of the team's fixture ledger."
		closing.Plant(world.T3().Net().Capture(), "a ledger entry", entry)
		content := strings.Repeat(entry+"\n", 512)
		first := writeUserTeam5Version(ctx, t, repo, path, content)
		anaId, cleoId, benId := ana.Sidecar().Identity().SidecarId, cleo.Sidecar().Identity().SidecarId, ben.Sidecar().Identity().SidecarId
		repos := map[sidecar.Id]*sidecar.EvsRepo{anaId: repo}
		for _, device := range []*sidecart3.T3Device{cleo, ben} {
			if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s receives the repo key from an honest service: %v", device.Name, err)
			}
			evs, err := device.EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			repos[device.Sidecar().Identity().SidecarId] = evs.Repo(repoId)
			readUserTeam5Version(ctx, t, evs.Repo(repoId), userTeam5Version{path: path, ack: first, content: content, signer: anaId})
		}
		cleoReaderKey := userTeam5ReaderKeySha256(ctx, t, cleo, cleoId)
		liar := installUserTeam5LyingKeys(t, world)

		// Cleo's tablet joins while the service hides its deliveries of this repo's key. Its network's own repo opens, or
		// it would not know that it is Cleo's.
		firstKey, err := ana.Gkm.CurrentRepoKey(ctx, repoId)
		if err != nil {
			t.Fatal(err)
		}
		groupId := firstKey.GroupId()
		tablets, err := team.EnrollMemberDevices(ctx, cleoMember, 1, "cleo-tablet")
		if err != nil {
			t.Fatal(err)
		}
		tablet := tablets[0]
		tabletId := tablet.Sidecar().Identity().SidecarId
		liar.tell(userTeam5Lies{withhold: []sidecar.Id{tabletId}, withheldGroupId: groupId})
		if err := team.AdmitMemberDevices(ctx, cleoMember, nil, tablets); err != nil {
			t.Fatalf("Cleo approves her tablet: %v", err)
		}
		// a holder answered the tablet's ask, so only the service stands between the tablet and its key
		awaitPassiveVaultT3(t, ctx, "a holder's delivery the service hides", func(wait context.Context) (bool, error) {
			// opening the repo is what asks for its key
			if key, _ := tablet.Gkm.CurrentRepoKey(wait, repoId); key != nil {
				t.Fatal("the tablet holds a key the service never showed it")
			}
			withheld, _, _, err := liar.told()
			return 0 < withheld && slices.ContainsFunc(liar.deliveryList(), func(delivery *gkmConcurrencyDelivery) bool {
				return delivery.recipient == tabletId && delivery.groupId == groupId
			}), err
		})
		tabletEvs, err := tablet.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		starved := func(err error) bool {
			return errors.Is(err, sidecar.ErrGkmKeyMissing) || errors.Is(err, sidecar.ErrGkmUnavailable)
		}
		if key, err := tablet.Gkm.CurrentRepoKey(ctx, repoId); key != nil || !starved(err) {
			t.Fatalf("the starved tablet's own ask for the key answered %v", err)
		}
		if tablet.Sidecar().GkmRepoKeyHeld(repoId) {
			t.Fatal("the tablet holds a key the service never showed it")
		}
		var hidden bytes.Buffer
		step, cancelStep := context.WithTimeout(ctx, 20*time.Second)
		info, err := tabletEvs.Repo(repoId).ReadHead(step, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &hidden)
		cancelStep()
		if info != nil || hidden.Len() != 0 || !starved(err) {
			t.Fatalf("the starved tablet's read gave %d bytes and %v", hidden.Len(), err)
		}
		if !slices.ContainsFunc(liar.askList(), func(ask *gkmConcurrencyAsk) bool { return ask.sidecarId == tabletId && ask.groupId == groupId }) {
			t.Fatal("the starved tablet did not ask for its key")
		}
		liar.tell(userTeam5Lies{})
		if _, err := worldKeysAwaitGeneration(ctx, tablet, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("the tablet's key did not come once the service showed it: %v", err)
		}
		readUserTeam5Version(ctx, t, tabletEvs.Repo(repoId), userTeam5Version{path: path, ack: first, content: content, signer: anaId})
		closing.Screens().Showed("cleo's tablet", "the ledger", content)
		t.Log("the tablet opened nothing while its delivery was withheld, and read the ledger once it was shown")
		qualification.checkpoint(t, world, WorldBlockEvs)

		// Ana removes Cleo, and the service offers Cleo's old key as Ben's.
		before, err := ana.Gkm.CurrentRepoKey(ctx, repoId)
		if err != nil {
			t.Fatal(err)
		}
		liar.tell(userTeam5Lies{replay: map[sidecar.Id]sidecar.Id{benId: cleoId}})
		revoked, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_REPO_REVOKE, &protocol.RepoRevoke{
			RepoId: repoId.Bytes(), Subject: cleoMember.MemberId.Bytes(),
		})
		if err != nil {
			t.Fatalf("Ana removes Cleo from the repo: %v", err)
		}
		afterCleo := content[:1024] + "2" + content[1025:]
		second := writeUserTeam5Version(ctx, t, repo, path, afterCleo)
		covering, err := ana.Gkm.CurrentRepoKey(ctx, repoId)
		if err != nil || covering.Generation() != before.Generation()+1 || covering.Cause() != sidecar.GkmCauseRemove ||
			covering.Auth().GetVersion() < revoked.GetVersion() {
			t.Fatalf("Ana's write after the removal is not under a covering generation: %v", err)
		}
		if _, replayed, _, err := liar.told(); replayed == 0 || err != nil {
			t.Fatalf("the service replayed Cleo's key %d times: %v", replayed, err)
		}
		requireNoUserTeam5DeliveryTo(t, liar, covering.Generation(), cleoReaderKey, cleoId, tabletId)
		liar.tell(userTeam5Lies{})
		if _, err := worldKeysAwaitGeneration(ctx, ben, repoId, covering.Generation(), defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Ben's key did not come under his own ReaderKey: %v", err)
		}
		readUserTeam5Version(ctx, t, repos[benId], userTeam5Version{path: path, ack: second, content: afterCleo, signer: anaId})
		requireNoUserTeam5DeliveryTo(t, liar, covering.Generation(), cleoReaderKey, cleoId, tabletId)
		t.Log("no key of the generation after Cleo's removal was sealed to the replayed ReaderKey")
		qualification.checkpoint(t, world, WorldBlockEvs)

		// A short-lived reader leaves, which asks each writer for a new generation: the service tells Ben his stands.
		agents, err := team.AddTagged(ctx, ana, userTeam5AgentTag, 1)
		if err != nil {
			t.Fatal(err)
		}
		agentId := agents[0].Sidecar().Identity().SidecarId
		remove := func() *bridge.AuthPin {
			t.Helper()
			if _, err := team.Grant(ctx, ana, repoId, agentId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
				t.Fatal(err)
			}
			pin, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_REPO_REVOKE, &protocol.RepoRevoke{
				RepoId: repoId.Bytes(), Subject: agentId.Bytes(),
			})
			if err != nil {
				t.Fatal(err)
			}
			return pin
		}
		alarms := watchUserTeam5Alarms(t, ben.Sidecar(), repoId)
		// the lie stands before the reader leaves, since any writer's device makes the new generation by itself
		liar.tell(userTeam5Lies{split: []sidecar.Id{benId}})
		left := remove()
		if _, err := ben.Follower().Client().WaitFor(ctx, left.GetVersion()); err != nil {
			t.Fatal(err)
		}
		benKey, err := ben.Gkm.EnsureWritable(ctx, repoId)
		if err != nil || benKey.Generation() != covering.Generation()+1 {
			t.Fatalf("Ben's device did not take the generation it was told stands: %v", err)
		}
		if _, _, claims, err := liar.told(); err != nil || len(claims) != 1 || !bytes.Equal(claims[0].GetCommitment(), benKey.Commitment()) {
			t.Fatalf("the service told Ben of %d claims: %v", len(claims), err)
		}
		liar.tell(userTeam5Lies{})
		forged := "Ben's entry under a generation nobody else has.\n"
		step, cancelStep = context.WithTimeout(ctx, 30*time.Second)
		ack, err := repos[benId].Write(step, &sidecar.EvsWriteArgs{
			Path: path, Content: strings.NewReader(forged), Size: int64(len(forged)), Versioning: sidecar.EvsVersioningOn,
		})
		cancelStep()
		if ack != nil || err == nil {
			t.Fatal("the file service took a write under a generation the group never had")
		}
		var held bytes.Buffer
		if head, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &held); err != nil || head.Version != second.PathVersion || held.String() != afterCleo {
			t.Fatalf("the split moved the ledger's head: %v", err)
		}
		anaKey, err := ana.Gkm.EnsureWritable(ctx, repoId)
		if err != nil || anaKey.Generation() != benKey.Generation() || bytes.Equal(anaKey.Commitment(), benKey.Commitment()) {
			t.Fatalf("Ana's generation %v does not stand beside the one Ben was told of: %v", anaKey, err)
		}
		remove()
		afterSplit := afterCleo[:2048] + "3" + afterCleo[2049:]
		third := writeUserTeam5Version(ctx, t, repo, path, afterSplit)
		awaitPassiveVaultT3(t, ctx, "Ben's alarm on the split group", func(wait context.Context) (bool, error) {
			// a write asks for the newest generation, which Ben's device must refuse
			_, _ = ben.Gkm.EnsureWritable(wait, repoId)
			refused, heads := alarms.raised()
			return 0 < heads || slices.Contains(refused, anaId), nil
		})
		// alarmed, Ben's device opens nothing of the chain it was not shown, and its writes still reach nobody
		held.Reset()
		if info, err := repos[benId].ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: third.PathVersion, Fresh: true}, &held); info != nil || held.Len() != 0 || err == nil {
			t.Fatal("Ben's device read a version under a chain it refuses")
		}
		held.Reset()
		if head, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &held); err != nil || head.Version != third.PathVersion ||
			head.SignerSidecarId != anaId || held.String() != afterSplit {
			t.Fatalf("the ledger's head is not Ana's own: %v", err)
		}
		t.Log("Ben's split generation reached no file, and his device alarmed on the group it was not shown")

		// each write that landed is the ledger's, once, and none of Ben's forged one
		for _, landed := range []*sidecar.EvsWriteResult{first, second, third} {
			closing.Effects().Did(userTeam5VersionEffect, landed.PushId.String())
		}
		closing.Effects().Read(userTeam5VersionEffect, func(readCtx context.Context) ([]string, error) {
			history, err := repo.History(readCtx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
			if err != nil {
				return nil, err
			}
			pushIds := []string{}
			for _, version := range history.Versions {
				pushIds = append(pushIds, version.PushId.String())
			}
			return pushIds, nil
		})
		_, heads := alarms.raised()
		if err := closing.Surprises().Expect("the service told Ben a generation stands that nobody else has", sidecartest.CaseSurpriseAlarm,
			"^"+string(sidecar.SidecarEventHeadAlarm)+" "+string(sidecar.SidecarHeadAlarmFork)+`\b`, min(heads, 1), userTeam5SplitAlarmMaxCount); err != nil {
			t.Fatal(err)
		}
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// The digest of the ReaderKey the key service holds for a device, read by the device itself.
func userTeam5ReaderKeySha256(ctx context.Context, t testing.TB, device *sidecart3.T3Device, sidecarId sidecar.Id) []byte {
	t.Helper()
	args, err := device.Sidecar().GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	gkm, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatal(err)
	}
	state := device.Follower().VerifiedState()
	configRepoId, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepoId, Role: sidecar.GkmScopeRoleRead}})
	signed, err := gkm.ReaderKey(ctx, sidecarId)
	if err != nil {
		t.Fatalf("fetch %s's own ReaderKey: %v", device.Name, err)
	}
	readerKey, err := sidecar.GkmAdmittedReaderKey(state, signed, sidecarId, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("read %s's own ReaderKey: %v", device.Name, err)
	}
	return readerKey.KeySha256
}

// No delivery the service was ever handed at generation or later names keySha256 or one of the recipients.
func requireNoUserTeam5DeliveryTo(t testing.TB, liar *userTeam5LyingKeys, generation uint64, keySha256 []byte, recipients ...sidecar.Id) {
	t.Helper()
	for _, delivery := range liar.deliveryList() {
		if delivery.body == nil || delivery.generation < generation {
			continue
		}
		if bytes.Equal(delivery.body.GetRecipientKeySha256(), keySha256) || slices.Contains(recipients, delivery.recipient) {
			t.Fatalf("generation %d was sealed to a removed device's key, for %s", delivery.generation, delivery.recipient)
		}
	}
}
