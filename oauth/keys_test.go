package oauth

// The key sets (keys.go; §7.8): the chg- set of the visitors' charge grants (owner decision 812) is its own, apart
// from the other four, and its kid is the one sidecar's verifier derives from the key.

import (
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
)

// chg- is one of the prefixed sets: a kid with its prefix is the chg- set's and no other's, and every set's prefix
// differs from every other's.
func TestKeysChargeSetIsItsOwn(t *testing.T) {
	connect.AssertEqual(t, SignerKeySetCharge.KidPrefix(), "chg-")
	connect.AssertEqual(t, slices.Contains(prefixedSignerKeySets, SignerKeySetCharge), true)
	connect.AssertEqual(t, SignerKeySetOfKid("chg-abc"), SignerKeySetCharge)
	connect.AssertEqual(t, SignerKeySetOfKid("abc"), SignerKeySetMcp)
	sets := []SignerKeySet{SignerKeySetMcp, SignerKeySetAdmin, SignerKeySetService, SignerKeySetId, SignerKeySetCharge}
	for _, set := range sets {
		for _, other := range sets {
			if set == other || set == SignerKeySetMcp || other == SignerKeySetMcp {
				continue
			}
			if strings.HasPrefix(set.KidPrefix(), other.KidPrefix()) {
				t.Fatalf("the %q set's prefix starts with the %q set's", set, other)
			}
		}
	}
}

// A chg- key signs and verifies only for its own set: it is the set's signing key, and no other set's verifier or
// published keys hold it; the other sets' keys are none of the chg- set's.
func TestKeysChargeKeyServesNoOtherSet(t *testing.T) {
	keys := installTestSignerKeys(t)

	signingKey, err := SigningKeyOf(SignerKeySetCharge)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, signingKey.Kid, keys.charge.Kid)
	connect.AssertEqual(t, verificationKeyOf(SignerKeySetCharge, keys.charge.Kid), keys.charge)
	for _, set := range []SignerKeySet{SignerKeySetMcp, SignerKeySetAdmin, SignerKeySetService, SignerKeySetId} {
		if verificationKeyOf(set, keys.charge.Kid) != nil {
			t.Fatalf("the %q set verifies with the chg- key", set)
		}
		for _, jwk := range PublicJwks(set).Keys {
			if jwk.Kid == keys.charge.Kid {
				t.Fatalf("the %q set publishes the chg- key", set)
			}
		}
	}
	for _, other := range []*SignerKey{keys.mcp, keys.admin, keys.service, keys.id} {
		if verificationKeyOf(SignerKeySetCharge, other.Kid) != nil {
			t.Fatalf("the chg- set verifies with %s", other.Kid)
		}
	}
	charge := PublicJwks(SignerKeySetCharge)
	connect.AssertEqual(t, len(charge.Keys), 1)
	connect.AssertEqual(t, charge.Keys[0].Kid, keys.charge.Kid)
	if slices.ContainsFunc(Jwks().Keys, func(jwk *Jwk) bool { return jwk.Kid == keys.charge.Kid }) {
		t.Fatal("the mcp jwks publishes the chg- key")
	}
}

// A different prefix cannot turn one physical key into an independent signing key.
func TestKeysRejectChargeKeyInAnotherSet(t *testing.T) {
	keys := installTestSignerKeys(t)
	if err := validateSignerKeySets([]*SignerKey{keys.charge, keys.mcp, keys.admin, keys.service, keys.id}); err != nil {
		t.Fatal(err)
	}
	thumbprint, err := SignerPairKid(&keys.charge.RsaKey.PublicKey, keys.charge.MlDsaKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	for _, set := range []SignerKeySet{SignerKeySetMcp, SignerKeySetAdmin, SignerKeySetService, SignerKeySetId} {
		other := *keys.charge
		other.Set = set
		other.Kid = set.KidPrefix() + thumbprint
		if err := validateSignerKeySets([]*SignerKey{keys.charge, &other}); err == nil {
			t.Fatalf("the charge key also loaded in the %q set", set)
		}
	}
}

// The issuer names a chg- key as sidecar's verifier does (TlsChargeGrantKid), so the keys warpctl writes for tlsedge
// load there under the kids the issuer signs with; with no chg- key nothing of the set is signed.
func TestKeysChargeKidIsTheVerifiersKid(t *testing.T) {
	keys := installTestSignerKeys(t)
	kid, err := sidecar.TlsChargeGrantKid(chargeGrantPair(keys.charge).Public())
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, kid, keys.charge.Kid)
	verifierKeys, err := edgeChargeGrantKeys()
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, verifierKeys.KeyCount(), 1)
	connect.AssertEqual(t, verifierKeys.Issuer(), testIssuer)

	t.Cleanup(Testing_SetSignerKeys(keys.mcp, keys.admin, keys.service, keys.id))
	_, err = SigningKeyOf(SignerKeySetCharge)
	connect.AssertEqual(t, err != nil, true)
	_, err = edgeChargeGrantKeys()
	connect.AssertEqual(t, err != nil, true)
}
