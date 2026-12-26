package controller

// POST /sn/head/binding refuses a binding that would start in an epoch nobody
// meant. Keys and bindings are synthetic.

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The coordinator takes any start after the current epoch, and nothing on the
// way there looked at it: a binding signed for the chain's own epoch number got
// its calldata, never counted, and blocked every correct one. The device's key
// signs all of these, so only the start decides.
func TestSnHeadBindingRefusesAFarStartDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fixture := newSnHeadBindingFixture(t, ctx)
		networkId, clientSession := fixture.network(t, "s")
		seed := [ed25519.SeedSize]byte{0x51}
		clientPrivate := ed25519.NewKeyFromSeed(seed[:])
		clientPublic := clientPrivate.Public().(ed25519.PublicKey)
		sign := func(clientId server.Id, from uint64) *SnHeadBindingResult {
			t.Helper()
			args := &SnHeadBindingArgs{Binding: SnFleetBinding{
				ChainId:        fixture.cfg.ChainId,
				Netuid:         25,
				Coordinator:    strings.ToLower(fixture.cfg.ContractAddress.Hex()),
				FleetId:        "0x" + strings.Repeat("01", 32),
				Hotkey:         "0x" + strings.Repeat("b1", 32),
				ClientId:       clientId,
				ClientKey:      "0x" + hex.EncodeToString(clientPublic),
				Generation:     3,
				ValidFromEpoch: from,
				ValidToEpoch:   from + 11,
				CommitmentHash: "0x" + strings.Repeat("cd", 32),
			}}
			binding, err := SnFleetBindingFromJson(&args.Binding)
			if err != nil {
				t.Fatal(err)
			}
			clientSignature, err := binding.SignClient(clientPrivate)
			if err != nil {
				t.Fatal(err)
			}
			args.ClientSignature = "0x" + hex.EncodeToString(clientSignature)
			result, err := SnHeadBinding(args, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		device := func() server.Id {
			clientId := fixture.clients(networkId, 1)
			model.SetClientPublicKey(ctx, clientId, clientPublic)
			return clientId
		}
		first, renewing, mistaken := device(), device(), device()
		fixture.bind(t, renewing, 71, snTopDbEpoch-1, snTopDbEpoch+4)
		fixture.bind(t, mistaken, 72, 40_001, 40_012)
		for _, c := range []struct {
			name     string
			clientId server.Id
			from     uint64
			refused  bool
		}{
			{name: "the next epoch", clientId: first, from: snTopDbEpoch + 1},
			{name: "the chain's own epoch number", clientId: first, from: 40_001, refused: true},
			{name: "the epoch after the next", clientId: first, from: snTopDbEpoch + 2, refused: true},
			{name: "the current epoch", clientId: first, from: snTopDbEpoch, refused: true},
			{name: "another device's renewal", clientId: first, from: snTopDbEpoch + 5, refused: true},
			{name: "its own renewal", clientId: renewing, from: snTopDbEpoch + 5},
			{name: "past its own renewal", clientId: renewing, from: snTopDbEpoch + 6, refused: true},
			{name: "the next epoch, before its own far binding", clientId: mistaken, from: snTopDbEpoch + 1, refused: true},
		} {
			result := sign(c.clientId, c.from)
			if !c.refused {
				if result.Error != nil || !result.ClientSignatureValid {
					t.Errorf("%s: refused, %+v", c.name, result.Error)
				}
				continue
			}
			if result.Error == nil || result.ClientSignatureValid || result.Ready || result.Calldata != "" {
				t.Errorf("%s: accepted, %+v", c.name, result)
			}
		}
		head, err := SnHead(clientSession)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := json.Marshal(head)
		if err != nil {
			t.Fatal(err)
		}
		var starts struct {
			BindFromEpochs []uint64 `json:"bind_from_epochs"`
		}
		if err := json.Unmarshal(answer, &starts); err != nil {
			t.Fatal(err)
		}
		if want := []uint64{snTopDbEpoch + 1, snTopDbEpoch + 5}; !slices.Equal(starts.BindFromEpochs, want) {
			t.Errorf("/sn/head states the starts %v, want %v", starts.BindFromEpochs, want)
		}
	})
}

// The refusal names the epoch to sign instead and when it begins: the next one,
// or for a client with a binding the one after it. Close to the next epoch, a
// binding for the epoch after it is the only one that still arrives in time.
func TestSnFleetBindingStartRefusal(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	cfg := &StConfig{BlockSeconds: 12}
	// a day, ten hours and just less before epoch 12
	early, runway, late := uint64(7_200), uint64(3_000), uint64(2_999)
	const next = "It has to start with epoch 12, which begins around Jan 3, 2026 03:00 UTC. Sign it again with 12 as its first epoch."
	const far = "40001. Revoke it first"
	const right = "13. There is nothing more to do. To replace it, revoke it first"
	revoke := func(advice string, first int) string {
		return fmt.Sprintf("This device already has a binding, which starts with epoch %s: run provider fleet revoke with the manifest it was made with, of generation 4, and --effective_epoch=12. Then publish a manifest of a higher generation and sign this device again with %d as its first epoch.", advice, first)
	}
	version := func(from uint64, to uint64) *model.SnFleetBindingVersion {
		return &model.SnFleetBindingVersion{Generation: 4, ValidFromEpoch: from, ValidToEpoch: to}
	}
	for _, c := range []struct {
		name       string
		blocksLeft uint64
		versions   []*model.SnFleetBindingVersion
		from       uint64
		refusal    string
	}{
		{name: "far", blocksLeft: early, from: 40_001, refusal: "This binding starts with epoch 40001. " + next},
		{name: "the one after the next, in time for the next", blocksLeft: runway, from: 13, refusal: "This binding starts with epoch 13. It has to start with epoch 12, which begins around Jan 2, 2026 13:00 UTC. Sign it again with 12 as its first epoch."},
		{name: "the one after the next, too late for the next", blocksLeft: late, from: 13},
		{name: "the next, too late for it", blocksLeft: 1, from: 12},
		{name: "past a running binding", blocksLeft: early, versions: []*model.SnFleetBindingVersion{version(8, 14)}, from: 16, refusal: "This binding starts with epoch 16. It has to start with epoch 15, which begins around Jan 24, 2026 03:00 UTC. Sign it again with 15 as its first epoch."},
		{name: "after a running binding", blocksLeft: early, versions: []*model.SnFleetBindingVersion{version(8, 14)}, from: 15},
		{name: "after a renewal on record", blocksLeft: early, versions: []*model.SnFleetBindingVersion{version(15, 26), version(8, 14)}, from: 27},
		{name: "between a binding and its renewal", blocksLeft: early, versions: []*model.SnFleetBindingVersion{version(15, 26), version(8, 14)}, from: 15, refusal: "This binding starts with epoch 15. It has to start with epoch 27, which begins around Apr 18, 2026 03:00 UTC. Sign it again with 27 as its first epoch."},
		{name: "after a far binding", blocksLeft: early, versions: []*model.SnFleetBindingVersion{version(40_001, 40_012)}, from: 40_013, refusal: revoke(far, 12)},
		{name: "the next, before a far binding", blocksLeft: early, versions: []*model.SnFleetBindingVersion{version(40_001, 40_012)}, from: 12, refusal: revoke(far, 12)},
		{name: "between a running binding and a far one", blocksLeft: early, versions: []*model.SnFleetBindingVersion{version(8, 14), version(40_001, 40_012)}, from: 15, refusal: revoke(far, 15)},
		{name: "the next, with a binding made close to it", blocksLeft: late, versions: []*model.SnFleetBindingVersion{version(13, 24)}, from: 12, refusal: revoke(right, 12)},
		{name: "a binding made close to the next, once more", blocksLeft: late, versions: []*model.SnFleetBindingVersion{version(13, 24)}, from: 13, refusal: revoke(right, 12)},
		{name: "the next, before a far binding that was cleaned up", blocksLeft: early, versions: []*model.SnFleetBindingVersion{{ValidFromEpoch: 40_001, ValidToEpoch: 40_012, Cleaned: true, CleanedAtEpoch: 11}}, from: 12},
		{name: "after a far binding that was revoked", blocksLeft: early, versions: []*model.SnFleetBindingVersion{version(40_001, 11)}, from: 12},
		{name: "after a binding that ended", blocksLeft: early, versions: []*model.SnFleetBindingVersion{version(2, 8)}, from: 9, refusal: "This binding starts with epoch 9. " + next},
		{name: "after a binding that was cleaned up", blocksLeft: early, versions: []*model.SnFleetBindingVersion{{ValidFromEpoch: 8, ValidToEpoch: 19, Cleaned: true, CleanedAtEpoch: 10}}, from: 20, refusal: "This binding starts with epoch 20. " + next},
	} {
		state := &StEpochState{Epoch: 11, EpochStartBlock: 100_000, TEpochBlocks: 50_400, HeadBlock: 150_400 - c.blocksLeft}
		if refusal := snFleetBindingStartRefusal(cfg, state, c.versions, c.from, now); refusal != c.refusal {
			t.Errorf("%s: %q, want %q", c.name, refusal, c.refusal)
		}
	}
	if refusal := snFleetBindingStartRefusal(cfg, nil, nil, 40_001, now); refusal != "" {
		t.Errorf("the current epoch isn't known: %q", refusal)
	}
}
