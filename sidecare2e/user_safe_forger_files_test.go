//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SAFE-3's files under the forgers (FS-150). Whoever sits on gkm keeps every delivery of a repo's keys it ever served, so
// a forger with one half of each reader key tries them all: the X25519 half for the one, the ML-KEM-768 half for the
// other. The seeds come from the privacy harness's record of what each device held.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha3"
	"encoding/hex"
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
)

// An X25519 private key that claims another public key, as a thief without a device's half offers its own.
type safeForgerX25519 struct {
	*ecdh.PrivateKey
	claims *ecdh.PublicKey
}

// The key it claims, not the one it holds.
func (self *safeForgerX25519) PublicKey() *ecdh.PublicKey {
	return self.claims
}

// An ML-KEM-768 private key that claims another public key.
type safeForgerMlKem struct {
	*mlkem.DecapsulationKey768
	claims *mlkem.EncapsulationKey768
}

// The key it claims, not the one it holds.
func (self *safeForgerMlKem) Encapsulator() crypto.Encapsulator {
	return self.claims
}

// The two halves of a reader key.
type safeReaderKeyHalves struct {
	mlKem  *mlkem.DecapsulationKey768
	x25519 *ecdh.PrivateKey
}

// The halves X-Wing derives from a 32-byte seed.
func newSafeReaderKeyHalves(t testing.TB, seed []byte) *safeReaderKeyHalves {
	t.Helper()
	expand := sha3.NewSHAKE256()
	expand.Write(seed)
	mlKemSeed, x25519Seed := make([]byte, mlkem.SeedSize), make([]byte, 32)
	expand.Read(mlKemSeed)
	expand.Read(x25519Seed)
	mlKem, err := mlkem.NewDecapsulationKey768(mlKemSeed)
	if err != nil {
		t.Fatal(err)
	}
	x25519, err := ecdh.X25519().NewPrivateKey(x25519Seed)
	if err != nil {
		t.Fatal(err)
	}
	return &safeReaderKeyHalves{mlKem: mlKem, x25519: x25519}
}

// The device's key as one who holds the halves named true has it, each other half one of the thief's own under the
// device's public half.
func (self *safeReaderKeyHalves) key(t testing.TB, mlKem bool, x25519 bool) hpke.PrivateKey {
	t.Helper()
	ownMlKem, ownX25519 := self.mlKem, self.x25519
	var err error
	if !mlKem {
		if ownMlKem, err = mlkem.GenerateKey768(); err != nil {
			t.Fatal(err)
		}
	}
	if !x25519 {
		if ownX25519, err = ecdh.X25519().GenerateKey(rand.Reader); err != nil {
			t.Fatal(err)
		}
	}
	key, err := hpke.NewHybridPrivateKey(&safeForgerMlKem{DecapsulationKey768: ownMlKem, claims: self.mlKem.EncapsulationKey()},
		&safeForgerX25519{PrivateKey: ownX25519, claims: self.x25519.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// The seed of each reader key a device of this process held, by its public key's SHA-256.
func (self *safeForgerCase) readerSeeds(t testing.TB) map[[sha256.Size]byte][]byte {
	t.Helper()
	seeds := map[[sha256.Size]byte][]byte{}
	held := self.world.T3().Net().HeldSecrets()
	for _, actor := range held.Actors() {
		for _, seed := range held.Secrets(actor, "reader_private_key") {
			key, err := hpke.MLKEM768X25519().NewPrivateKey(seed)
			if err != nil {
				t.Fatalf("a reader key's seed: %v", err)
			}
			seeds[sha256.Sum256(key.PublicKey().Bytes())] = seed
		}
	}
	return seeds
}

// Takes every delivery of repoId's keys, the first generation's to the newest's, that the gkm of each reader's store holds
// for it, and holds that neither half of the reader's key opens one, while both do. owner knows every generation.
func (self *safeForgerCase) openOldKeys(ctx context.Context, t testing.TB, repoId sidecar.Id, owner *sidecar.Sidecar, readers ...*sidecar.Sidecar) {
	t.Helper()
	seeds := self.readerSeeds(t)
	config := owner.ConfigFollower().Client()
	readScope := []sidecar.GkmRepoScope{{RepoId: repoId, Role: sidecar.GkmScopeRoleRead}}
	ownerApi := safeForgerKeysApi(t, owner, nil)
	ownerApi.SetRepoScopes(readScope)
	var newest uint64
	delivered := map[uint64]int{}
	for generationNumber := uint64(1); ; generationNumber++ {
		key := owner.GkmHeldKey(repoId, generationNumber)
		if key == nil {
			break
		}
		newest = generationNumber
		reply, err := ownerApi.Generations(ctx, repoId, key.GroupId(), generationNumber-1)
		if err != nil || len(reply.GetGenerations()) == 0 {
			t.Fatalf("gkm serves %d generations from %d on: %v", len(reply.GetGenerations()), generationNumber, err)
		}
		encoded, err := proto.Marshal(reply.GetGenerations()[0])
		if err != nil {
			t.Fatal(err)
		}
		// a signer may have left since, and then the state it signed at names its key, or, once the log's bases have
		// left that state behind, the oldest rows the owner keeps of it, as a reader of an old statement takes it
		signedAt, err := config.State().At(key.Auth())
		retained := err == nil
		if !retained && !errors.Is(err, sidecar.ErrGkmAuthNotRetained) {
			t.Fatal(err)
		}
		identityKey := func(signerId sidecar.Id) ([]byte, error) {
			var publicKey []byte
			var err error
			if retained {
				publicKey, err = sidecar.GkmIdentityKeys(signedAt)(signerId)
			} else {
				publicKey, err = sidecar.EvsUnjudgedSignerKey(config.State(), signerId, key.Auth())
			}
			if err == nil {
				return publicKey, nil
			}
			// a holder who joined later may have delivered it
			return sidecar.GkmIdentityKeys(config.State())(signerId)
		}
		generation, err := sidecar.ParseGenRotate(encoded, key.GroupId(), generationNumber, identityKey)
		if err != nil {
			t.Fatalf("generation %d: %v", generationNumber, err)
		}
		for _, reader := range readers {
			readerId := reader.Identity().SidecarId
			readerApi := safeForgerKeysApi(t, reader, nil)
			readerApi.SetRepoScopes(readScope)
			wraps, err := readerApi.Wraps(ctx, repoId, key.GroupId(), generationNumber,
				&sidecar.GkmWrapsQuery{Recipient: "s:" + hex.EncodeToString(readerId.Bytes())})
			if err != nil {
				t.Fatalf("generation %d's deliveries to %s: %v", generationNumber, readerId, err)
			}
			for _, signed := range wraps.GetWraps() {
				delivery, err := sidecar.ParseGkmDelivery(signed, sidecar.GkmWrapTypeReader, identityKey)
				if err != nil {
					t.Fatalf("generation %d's delivery to %s: %v", generationNumber, readerId, err)
				}
				seed := seeds[[sha256.Size]byte(delivery.Body.GetRecipientKeySha256())]
				if seed == nil {
					t.Fatalf("generation %d went to a reader key of %s that no device held", generationNumber, readerId)
				}
				halves := newSafeReaderKeyHalves(t, seed)
				open := func(mlKem bool, x25519 bool) (*sidecar.EvsRepoKey, error) {
					return sidecar.OpenGkmDelivery(delivery, generation, readerId.Bytes(), halves.key(t, mlKem, x25519))
				}
				for _, half := range []struct {
					name   string
					mlKem  bool
					x25519 bool
				}{{"the X25519 half", false, true}, {"the ML-KEM-768 half", true, false}} {
					if opened, err := open(half.mlKem, half.x25519); opened != nil || !errors.Is(err, sidecar.ErrGkmAuthentication) {
						t.Fatalf("%s of a reader key of %s's opens generation %d: %v", half.name, readerId, generationNumber, err)
					}
				}
				if opened, err := open(true, true); err != nil || !bytes.Equal(opened.Commitment(), key.Commitment()) {
					t.Fatalf("both halves of a reader key of %s's do not open generation %d: %v", readerId, generationNumber, err)
				}
				delivered[generationNumber]++
			}
		}
	}
	if newest == 0 || delivered[1] == 0 || delivered[newest] == 0 {
		t.Fatalf("of %d generations gkm delivered %v", newest, delivered)
	}
}
