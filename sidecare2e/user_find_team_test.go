//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// FIND-1 in a team, which keeps its records on the hosted store only: Dana's new phone waits for her consent before it
// searches her own vault, and reads the vault Ben shares with it only over receipts that Ben can check.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// FIND-1 in a Team: Dana's new phone and her own vault, and the vault that Ben shares with it.
func runUserFind1Team(t *testing.T, run *userVariantRun) {
	t.Helper()
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "FIND-1", nil)
	if err := closing.Surprises().Expect("Dana's laptop warns of the phone Ana admitted under her name, which none of hers signed (§5.6)",
		sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventAdmissionAlarm)+`\b`, 1, 1); err != nil {
		t.Fatal(err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		useUserFindModel(t)
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) { settings.NetworkCount, settings.CaseClose = 0, closing })
		defer world.Close()
		defer space.Close()
		front := &userFindReceiptFront{next: &worldLb{block: world.Block(WorldBlockEvs)}}
		serveUserFindEvs(t, world, privacy.Capture.WrapHandler("evs", front))
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name = "harbor-team"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("create the team: %v", err)
		}
		ana := team.Owner.Devices()[0]
		dana := joinTeamAuditMember(ctx, t, world, team, ana, "dana", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		ben := joinTeamAuditMember(ctx, t, world, team, ana, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		journey := &userFind1TeamJourney{
			world: world, team: team, front: front,
			danaRun: writeUserFindVaultRun(ctx, t, dana.Devices()[0], dana.MemberId, "The harbor wall is mine, says "+privacy.Canary("own note")),
			benRun:  writeUserFindVaultRun(ctx, t, ben.Devices()[0], ben.MemberId, "The harbor wall is Ben's, says "+privacy.Canary("shared note")),
		}
		phone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(dana.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer phone.close(t)
		journey.phone = phone
		journey.searchParked(ctx, t, ana, dana)
		journey.consent(ctx, t, dana)
		loseUserFindEvs(t, world, run, func() {
			// the phone finds the run in its own copy or says it cannot search, and never that there is none
			if found, err := journey.search(ctx, journey.danaRun); err == nil && len(found.Hits) != 1 {
				t.Fatalf("with evs away the phone shows %d hits: %+v", len(found.Hits), found.Status)
			}
		})
		journey.readShared(ctx, t, ben)
		privacy.Check(ctx, t)
		closing.Screens().Says(userVariantPhone, userFind1Hits, journey.danaRun.text)
		closing.Screens().Says(userVariantPhone, "its agent's work", journey.benRun.text)
		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: "Ana's laptop", phone.app.Core().Identity().SidecarId: userVariantPhone,
				dana.Devices()[0].Sidecar().Identity().SidecarId: "Dana's laptop", ben.Devices()[0].Sidecar().Identity().SidecarId: "Ben's laptop",
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: []string{
				"repo_create(directory) by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"sidecar_admit by Ana's laptop", "owner_confirm by Dana's laptop", "evs_share by Ben's laptop",
				// her agent opens on the phone
				"repo_create(agents) by phone", "repo_create(agent) by phone",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The Team, its agents' runs and the front that its pushes pass.
type userFind1TeamJourney struct {
	world *World
	team  *WorldTeam
	front *userFindReceiptFront
	phone *userSdkPhone
	// what Dana's laptop filed in her vault, and what Ben's filed in his
	danaRun *userFindVaultRun
	benRun  *userFindVaultRun
}

// A run one device recorded in its member's vault, its title the text. A team's notes are its directory's instead.
type userFindVaultRun struct {
	vault    *sidecar.EvsRepo
	writerId sidecar.Id
	entryId  sidecar.Id
	text     string
}

// Records a run titled text in the member's new vault. The team record gets a line of it as well.
func writeUserFindVaultRun(ctx context.Context, t testing.TB, device *sidecart3.T3Device, memberId sidecar.Id, text string) *userFindVaultRun {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &memberId, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("make the vault of %s: %v", device.Name, err)
	}
	config := device.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	writerId := device.Sidecar().Identity().SidecarId
	awaitUserFindKeys(ctx, t, evs, writerId, config.State(), vault.RepoId(), sidecar.Id{})
	record, err := device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(config, evs); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("prepare the record of %s: %v", device.Name, err)
	}
	// a run the device does not know would seal tainted, and its text would be withheld
	runs, err := device.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	runId := sidecar.NewId()
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "codex"}); err != nil {
		t.Fatalf("begin a run on %s: %v", device.Name, err)
	}
	filed, err := record.Writer().Append(&sidecar.RecordDraft{
		Kind: sidecar.RecordKindContext, Source: sidecar.RecordSourceObserved, RunId: &runId,
		Body: &protocol.ContextBody{Stage: 1, Harness: "codex", Title: text},
	})
	if err != nil || len(filed) == 0 {
		t.Fatalf("record the run of %s: %d entries, %v", device.Name, len(filed), err)
	}
	if filed[0].LogId != vault.RepoId() || filed[0].Spooled {
		t.Fatalf("the run of %s is not in the vault %s: %+v", device.Name, vault.RepoId(), filed[0])
	}
	if err := record.Land(ctx, filed); err != nil {
		t.Fatalf("land the run of %s: %v", device.Name, err)
	}
	return &userFindVaultRun{vault: vault, writerId: writerId, entryId: filed[0].EntryId, text: text}
}

// Waits until the device can open the vault, and the team's directory where its record writes there too.
func awaitUserFindKeys(ctx context.Context, t testing.TB, evs *sidecar.EvsClient, deviceId sidecar.Id, state *sidecar.ConfigState, vaultId sidecar.Id, directoryId sidecar.Id) {
	t.Helper()
	repoIds := []sidecar.Id{vaultId}
	if slices.Contains(state.RepoWriters(directoryId), deviceId) {
		repoIds = append(repoIds, directoryId)
	}
	for _, repoId := range repoIds {
		if err := s5Wait(ctx, func() error {
			_, err := evs.Repo(repoId).RefIdOf(ctx, sidecar.RecordStreamRefName(deviceId))
			return err
		}); err != nil {
			t.Fatalf("wait for the key of repo %s: %v", repoId, err)
		}
	}
}

// What a search on the phone says of every repo it leaves out.
func (self *userFind1TeamJourney) excluded() (map[string]string, error) {
	tools, err := self.phone.app.Core().SearchTools()
	if err != nil {
		return nil, err
	}
	status, err := tools.Status(&sidecar.SearchStatusToolArgs{})
	if err != nil {
		return nil, err
	}
	reasons := map[string]string{}
	for _, row := range status.Excluded {
		reasons[row.RepoId] = row.Reason
	}
	return reasons, nil
}

// The phone's search of one device's stream in a vault.
func (self *userFind1TeamJourney) search(ctx context.Context, run *userFindVaultRun) (*sidecar.SearchToolResult, error) {
	tools, err := self.phone.app.Core().SearchTools()
	if err != nil {
		return nil, err
	}
	return tools.Search(ctx, &sidecar.SearchToolEnv{Session: sidecar.NewId()}, &sidecar.SearchToolArgs{
		Query: "harbor", Repos: []string{run.vault.RepoId().String()}, Ref: string(sidecar.RecordStreamRefName(run.writerId)),
	})
}

// The team's owner admits Dana's new phone. She has not confirmed it, so it names her vault as waiting for her and shows
// nothing of it, and it does not name Ben's at all.
func (self *userFind1TeamJourney) searchParked(ctx context.Context, t testing.TB, ana *sidecart3.T3Device, dana *WorldTeamMember) {
	t.Helper()
	core := self.phone.app.Core()
	identity := core.Identity()
	pin, err := self.team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: sidecar.Id(self.team.NetworkId).Bytes(), SidecarId: identity.SidecarId.Bytes(),
		IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: "mldsa65-ed25519", MemberId: dana.MemberId.Bytes(),
	})
	if err != nil {
		t.Fatalf("Ana admits Dana's phone: %v", err)
	}
	config, err := core.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatalf("the phone does not follow the team: %v", err)
	}
	state, err := config.WaitFor(ctx, pin.GetVersion())
	if err != nil {
		t.Fatal(err)
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	if acl.ConsentedFor(identity.SidecarId, dana.MemberId) {
		t.Fatal("Ana's admission consented to the phone for Dana")
	}
	danaVault, benVault := self.danaRun.vault.RepoId().String(), self.benRun.vault.RepoId().String()
	var reasons map[string]string
	if err := s5Wait(ctx, func() error {
		var err error
		reasons, err = self.excluded()
		return err
	}); err != nil {
		t.Fatalf("ask the parked phone what it searches: %v", err)
	}
	if reasons[danaVault] != sidecar.SearchExcludedConsentPending || reasons[benVault] != "" {
		t.Fatalf("the parked phone leaves out %v, wanted only Dana's vault %s of the two, as %s", reasons, danaVault, sidecar.SearchExcludedConsentPending)
	}
	for _, run := range []*userFindVaultRun{self.danaRun, self.benRun} {
		found, err := self.search(ctx, run)
		if err != nil {
			t.Fatalf("search on the parked phone: %v", err)
		}
		if len(found.Hits) != 0 || slices.ContainsFunc(found.Coverage, func(row *sidecar.SearchToolCoverage) bool { return row.State == "searched" }) {
			t.Fatalf("the parked phone shows %d hits of a vault it cannot read, over %d refs", len(found.Hits), len(found.Coverage))
		}
	}
	// the app's own search box shows nothing of either, and ends as a search with no match does
	if hits := readUserFindResults(ctx, t, self.phone.app.GetSearch(), &sdk.SidecarSearchQuery{Text: "harbor", Remote: sdk.SidecarSearchRemoteOff}); len(hits) != 0 {
		t.Fatalf("the parked phone's app shows %d hits", len(hits))
	}
}

// Dana confirms the phone on her laptop. The vault no longer waits, and the phone finds what the laptop filed there.
func (self *userFind1TeamJourney) consent(ctx context.Context, t testing.TB, dana *WorldTeamMember) {
	t.Helper()
	core := self.phone.app.Core()
	phoneId := core.Identity().SidecarId
	pin, err := self.team.FileStatement(ctx, dana.Devices()[0], bridge.SignedType_SIGNED_OWNER_CONFIRM, &protocol.OwnerConfirm{SidecarId: phoneId.Bytes()})
	if err != nil {
		t.Fatalf("Dana confirms her phone on her laptop: %v", err)
	}
	state, err := core.ConfigFollower().Client().WaitFor(ctx, pin.GetVersion())
	if err != nil {
		t.Fatal(err)
	}
	vaultId := self.danaRun.vault.RepoId()
	awaitUserFindKeys(ctx, t, core.EvsClient(), phoneId, state, vaultId, self.team.DirectoryId())
	var found *sidecar.SearchToolResult
	if err := s5Wait(ctx, func() error {
		var err error
		if found, err = self.search(ctx, self.danaRun); err != nil {
			return err
		}
		if len(found.Hits) == 0 {
			return fmt.Errorf("it shows no hit over %d refs", len(found.Coverage))
		}
		return nil
	}); err != nil {
		t.Fatalf("search her own vault on the confirmed phone: %v", err)
	}
	showUserFind1(userFind1Hits, fmt.Sprint(found.Hits[0].Fields["title"]))
	if hit := found.Hits[0]; len(found.Hits) != 1 || hit.Fields["title"] != self.danaRun.text || hit.Trust != string(sidecar.SearchTrustOwn) || hit.Stub {
		t.Fatalf("the confirmed phone shows %d hits, the first %+v", len(found.Hits), found.Hits[0])
	}
	if reasons, err := self.excluded(); err != nil || reasons[vaultId.String()] == sidecar.SearchExcludedConsentPending {
		t.Fatalf("Dana's vault still waits for her: %v, %v", reasons, err)
	}
}

// Ben shares his vault with Dana's phone. While evs takes no receipt from it, her agent reads nothing there. Once it
// does, the agent reads Ben's run, and Ben's own device finds the phone's signed receipt for each object of it.
func (self *userFind1TeamJourney) readShared(ctx context.Context, t testing.TB, ben *WorldTeamMember) {
	t.Helper()
	core := self.phone.app.Core()
	phoneId := core.Identity().SidecarId
	vaultId := self.benRun.vault.RepoId()
	pin, err := self.team.FileStatement(ctx, ben.Devices()[0], bridge.SignedType_SIGNED_EVS_SHARE, &protocol.EvsShare{
		RepoId: vaultId.Bytes(), Subject: phoneId.Bytes(),
	})
	if err != nil {
		t.Fatalf("Ben shares his vault with Dana's phone: %v", err)
	}
	if _, err := core.ConfigFollower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	if err := s5Wait(ctx, func() error {
		_, err := core.EvsClient().Repo(vaultId).RefIdOf(ctx, sidecar.RecordStreamRefName(self.benRun.writerId))
		return err
	}); err != nil {
		t.Fatalf("the phone waits for the key of Ben's vault: %v", err)
	}
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	self.front.watch(vaultId, phoneId, func() bool {
		entry, found := record.Reader().Entry(vaultId, self.benRun.entryId)
		return found && len(entry.Body) != 0
	})
	agent := openUserFindAgent(ctx, t, "phone", userVariantPhone, self.phone.app, true)
	read := func() *userFindRecordRows {
		t.Helper()
		call := agent.ask(ctx, t, &userFindCall{name: sidecar.HarnessToolRecordQuery, args: map[string]any{"log": sidecar.EvsKeyId(vaultId), "kind": "context"}})[0]
		var answer struct{ Data *userFindRecordRows }
		if err := json.Unmarshal([]byte(call.text), &answer); err != nil || answer.Data == nil {
			t.Fatalf("record_query answered %q: %v", call.text, err)
		}
		return answer.Data
	}

	self.front.refuse(true)
	if shown := read(); len(shown.Rows) != 0 || !shown.Stale {
		t.Fatalf("without a receipt the agent reads %d rows, stale %t", len(shown.Rows), shown.Stale)
	}
	if refused, taken, _ := self.front.counts(); refused == 0 || taken != 0 {
		t.Fatalf("evs refused %d receipts and took %d while it refused them", refused, taken)
	}
	if receipts := self.readReceipts(ctx, t, ben.Devices()[0], phoneId); len(receipts) != 0 {
		t.Fatalf("Ben finds receipts for %d objects that evs never took", len(receipts))
	}

	self.front.refuse(false)
	shown := read()
	if len(shown.Rows) != 1 || shown.Stale {
		t.Fatalf("the agent reads %d rows of Ben's vault, stale %t", len(shown.Rows), shown.Stale)
	}
	if row := shown.Rows[0]; row.EntryId != sidecar.EvsKeyId(self.benRun.entryId) || row.Stub || row.Body.Title != self.benRun.text {
		t.Fatalf("the agent reads %+v", row)
	}
	if _, taken, early := self.front.counts(); taken == 0 || early != 0 {
		t.Fatalf("evs took %d receipts, %d of them after the run was already open", taken, early)
	}
	receipts := self.readReceipts(ctx, t, ben.Devices()[0], phoneId)
	for object, name := range self.runObjects(ctx, t) {
		if receipts[object] != 1 {
			t.Fatalf("Ben finds %d receipts for %s of his run", receipts[object], name)
		}
	}

	// reading it again the same day takes no second receipt
	_, before, _ := self.front.counts()
	if again := read(); len(again.Rows) != 1 {
		t.Fatalf("the agent's second read shows %d rows", len(again.Rows))
	}
	if _, after, _ := self.front.counts(); after != before {
		t.Fatalf("the second read left %d more receipts", after-before)
	}

	// a search shows the run or says that it leaves the vault out: it never misses it in silence
	found, err := self.search(ctx, self.benRun)
	if err != nil {
		t.Fatalf("search Ben's vault on the phone: %v", err)
	}
	named := slices.ContainsFunc(found.Coverage, func(row *sidecar.SearchToolCoverage) bool {
		return row.RepoId == vaultId.String() && row.State != "" && row.State != "searched"
	})
	if len(found.Hits) == 0 && !named {
		t.Fatalf("a search of Ben's vault shows nothing and names nothing it left out, over %d refs", len(found.Coverage))
	}
	for _, hit := range found.Hits {
		if hit.Fields["title"] != self.benRun.text || hit.Trust != string(sidecar.SearchTrustMember) {
			t.Fatalf("a search of Ben's vault shows %+v", hit)
		}
	}
	for _, row := range found.Coverage {
		t.Logf("a search of Ben's vault from Dana's phone: %d hits, %s", len(found.Hits), row.State)
	}
}

// What the record screen lists, a stub for each entry whose body isn't there.
type userFindRecordRows struct {
	Rows []struct {
		EntryId string `json:"entry_id"`
		Stub    bool
		Body    struct{ Title string }
	}
	Stale bool
}

// The stored objects that hold Ben's run, by id, each with what it is.
func (self *userFind1TeamJourney) runObjects(ctx context.Context, t testing.TB) map[string]string {
	t.Helper()
	streams, err := self.benRun.vault.ReadStreams(ctx, []*sidecar.EvsStreamRead{{RefName: sidecar.RecordStreamRefName(self.benRun.writerId)}})
	for _, stream := range streams {
		defer stream.Close()
	}
	if err != nil || len(streams) != 1 {
		t.Fatalf("read Ben's stream: %v", err)
	}
	objects := map[string]string{}
	for _, version := range streams[0].Versions {
		for _, file := range version.Files {
			for _, id := range file.Entry.GetSlotIds() {
				objects[string(id)] = "a key slot"
			}
			for _, location := range file.Entry.GetChain() {
				if id := location.GetId(); len(id) != 0 {
					objects[string(id)] = "a segment"
				}
			}
		}
	}
	if len(objects) == 0 {
		t.Fatal("Ben's stream names no stored object")
	}
	return objects
}

// How many receipts readerId left in Ben's vault for each object, read and checked on Ben's device.
func (self *userFind1TeamJourney) readReceipts(ctx context.Context, t testing.TB, device *sidecart3.T3Device, readerId sidecar.Id) map[string]int {
	t.Helper()
	config := device.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	publicKey := config.State().IdentityKey(readerId)
	byteCount := sidecar.DefaultSidecarSettings().Record.DepositByteCount
	receipts := map[string]int{}
	if err := self.benRun.vault.ReadDeposits(ctx, readerId, 0, func(deposit *sidecar.EvsDeposit, body io.Reader) error {
		if deposit.SignerSidecarId != readerId {
			return fmt.Errorf("a deposit of %s", deposit.SignerSidecarId)
		}
		raw, err := io.ReadAll(io.LimitReader(body, int64(byteCount)+1))
		if err != nil {
			return err
		}
		entries, err := sidecar.RecordDepositBatchParse(sidecar.BlobOf(raw), byteCount)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			var signed bridge.Signed
			if err := proto.Unmarshal(entry.Signed, &signed); err != nil {
				return err
			}
			if !bytes.Equal(signed.GetSignerId(), readerId.Bytes()) {
				return errors.New("the receipt names another signer")
			}
			if err := bridge.VerifySigned(&signed, sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER, bridge.SignedKeyAlgDouble, publicKey); err != nil {
				return err
			}
			header, err := sidecar.ParseStoredRecordHeader(signed.GetBody())
			if err != nil {
				return err
			}
			if header.Kind() != sidecar.RecordKindRead {
				return fmt.Errorf("a deposit of kind %d", header.Kind())
			}
			sealed, err := sidecar.RecordStreamBytes(entry.SealedBody)
			if err != nil {
				return err
			}
			opened, err := sidecar.RecordOpen(header, sealed, entry.Key, entry.Salt)
			if err != nil {
				return err
			}
			var read protocol.ReadBody
			if err := proto.Unmarshal(opened, &read); err != nil {
				return err
			}
			if read.GetPurpose() != uint32(sidecar.RecordReadPurposeRead) {
				return fmt.Errorf("a receipt of purpose %d", read.GetPurpose())
			}
			for _, id := range read.GetObjectIds() {
				receipts[string(id)] += 1
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("Ben reads the receipts in his vault: %v", err)
	}
	return receipts
}

// Has the world's evs answered by handler.
func serveUserFindEvs(t testing.TB, world *World, handler http.Handler) {
	t.Helper()
	block, api := world.Block(WorldBlockEvs), world.T3().Api()
	for _, served := range []http.Handler{nil, handler} {
		if err := api.ServeService(block.service, served); err != nil {
			t.Fatal(err)
		}
	}
}

// Stands before evs and sees the receipts one device deposits in one vault, which it refuses while told to.
type userFindReceiptFront struct {
	next http.Handler

	stateLock sync.Mutex
	vaultId   sidecar.Id
	readerId  sidecar.Id
	// whether the reader already holds the text open, asked as each receipt arrives
	open    func() bool
	refuses bool
	refused int
	taken   int
	early   int
}

// Has the front look for readerId's receipt in pushes to the vault, and ask open whether it came too early.
func (self *userFindReceiptFront) watch(vaultId sidecar.Id, readerId sidecar.Id, open func() bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.vaultId, self.readerId, self.open = vaultId, readerId, open
}

// Has the front refuse the receipt, or take it again.
func (self *userFindReceiptFront) refuse(refuses bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refuses = refuses
}

// The receipts refused and taken, and those of the taken that came once the text was open.
func (self *userFindReceiptFront) counts() (int, int, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.refused, self.taken, self.early
}

// Whether request is a deposit of the watched reader in the watched vault. The body is left as it came.
func (self *userFindReceiptFront) receipt(request *http.Request, vaultId sidecar.Id, readerId sidecar.Id) (bool, error) {
	if vaultId == (sidecar.Id{}) || request.Method != http.MethodPost || request.URL.Path != "/evs/v1/repos/"+sidecar.EvsKeyId(vaultId)+"/push" {
		return false, nil
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return false, err
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	var push protocol.EvsPushRequest
	if err := proto.Unmarshal(body, &push); err != nil {
		return false, err
	}
	statement, err := sidecar.ParseEvsStatement(push.GetStatement())
	if errors.Is(err, sidecar.ErrEvsFormatUnsupported) {
		statement, err = sidecar.ParseEvsStatementFormat2(push.GetStatement())
	}
	if err != nil {
		return false, err
	}
	return statement.Push.GetRefKind() == uint32(protocol.EvsRefKind_EVS_REF_DEPOSIT) && bytes.Equal(statement.Push.GetSignerSidecarId(), readerId.Bytes()), nil
}

// Counts a push that carries the reader's receipt, and refuses it while told to. Every other request goes on to evs.
func (self *userFindReceiptFront) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	self.stateLock.Lock()
	vaultId, readerId, open, refuses := self.vaultId, self.readerId, self.open, self.refuses
	self.stateLock.Unlock()
	receipt, err := self.receipt(r, vaultId, readerId)
	if err != nil {
		http.Error(w, "the case could not read the push", http.StatusBadRequest)
		return
	}
	if receipt {
		early := open()
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			switch {
			case refuses:
				self.refused += 1
			default:
				self.taken += 1
				if early {
					self.early += 1
				}
			}
		}()
		if refuses {
			http.Error(w, "", http.StatusForbidden)
			return
		}
	}
	self.next.ServeHTTP(w, r)
}
