//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Whose an enclave is, as every device of a Team reads it from the signed log alone.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// How long an enclave of the case is admitted for.
const merge7EnclaveLife = 48 * time.Hour

// MERGE-7: Dana and Cleo each sponsor enclaves in one Team that keeps no policy document. Cleo's enclave is hers from
// its first admission and the network's indexer is its admins', on every device that reads the log, whenever it reads
// it.
func TestE2eUserMerge7(t *testing.T) {
	qualification := qualifyUserReview(t, "MERGE-7", 2)
	closing := newCaseClose(t, "MERGE-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.NetworkCount, settings.CaseClose = 0, closing
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "dana-enclaves", 1, nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		desktop := team.Owner.Devices()[0]
		// a Team starts under a document, and no reader here may take the tags from one
		if pin, err := userDecSaveHead(ctx, desktop, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadPolicyPath, nil)
		}); err != nil {
			t.Fatalf("take the Team's starting document away: %v", err)
		} else if err := team.Sync(ctx, pin.GetVersion()); err != nil {
			t.Fatal(err)
		}
		cleo, devices := joinMergeTeam(ctx, t, team, "cleo", 1, nil)
		// an enclave reads the network's config by its sponsor's vault, which her laptop makes at its first run
		evs, err := devices[0].EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &cleo.MemberId, Confirmed: true})
		if err != nil {
			t.Fatalf("make Cleo's vault: %v", err)
		}
		// what she keeps there about her enclave is for her devices alone
		const purpose = "enclave-purpose.txt"
		words := "The enclave drafts " + world.T3().Net().Capture().CanaryText("a note in Cleo's vault")
		if _, err := vault.Write(ctx, &sidecar.EvsWriteArgs{Path: purpose, Content: strings.NewReader(words), Size: int64(len(words))}); err != nil {
			t.Fatalf("write in Cleo's vault: %v", err)
		}
		closing.Screens().Reads("Cleo's laptop", "her note", func(ctx context.Context) (string, error) {
			var read strings.Builder
			_, err := vault.ReadHead(ctx, &sidecar.EvsReadArgs{Path: purpose, Fresh: true}, &read)
			return read.String(), err
		})
		closing.Screens().Says("Cleo's laptop", "her note", words)
		self := &merge7Team{WorldTeam: team, world: world, qualification: qualification, desktop: desktop, laptop: devices[0], cleo: cleo}
		self.claim(ctx, t)
		self.designate(ctx, t)

		names := map[sidecar.Id]string{}
		for name, device := range map[string]*sidecart3.T3Device{"Dana's desktop": desktop, "Cleo's laptop": self.laptop, "Cleo's phone": self.phone, "Cleo's enclave": self.room, "the indexer": self.indexer} {
			names[device.Sidecar().Identity().SidecarId] = name
		}
		files := []*caseRepoFile{{repo: vault, path: purpose, versions: []*caseFileWrite{{deviceName: "Cleo's laptop", byteCount: len(words)}}}}
		closing.expect(&caseNetwork{network: team.T3Network, client: desktop.Follower().Client(), deviceNames: names, files: files, statements: []string{
			"repo_create(directory) by Dana's desktop", "member_admit by Dana's desktop", "sidecar_admit by Dana's desktop",
			"repo_create(vault) by Cleo's laptop", "sidecar_admit by Cleo's laptop", "sidecar_admit by Dana's desktop",
			"key_register by Cleo's enclave", "key_register by the indexer", "indexer_set by Dana's desktop", "sidecar_admit by Cleo's laptop",
		}})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// The Team, the devices that read its log each for itself, and the enclaves it admits.
type merge7Team struct {
	*WorldTeam
	world *World
	// the run's fault: Cleo's admission of her enclave, then Dana's designation of the indexer, each asked twice
	qualification   *userReviewQualification
	desktop, laptop *sidecart3.T3Device
	cleo            *WorldTeamMember
	// Cleo's enclave and the network's indexer, by the ids their sponsors drew
	room, indexer          *sidecart3.T3Device
	roomId, indexerId      sidecar.Id
	roomPin, indexerPin    *bridge.AuthPin
	roomKey, indexerSshKey []byte
	// a device that reads the log for the first time after everything above
	phone *sidecart3.T3Device
}

// The tags of an enclave as the format alone gives them, which is all a reader has with no policy to look in.
func merge7Tags(enclaveId sidecar.Id) [][]byte {
	tags := [][]byte{}
	for _, value := range [][]byte{nil, enclaveId.Bytes()} {
		digest := sha256.Sum256(append([]byte("urnetwork-sidecar-v1/acl-atom\x00\x07\x00"), value...))
		tags = append(tags, digest[:16])
	}
	return tags
}

// The state of the log as device verified it, to its tip.
func merge7State(ctx context.Context, t testing.TB, device *sidecart3.T3Device) *sidecar.ConfigState {
	t.Helper()
	client := device.Follower().Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatalf("%s reads the log: %v", device.Name, err)
	}
	return client.State()
}

// Enrolls a machine under the credential of who starts it; nobody has admitted it.
func (self *merge7Team) enroll(ctx context.Context, t testing.TB, name string, member *WorldTeamMember, tags ...string) *sidecart3.T3Device {
	t.Helper()
	args := &sidecart3.T3EnrollArgs{Name: name, Count: 1, Root: member.Root, Tags: tags}
	if len(tags) == 0 {
		args.MemberId, args.Settings = member.MemberId, self.settings.MemberDeviceSettings
	}
	devices, err := self.AddSidecarsWith(ctx, args)
	if err != nil {
		t.Fatalf("enroll %s: %v", name, err)
	}
	return devices[0]
}

// The admission of device as an incarnation of enclaveId: an agents' enclave of sponsor, or the network's indexer
// where sponsor is nil.
func merge7Admission(device *sidecart3.T3Device, sponsor *WorldTeamMember, enclaveId sidecar.Id) *protocol.SidecarAdmit {
	identity := device.Sidecar().Identity()
	admission := &protocol.SidecarAdmit{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(), IdentityPublicKey: identity.IdentityPublicKey,
		IdentityAlg: model.SidecarIdentityAlgDouble, TagIds: merge7Tags(enclaveId), NotAfter: time.Now().Add(merge7EnclaveLife).UnixMilli(),
	}
	if sponsor != nil {
		admission.MemberId = sponsor.MemberId.Bytes()
		admission.Capabilities = uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE)
	}
	return admission
}

// Files an admission and follows the log on the machine it admits.
func (self *merge7Team) admit(ctx context.Context, t testing.TB, signer, device *sidecart3.T3Device, admission *protocol.SidecarAdmit) *bridge.AuthPin {
	t.Helper()
	pin, err := self.FileStatement(ctx, signer, bridge.SignedType_SIGNED_SIDECAR_ADMIT, admission)
	if err != nil {
		t.Fatalf("%s admits %s: %v", signer.Name, device.Name, err)
	}
	if err := self.Follow(ctx, []*sidecart3.T3Device{device}); err != nil {
		t.Fatal(err)
	}
	return pin
}

// A log of device's own, read again from what it keeps, for entries the network's log never took.
func merge7TestLog(t testing.TB, device *sidecart3.T3Device) *sidecar.ConfigLog {
	t.Helper()
	log, err := sidecar.RestoreConfigLogRowsOnly(sidecar.DefaultConfigLogSettings(), device.Follower().Client().Log().Retained(), sidecar.ConfigNoRowsSource{}, nil)
	if err != nil {
		t.Fatalf("%s reads its log again: %v", device.Name, err)
	}
	return log
}

// Puts a signed statement on log as its next entry at at, as a sequencer that checked nothing would.
func merge7Sequence(t testing.TB, log *sidecar.ConfigLog, networkId sidecar.Id, signed []byte, at time.Time) sidecar.ConfigVerdict {
	t.Helper()
	pin := log.Pin()
	entry, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.AuthEntry{
		NetworkId: networkId.Bytes(), N: pin.GetVersion() + 1, PrevChain: pin.GetChain(), Kind: bridge.AuthEntryKindStatement, TimeMs: at.UnixMilli(), Body: signed,
	})
	if err != nil {
		t.Fatal(err)
	}
	verdict, err := log.Apply(entry, sidecar.ConfigNoRowsSource{})
	if err != nil {
		t.Fatalf("the test log stopped: %v", err)
	}
	return verdict
}

// api refuses the admission signer files, and so does each reader for itself, on its own log and on one that took the
// entry anyway: tag stays with the machine that claimed it.
func (self *merge7Team) refuse(ctx context.Context, t testing.TB, what string, signer *sidecart3.T3Device, admission *protocol.SidecarAdmit, tag, claimant sidecar.Id) {
	t.Helper()
	merge7State(ctx, t, signer)
	signed, err := self.SignStatement(signer, bridge.SignedType_SIGNED_SIDECAR_ADMIT, admission)
	if err != nil {
		t.Fatal(err)
	}
	requireUserDecRefused(ctx, t, what, signer, func() error {
		_, err := self.PostStatement(ctx, signer, signed)
		return err
	})
	// the same admission under an id nobody claimed is one every reader takes, so the claim alone refuses it
	unclaimed := proto.CloneOf(admission)
	unclaimed.TagIds = merge7Tags(sidecar.NewEnclaveId())
	unclaimedSigned, err := self.SignStatement(signer, bridge.SignedType_SIGNED_SIDECAR_ADMIT, unclaimed)
	if err != nil {
		t.Fatal(err)
	}
	for _, reader := range []*sidecart3.T3Device{self.desktop, self.laptop} {
		merge7State(ctx, t, reader)
		if verdict := reader.Follower().Client().Log().Check(unclaimedSigned, time.Now().UnixMilli()); !verdict.Accepted() {
			t.Errorf("%s refuses %s even under an id of its own: %v", reader.Name, what, verdict.Refusal)
		}
		if verdict := reader.Follower().Client().Log().Check(signed, time.Now().UnixMilli()); !errors.Is(verdict.Refusal, sidecar.ErrConfigAuthority) {
			t.Errorf("%s judges %s: %v", reader.Name, what, verdict.Refusal)
		}
		log := merge7TestLog(t, reader)
		if verdict := merge7Sequence(t, log, sidecar.Id(self.NetworkId), signed, time.Now()); !errors.Is(verdict.Refusal, sidecar.ErrConfigAuthority) {
			t.Errorf("%s's log takes %s: %v", reader.Name, what, verdict.Refusal)
		}
		if incarnations := log.State().EnclaveIncarnations(tag); !slices.Equal(incarnations, []sidecar.Id{claimant}) {
			t.Errorf("%s: %s's log names %v under the tag", what, reader.Name, incarnations)
		}
	}
}

// Step 1: Cleo's enclave is the first under its id, and Dana, who owns the Team, takes no part of it.
func (self *merge7Team) claim(ctx context.Context, t testing.TB) {
	t.Helper()
	self.roomId = sidecar.NewEnclaveId()
	tags := merge7Tags(self.roomId)
	if !bytes.Equal(tags[0], sidecar.EnclaveTagAtom().Bytes()) || !bytes.Equal(tags[1], sidecar.EnclaveIdTagAtom(self.roomId).Bytes()) {
		t.Fatal("a device derives other tags than the format gives")
	}
	tag := sidecar.EnclaveIdTagAtom(self.roomId)
	for _, reader := range []*sidecart3.T3Device{self.desktop, self.laptop} {
		state := merge7State(ctx, t, reader)
		acl, err := state.Acl()
		if err != nil || acl.HasDocument() || !state.AuthFeatureOn(sidecar.AuthFeatureEnclaves) || state.EnclaveTagClaim(tag) != nil {
			t.Fatalf("%s reads a policy, a claim or a network that takes no enclave: %v", reader.Name, err)
		}
		if listed, owned := userDecTagStanding(t, reader, tag); listed || owned {
			t.Errorf("%s's policy names the enclave's tag", reader.Name)
		}
	}
	self.room = self.enroll(ctx, t, "cleo-room", self.cleo)
	pin, err := self.qualification.filesOnce(ctx, t, self.T3Network, self.world, self.laptop, bridge.SignedType_SIGNED_SIDECAR_ADMIT, merge7Admission(self.room, self.cleo, self.roomId))
	if err != nil {
		t.Fatalf("Cleo admits her enclave: %v", err)
	}
	if err := self.Follow(ctx, []*sidecart3.T3Device{self.room}); err != nil {
		t.Fatal(err)
	}
	self.roomPin = pin
	rival := self.enroll(ctx, t, "dana-room", self.Owner)
	claimant := self.room.Sidecar().Identity().SidecarId
	self.refuse(ctx, t, "Dana's enclave under Cleo's id", self.desktop, merge7Admission(rival, self.Owner, self.roomId), tag, claimant)
	self.refuse(ctx, t, "an indexer under Cleo's id", self.desktop, merge7Admission(rival, nil, self.roomId), tag, claimant)
	self.requireClaims(ctx, t, self.desktop, self.laptop)
}

// Every reader names the same claimants, by rows that are alike to the byte.
func (self *merge7Team) requireClaims(ctx context.Context, t testing.TB, readers ...*sidecart3.T3Device) {
	t.Helper()
	first := []byte(nil)
	for _, reader := range readers {
		state := merge7State(ctx, t, reader)
		for _, row := range []struct {
			enclaveId sidecar.Id
			device    *sidecart3.T3Device
			memberId  []byte
			pin       *bridge.AuthPin
		}{
			{enclaveId: self.roomId, device: self.room, memberId: self.cleo.MemberId.Bytes(), pin: self.roomPin},
			{enclaveId: self.indexerId, device: self.indexer, pin: self.indexerPin},
		} {
			if row.device == nil {
				continue
			}
			sidecarId := row.device.Sidecar().Identity().SidecarId
			claim := state.EnclaveTagClaim(sidecar.EnclaveIdTagAtom(row.enclaveId))
			if claim == nil || !bytes.Equal(claim.GetMemberId(), row.memberId) || claim.GetAdmins() != (row.memberId == nil) ||
				!bytes.Equal(claim.GetSidecarId(), sidecarId.Bytes()) || claim.GetAt() != row.pin.GetVersion() {
				t.Errorf("%s reads the claim of %s as %v", reader.Name, row.device.Name, claim)
			}
			if incarnations := state.EnclaveIncarnations(sidecar.EnclaveIdTagAtom(row.enclaveId)); !slices.Equal(incarnations, []sidecar.Id{sidecarId}) {
				t.Errorf("%s names %v under the tag of %s", reader.Name, incarnations, row.device.Name)
			}
		}
		rows, err := proto.MarshalOptions{Deterministic: true}.Marshal(state.Rows())
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = rows
		} else if !bytes.Equal(first, rows) {
			t.Errorf("%s projects other rows than %s", reader.Name, readers[0].Name)
		}
	}
}

// A machine registers the SSH key it answers under, as itself.
func (self *merge7Team) registerSsh(ctx context.Context, t testing.TB, device *sidecart3.T3Device, memberId []byte) []byte {
	t.Helper()
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyId := sidecar.NewId().Bytes()
	if _, err := self.FileStatement(ctx, device, bridge.SignedType_SIGNED_KEY_REGISTER, &protocol.KeyRegister{
		KeyId: keyId, MemberId: memberId, Alg: bridge.KeyAlg_KEY_ALG_SSH_ED25519, PublicKey: publicKey, Purpose: bridge.KeyPurpose_KEY_PURPOSE_SSH,
		NotAfter: time.Now().Add(24 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatalf("%s registers its SSH key: %v", device.Name, err)
	}
	return keyId
}

// Step 2: the network's indexer, whose day runs from the entry that designated it, whoever reads that entry when.
func (self *merge7Team) designate(ctx context.Context, t testing.TB) {
	t.Helper()
	self.indexerId = sidecar.NewEnclaveId()
	tags := merge7Tags(self.indexerId)
	self.indexer = self.enroll(ctx, t, "house-indexer", self.Owner, hex.EncodeToString(tags[0]), hex.EncodeToString(tags[1]))
	self.indexerPin = self.admit(ctx, t, self.desktop, self.indexer, merge7Admission(self.indexer, nil, self.indexerId))
	rival := self.enroll(ctx, t, "cleo-other-room", self.cleo)
	self.refuse(ctx, t, "Cleo's enclave under the indexer's id", self.laptop, merge7Admission(rival, self.cleo, self.indexerId),
		sidecar.EnclaveIdTagAtom(self.indexerId), self.indexer.Sidecar().Identity().SidecarId)
	self.roomKey = self.registerSsh(ctx, t, self.room, self.cleo.MemberId.Bytes())
	self.indexerSshKey = self.registerSsh(ctx, t, self.indexer, nil)

	merge7State(ctx, t, self.desktop)
	before := time.Now()
	// where api's answer is lost Dana is told that her decision stands and is posted again, and the log holds it once
	lost, designated := self.qualification.falls(), func() {}
	if lost {
		designated = self.qualification.put(t, self.world, userLostConfigDelta())
	}
	if err := self.desktop.Sidecar().DesignateIndexerSidecar(ctx, &sidecar.IndexerDesignation{
		EnclaveId: &self.indexerId, Scope: protocol.IndexerScope_INDEXER_SCOPE_NETWORK, ConfigKey: self.desktop.Follower().CurrentConfigKey,
		Services: []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MAIL, protocol.IndexerService_INDEXER_SERVICE_SEARCH},
	}, sidecar.SidecarActConfirmed, nil); lost != errors.Is(err, sidecar.ErrSidecarActPending) || !lost && err != nil {
		t.Fatalf("Dana designates the indexer, its answer lost %t: %v", lost, err)
	}
	designated()
	pin := merge7State(ctx, t, self.desktop).Pin()
	designatedMs := self.requireDesignation(ctx, t, self.desktop, pin.GetVersion(), 0)
	if designatedMs < before.Add(-time.Second).UnixMilli() || time.Now().Add(time.Second).UnixMilli() < designatedMs {
		t.Errorf("the designation takes effect at %d, filed at %d", designatedMs, before.UnixMilli())
	}
	self.requireDesignation(ctx, t, self.laptop, pin.GetVersion(), designatedMs)
	self.replay(ctx, t, pin, designatedMs)

	// a base folds the entries away, and a device that starts there reads the same
	result, err := self.desktop.Sidecar().SetTlsRoutes(ctx, sidecar.Id(self.NetworkId), "tls/443/blog", []sidecar.TlsSignInRoute{{Prefix: "/", Mode: "required"}}, sidecar.SidecarActConfirmed)
	if err != nil || result.Rules != sidecar.TlsSignInRulesSaved {
		t.Fatalf("Dana saves the network's config: %+v, %v", result, err)
	}
	base := merge7State(ctx, t, self.desktop).Base().GetVersion()
	if base <= pin.GetVersion() {
		t.Fatalf("the save made no base past the designation: %d", base)
	}
	if err := self.Sync(ctx, base); err != nil {
		t.Fatal(err)
	}
	phones, err := self.AddMemberDevices(ctx, self.cleo, nil, 1)
	if err != nil {
		t.Fatalf("enroll Cleo's phone: %v", err)
	}
	self.phone = phones[0]
	readers := []*sidecart3.T3Device{self.desktop, self.laptop, self.phone}
	for _, reader := range readers {
		self.requireDesignation(ctx, t, reader, pin.GetVersion(), designatedMs)
	}
	self.requireClaims(ctx, t, readers...)
}

// Reads the designation as reader does: its id, entry, signer, running machine and SSH signers, and the hour the
// indexer may first receive. Answers when it took effect, which is designatedMs where that is known.
func (self *merge7Team) requireDesignation(ctx context.Context, t testing.TB, reader *sidecart3.T3Device, at uint64, designatedMs int64) int64 {
	t.Helper()
	state, delay := merge7State(ctx, t, reader), sidecar.DefaultEnclaveSettings().IndexerTeamReceptionDelay
	indexer, ok := state.EnclaveIndexer(time.Now().UnixMilli(), delay, nil)
	if !ok {
		t.Fatalf("%s reads no designation", reader.Name)
	}
	if designatedMs == 0 {
		designatedMs = indexer.TimeMs
	}
	running := self.indexer.Sidecar().Identity().SidecarId
	if delay != 24*time.Hour || indexer.EnclaveId != self.indexerId || indexer.At != at || indexer.TimeMs != designatedMs || !indexer.HasRunning || indexer.Running != running ||
		indexer.Signer != self.desktop.Sidecar().Identity().SidecarId || indexer.Receiving || indexer.ReceptionMs != designatedMs+delay.Milliseconds() {
		t.Errorf("%s reads the designation as %+v", reader.Name, indexer)
	}
	for _, row := range []struct {
		afterMs   int64
		receiving bool
	}{{afterMs: delay.Milliseconds() - 1}, {afterMs: delay.Milliseconds(), receiving: true}} {
		if later, ok := state.EnclaveIndexer(designatedMs+row.afterMs, delay, nil); !ok || later.Receiving != row.receiving {
			t.Errorf("%s, %d ms after the designation, reads receiving %t", reader.Name, row.afterMs, ok && later.Receiving)
		}
	}
	for _, row := range []struct {
		keyId  []byte
		device *sidecart3.T3Device
	}{{keyId: self.roomKey, device: self.room}, {keyId: self.indexerSshKey, device: self.indexer}} {
		if key := state.RegisteredKey(row.keyId); key == nil || !bytes.Equal(key.GetSigner(), row.device.Sidecar().Identity().SidecarId.Bytes()) || key.GetPurpose() != bridge.KeyPurpose_KEY_PURPOSE_SSH {
			t.Errorf("%s reads the SSH key of %s as %v", reader.Name, row.device.Name, key)
		}
	}
	return designatedMs
}

// The signed designation again, most of a day later: api answers the entry it has, and no log starts the day again.
func (self *merge7Team) replay(ctx context.Context, t testing.TB, pin *bridge.AuthPin, designatedMs int64) {
	t.Helper()
	delay := sidecar.DefaultEnclaveSettings().IndexerTeamReceptionDelay
	var signed []byte
	for _, entryBytes := range self.desktop.Follower().Client().Log().Retained().Entries {
		entry := &bridge.AuthEntry{}
		if err := proto.Unmarshal(entryBytes, entry); err != nil {
			t.Fatal(err)
		}
		if entry.GetN() == pin.GetVersion() {
			signed = entry.GetBody()
		}
	}
	if len(signed) == 0 {
		t.Fatal("Dana's desktop keeps no entry of the designation")
	}
	if again, err := self.PostStatement(ctx, self.desktop, signed); err != nil || !proto.Equal(again, pin) {
		t.Errorf("api answers the designation posted again with %v, %v; its entry is %v", again, err, pin)
	}
	later := time.UnixMilli(designatedMs).Add(delay - time.Hour)
	for _, reader := range []*sidecart3.T3Device{self.desktop, self.laptop} {
		if tip := merge7State(ctx, t, reader).Pin(); tip.GetVersion() != pin.GetVersion() {
			t.Errorf("the designation posted again moved %s's log to %d", reader.Name, tip.GetVersion())
		}
		log := merge7TestLog(t, reader)
		if verdict := merge7Sequence(t, log, sidecar.Id(self.NetworkId), signed, later); verdict.Accepted() {
			t.Errorf("%s's log takes the designation a second time", reader.Name)
		}
		indexer, ok := log.State().EnclaveIndexer(designatedMs+delay.Milliseconds(), delay, nil)
		if !ok || indexer.TimeMs != designatedMs || indexer.At != pin.GetVersion() || !indexer.Receiving {
			t.Errorf("after a replay %s's log reads the designation as %+v", reader.Name, indexer)
		}
	}
}
