//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SAFE-3 where a person's own device holds the store: Dana's NAS on store, her phone's island on island. No service of
// ours checks a signature there, so each device is the forger's only judge.
package sidecare2e

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// How long the community journey may take.
const safeCommunityLimit = 5 * time.Minute

// Dana's phone, her tablet and, on store, the NAS both keep their content on; on island the tablet holds an island of
// its own. The forgers try each act a key of the phone's signs, then stand in for the tablet.
func runUserSafe3Community(t *testing.T, run *safeQualification) {
	t.Helper()
	t.Cleanup(func() { run.report(t) })
	closing := newSafeClose(t, "SAFE-3", safeCloseOwnStore, safeCloseUnbought)
	e2eTestEnv().Run(t, func(t testing.TB) {
		onStore := run.Variant == userVariantStore
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Phone, settings.Laptop = true, false
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), safeCommunityLimit)
		defer cancel()
		tabletApp := world.AddPhone(ctx, t)
		phone, tablet := world.Phone.app.Core(), tabletApp.app.Core()
		phoneId, tabletId := phone.Identity().SidecarId, tablet.Identity().SidecarId

		const path = "notes.md"
		made, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			world.Phone.app.GetEvs().CreateRepo("general", "notes", false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		repoId, err := sidecar.ParseId(made.String())
		if err != nil {
			t.Fatal(err)
		}
		readers := map[string]*userSdkPhone{"phone": world.Phone}
		if onStore {
			granted := world.Grant(ctx, t, made, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
			// the tablet asks its store for the log every few seconds until it stands, and knows no repo before
			config, err := tablet.ConfigFollower().WaitStanding(ctx)
			if err != nil {
				t.Fatalf("the tablet's configuration does not stand: %v", err)
			}
			if _, err := config.WaitFor(ctx, granted); err != nil {
				t.Fatalf("the tablet follows the notes' grant: %v", err)
			}
			readers["tablet"] = tabletApp
		}
		edits := 0
		var newest userTeam5Version
		// Dana goes on: her phone saves the note and each app that shares its store shows it as the phone's
		work := func(after string) {
			t.Helper()
			edits++
			content := fmt.Sprintf("Dana's note, edit %d, after %s", edits, after)
			newest = userTeam5Version{path: path, content: content, signer: phoneId,
				ack: writeUserTeam5Version(ctx, t, phone.EvsClient().Repo(repoId), path, content)}
			for name, reader := range readers {
				userTeam1AwaitReadable(ctx, t, reader.app.Core().EvsClient().Repo(repoId), path, newest.ack.PathVersion)
				shown := userFindRead(ctx, t, reader.app.GetEvs(), made, path, 0)
				if string(shown.Data) != content || shown.SignerSidecarId == nil || shown.SignerSidecarId.String() != phoneId.String() {
					t.Fatalf("after %s the %s shows %q", after, name, shown.Data)
				}
			}
		}
		work("the first day")

		// a chaos run takes away what holds the store: the NAS for a while, or the network of an island that needs none
		outage := func() {
			if onStore {
				world.Nas.Stop()
				world.Nas.Start(ctx, t)
				world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
				return
			}
			world.Ingress.SetOffline(userVariantPhone, true)
			work("the network went away")
			world.Ingress.SetOffline(userVariantPhone, false)
		}

		forgers := newSafeForgerCase(t, world.World, server.Id(world.NetworkId()), defaultSafeForgerSettings(), phone, tablet)
		run.passThrough(t, 0, outage)
		api := world.World.T3().Api()
		token, other := api.ClientToken(phone.Identity().ClientId), api.ClientToken(tablet.Identity().ClientId)
		for _, forger := range forgers.forgers {
			revoked := tabletId
			if !onStore {
				// an island's own log knows no other device
				revoked = phoneId
			}
			forger.fileAtStore(ctx, t, phone, "admits a device", bridge.SignedType_SIGNED_SIDECAR_ADMIT, forger.admission(world.Network.MemberId()))
			forger.fileAtStore(ctx, t, phone, "revokes a device", bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
				SidecarId: revoked.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST,
			})
			forger.publishReaderKey(ctx, t, phone, "Dana's phone")
			forger.push(ctx, t, phone, &safeForgerHeldKeys{core: phone}, repoId, newest, phone.EvsClient().Repo(repoId))
			forger.mintClientToken(ctx, t, "/sidecar/identity/"+tabletId.String(), token, other)
			work(forger.name + " tried every act")
		}
		run.passThrough(t, 1, outage)

		// nothing of hers speaks to a service without the new key exchange, and what her keys sealed for her tablet stays shut
		// to one half of its reader key; an island seals for nobody else
		if served, err := reachSafeService(ctx, t, tls.X25519, tls.CurveP256); served != 0 || !errors.Is(err, sidecar.ErrServiceTlsUnavailable) {
			t.Fatalf("a service with the older groups alone served %d requests: %v", served, err)
		}
		if served, err := reachSafeService(ctx, t, tls.X25519MLKEM768); served != 1 || err != nil {
			t.Fatalf("a service with the new group served %d requests: %v", served, err)
		}
		if onStore {
			forgers.openOldKeys(ctx, t, repoId, phone, tablet)
		}

		// a relay with every ClientKey stands in for the tablet, to the phone and to the device that holds the store
		peers := []*safeForgerPeer{{name: "Dana's phone", clientId: phone.Identity().ClientId}}
		if onStore {
			peers = append(peers, &safeForgerPeer{name: "her NAS", clientId: world.Nas.Binding.ClientId})
		}
		forgers.standBetween(ctx, t, closing, "Dana's tablet", tablet, func() {
			delete(readers, "tablet")
			closeCtx, cancel := context.WithTimeout(ctx, forgers.settings.StandInTimeout)
			defer cancel()
			if err := tabletApp.app.CloseAndWait(closeCtx); err != nil {
				t.Fatalf("switch the tablet off: %v", err)
			}
		}, peers...)
		run.passThrough(t, 2, outage)
		work("a relay stood in for the tablet")

		// nothing of it went to a service of ours
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Fatalf("a Community network's content went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api holds a log to %d", tip)
		}
		// nor do our stores hold any of it, or anything of a device of hers
		sidecarIds := []sidecar.Id{phoneId, tabletId}
		if onStore {
			sidecarIds = append(sidecarIds, world.Nas.Binding.SidecarId)
		}
		closing.keepsItsOwnStore(world.Network, sidecarIds, repoId)
		closing.finish(ctx, t)
	})
}

// Files body as core's statement in the log of core's own store, forged each way, and holds that the store refuses each
// and that the log takes none.
func (self *safeForger) fileAtStore(ctx context.Context, t testing.TB, core *sidecar.Sidecar, what string, signedType bridge.SignedType, body proto.Message) {
	t.Helper()
	config, err := core.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatalf("the device's configuration does not stand: %v", err)
	}
	log, err := core.CurrentStore().LogClient()
	if err != nil {
		t.Fatalf("the device cannot reach its network's log: %v", err)
	}
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok {
		t.Fatalf("%s is no statement of the log", signedType)
	}
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	before := proto.Clone(config.Pin()).(*bridge.AuthPin)
	signed, err := core.Sign(purpose, signedType, safeStatementBody(t, sidecar.Id(self.owner.networkId), before, self.owner.settings.StatementLife, body), nil)
	if err != nil {
		t.Fatal(err)
	}
	whole, err := proto.MarshalOptions{Deterministic: true}.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	safeForgerWouldTake(t, config, "the device "+what, whole)
	for _, mutation := range safeForgerMutations {
		bodyBytes := safeStatementBody(t, sidecar.Id(self.owner.networkId), before, self.owner.settings.StatementLife, body)
		signed, err := self.sign(core, mutation)(purpose, signedType, bodyBytes, nil)
		if err != nil {
			t.Fatalf("%s forges %s: %v", self.name, signedType, err)
		}
		wire, err := proto.MarshalOptions{Deterministic: true}.Marshal(signed)
		if err != nil {
			t.Fatal(err)
		}
		pin, err := log.PostConfigDelta(ctx, wire)
		if !safeStoreRefused(err) {
			t.Fatalf("%s %s with the other half %s: the store answered %v, %v", self.name, what, mutation, pin, err)
		}
		before = safeForgerKeptOut(t, fmt.Sprintf("%s %s with the other half %s", self.name, what, mutation), before, wire, func(after uint64) (*sidecar.ConfigProjection, error) {
			return log.ReadConfigProjection(ctx, after)
		})
	}
}

// Whether err is the store's own refusal of a statement, never a store that did not answer.
func safeStoreRefused(err error) bool {
	sequencer, answered := &sidecar.ConfigSequencerError{}, &sidecar.SidecarApiError{}
	switch {
	case errors.As(err, &sequencer):
		return sequencer.Status == http.StatusForbidden && sequencer.Code == "config_refused"
	case errors.As(err, &answered):
		return answered.Status == http.StatusForbidden && answered.Code == "config_refused"
	}
	return false
}

// The keys a device already holds, as a push of its own asks for them: a thief at the device rotates nothing.
type safeForgerHeldKeys struct {
	sidecar.GkmClient
	core *sidecar.Sidecar
}

// The newest key of the repo this device holds.
func (self *safeForgerHeldKeys) CurrentRepoKey(ctx context.Context, repoId sidecar.Id) (*sidecar.EvsRepoKey, error) {
	var newest *sidecar.EvsRepoKey
	for generation := uint64(1); ; generation++ {
		key := self.core.GkmHeldKey(repoId, generation)
		if key == nil {
			break
		}
		newest = key
	}
	if newest == nil {
		return nil, sidecar.ErrGkmKeyMissing
	}
	return newest, nil
}

// A key the device holds already, or that it holds none.
func (self *safeForgerHeldKeys) RepoKey(ctx context.Context, repoId sidecar.Id, generation uint64) (*sidecar.EvsRepoKey, error) {
	if key := self.core.GkmHeldKey(repoId, generation); key != nil {
		return key, nil
	}
	return nil, sidecar.ErrGkmKeyMissing
}

// The current key as it stands.
func (self *safeForgerHeldKeys) EnsureWritable(ctx context.Context, repoId sidecar.Id) (*sidecar.EvsRepoKey, error) {
	return self.CurrentRepoKey(ctx, repoId)
}

// Nothing here follows how a repo's log moves on.
func (self *safeForgerHeldKeys) AuthAdvanced(sidecar.GkmAuthView) {}

// body as a statement of networkId's log at a pin, alive for life.
func safeStatementBody(t testing.TB, networkId sidecar.Id, at *bridge.AuthPin, life time.Duration, body proto.Message) []byte {
	t.Helper()
	header := &bridge.StatementHeader{
		NetworkId: networkId.Bytes(), At: at, Nonce: make([]byte, 16), NotAfterMs: time.Now().Add(life).UnixMilli(),
	}
	if _, err := rand.Read(header.Nonce); err != nil {
		t.Fatal(err)
	}
	statement := proto.Clone(body)
	message := statement.ProtoReflect()
	message.Set(message.Descriptor().Fields().ByName("header"), protoreflect.ValueOfMessage(header.ProtoReflect()))
	wire, err := proto.MarshalOptions{Deterministic: true}.Marshal(statement)
	if err != nil {
		t.Fatal(err)
	}
	return wire
}
