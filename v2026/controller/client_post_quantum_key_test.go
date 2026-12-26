package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

const clientPostQuantumKeyTestKind = protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87

// A synthetic Ed25519 key: the seed is start, start+1, ... start+31.
func clientPostQuantumKeyTestEd25519Key(start byte) ed25519.PrivateKey {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = start + byte(i)
	}
	return ed25519.NewKeyFromSeed(seed)
}

// A ClientKey publication with a post-quantum key bound to clientId.
func clientPostQuantumKeyTestPublication(t testing.TB, clientId server.Id, ed25519PrivateKey ed25519.PrivateKey) *protocol.ClientKey {
	t.Helper()
	postQuantumKey, err := protocol.NewClientPostQuantumKey(clientPostQuantumKeyTestKind, [16]byte(clientId), ed25519PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	return &protocol.ClientKey{
		PublicKey:      ed25519PrivateKey.Public().(ed25519.PublicKey),
		PostQuantumKey: postQuantumKey,
	}
}

// What a publication lists, decided before any store: a key only with both of
// its binding signatures verified for this client id and this Ed25519 key.
func TestClientPostQuantumKeyPublicationDecisions(t *testing.T) {
	clientId := server.NewId()
	ed25519PrivateKey := clientPostQuantumKeyTestEd25519Key(0)
	ed25519PublicKey := ed25519PrivateKey.Public().(ed25519.PublicKey)

	none := newClientPostQuantumKeyPublication(clientId, &protocol.ClientKey{PublicKey: ed25519PublicKey})
	if none.store || none.refusal != nil || none.label != clientPostQuantumKeyLabelNone {
		t.Fatalf("an Ed25519-only publication: %+v", none)
	}

	published := clientPostQuantumKeyTestPublication(t, clientId, ed25519PrivateKey)
	listed := newClientPostQuantumKeyPublication(clientId, published)
	wantHash, err := protocol.ClientPostQuantumKeyHash(clientPostQuantumKeyTestKind, published.PostQuantumKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if !listed.store || listed.refusal != nil || listed.label != "ml-dsa-87" ||
		listed.record.Kind != clientPostQuantumKeyTestKind ||
		!bytes.Equal(listed.record.Ed25519PublicKey[:], ed25519PublicKey) ||
		listed.record.Hash != wantHash {
		t.Fatalf("a bound key is not listed as published: %+v", listed)
	}

	otherClient := clientPostQuantumKeyTestPublication(t, server.NewId(), ed25519PrivateKey)
	otherEd25519Key := clientPostQuantumKeyTestPublication(t, clientId, clientPostQuantumKeyTestEd25519Key(1))
	otherEd25519Key.PublicKey = ed25519PublicKey
	cleared := clientPostQuantumKeyTestPublication(t, clientId, ed25519PrivateKey)
	cleared.PublicKey = nil
	unknownKind := clientPostQuantumKeyTestPublication(t, clientId, ed25519PrivateKey)
	unknownKind.PostQuantumKey.Kind = protocol.ClientPostQuantumKeyKind(2)
	changedSignature := clientPostQuantumKeyTestPublication(t, clientId, ed25519PrivateKey)
	changedSignature.PostQuantumKey.PostQuantumBindingSignature[0] ^= 0x01
	for _, c := range []struct {
		name      string
		clientKey *protocol.ClientKey
		label     string
	}{
		{name: "bound to another client", clientKey: otherClient, label: "ml-dsa-87"},
		{name: "bound to another Ed25519 key", clientKey: otherEd25519Key, label: "ml-dsa-87"},
		{name: "with no Ed25519 key", clientKey: cleared, label: "ml-dsa-87"},
		{name: "of an unknown kind", clientKey: unknownKind, label: clientPostQuantumKeyLabelOther},
		{name: "with a changed signature", clientKey: changedSignature, label: "ml-dsa-87"},
	} {
		refused := newClientPostQuantumKeyPublication(clientId, c.clientKey)
		if refused.store || refused.refusal == nil || refused.label != c.label {
			t.Errorf("a key %s: %+v", c.name, refused)
		}
	}
}

// A listed key is served only with the Ed25519 key it was published with.
func TestClientPostQuantumKeyAnswerServesOnlyTheCurrentEd25519Key(t *testing.T) {
	current := bytes.Repeat([]byte{7}, 32)
	record := model.ClientPostQuantumKeyRecord{
		Ed25519PublicKey: [32]byte(current),
		Kind:             clientPostQuantumKeyTestKind,
		Hash:             [32]byte(bytes.Repeat([]byte{8}, 32)),
	}
	answer, label := clientPostQuantumKeyAnswer(record, true, current)
	if answer == nil || answer.Kind != "ml-dsa-87" || !bytes.Equal(answer.Hash, record.Hash[:]) || label != "ml-dsa-87" {
		t.Fatalf("a current key: %+v %s", answer, label)
	}
	answer.Hash[0] ^= 0x01
	if record.Hash[0] != 8 {
		t.Fatal("an answer shares the record's bytes")
	}
	for _, c := range []struct {
		name    string
		found   bool
		ed25519 []byte
		label   string
	}{
		{name: "not listed", found: false, ed25519: current, label: clientPostQuantumKeyLabelNone},
		{name: "listed with another Ed25519 key", found: true, ed25519: bytes.Repeat([]byte{9}, 32), label: clientPostQuantumKeyLookupStale},
		{name: "a client with no Ed25519 key", found: true, ed25519: nil, label: clientPostQuantumKeyLookupNoKey},
	} {
		answer, label := clientPostQuantumKeyAnswer(record, c.found, c.ed25519)
		if answer != nil || label != c.label {
			t.Errorf("%s: %+v %s", c.name, answer, label)
		}
	}
}

// Without a post-quantum key the lookup answer is byte for byte what it was.
func TestGetClientKeyResultWithoutPostQuantumKeyKeepsItsShape(t *testing.T) {
	publicKey := bytes.Repeat([]byte{7}, 32)
	encoded, err := json.Marshal(&GetClientKeyResult{PublicKey: publicKey})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := json.Marshal(&struct {
		PublicKey []byte `json:"public_key"`
	}{PublicKey: publicKey})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encoded, legacy) {
		t.Fatalf("answer changed: %s", encoded)
	}
	encoded, err = json.Marshal(&GetClientKeyResult{})
	if err != nil || string(encoded) != `{"public_key":null}` {
		t.Fatalf("answer for no key changed: %s %v", encoded, err)
	}
	encoded, err = json.Marshal(&GetClientKeyResult{
		PublicKey:      publicKey,
		PostQuantumKey: &GetClientPostQuantumKeyResult{Kind: "ml-dsa-87", Hash: bytes.Repeat([]byte{8}, 32)},
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		PublicKey      []byte         `json:"public_key"`
		PostQuantumKey map[string]any `json:"post_quantum_key"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("%s: %v", encoded, err)
	}
	if !bytes.Equal(decoded.PublicKey, publicKey) || decoded.PostQuantumKey["kind"] != "ml-dsa-87" || decoded.PostQuantumKey["hash"] != "CAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAg=" {
		t.Fatalf("answer with a post-quantum key: %s", encoded)
	}
}

// The whole path through SetClientKey and GetClientKey, without the signed
// history: list, keep the Ed25519 key when the post-quantum key is refused,
// remove when a later publication has none, and never serve a key listed with
// an earlier Ed25519 key.
func TestSetClientKeyListsAndRemovesThePostQuantumKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		SetStConfig(&StConfig{Enabled: false})
		t.Cleanup(func() { SetStConfig(nil) })
		ctx := context.Background()
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		defer clientSession.Cancel()
		clientId := server.NewId()
		ed25519PrivateKey := clientPostQuantumKeyTestEd25519Key(0)
		ed25519PublicKey := ed25519PrivateKey.Public().(ed25519.PublicKey)
		published := clientPostQuantumKeyTestPublication(t, clientId, ed25519PrivateKey)

		publications := func(label string, result string) float64 {
			return testutil.ToFloat64(clientPostQuantumKeyPublicationsCounter.WithLabelValues(label, result))
		}
		lookups := func(label string) float64 {
			return testutil.ToFloat64(clientPostQuantumKeyLookupsCounter.WithLabelValues(label))
		}
		lookup := func() *GetClientKeyResult {
			result, err := GetClientKey(&GetClientKeyArgs{ClientId: clientId}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}

		before := publications("ml-dsa-87", clientPostQuantumKeyResultStored)
		if err := SetClientKey(ctx, clientId, published); err != nil {
			t.Fatal(err)
		}
		if publications("ml-dsa-87", clientPostQuantumKeyResultStored) != before+1 {
			t.Fatal("a listed key was not counted")
		}
		wantHash, err := protocol.ClientPostQuantumKeyHash(clientPostQuantumKeyTestKind, published.PostQuantumKey.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		beforeLookups := lookups("ml-dsa-87")
		result := lookup()
		if !bytes.Equal(result.PublicKey, ed25519PublicKey) || result.PostQuantumKey == nil ||
			result.PostQuantumKey.Kind != "ml-dsa-87" || !bytes.Equal(result.PostQuantumKey.Hash, wantHash[:]) {
			t.Fatalf("lookup after a listed key: %+v", result)
		}
		if lookups("ml-dsa-87") != beforeLookups+1 {
			t.Fatal("a served key was not counted")
		}

		// a key bound to another client is refused, and the Ed25519 key is kept
		refused := clientPostQuantumKeyTestPublication(t, server.NewId(), ed25519PrivateKey)
		before = publications("ml-dsa-87", clientPostQuantumKeyResultRefused)
		if err := SetClientKey(ctx, clientId, refused); err != nil {
			t.Fatalf("a refused post-quantum key failed the publication: %v", err)
		}
		if publications("ml-dsa-87", clientPostQuantumKeyResultRefused) != before+1 {
			t.Fatal("a refused key was not counted")
		}
		if result := lookup(); !bytes.Equal(result.PublicKey, ed25519PublicKey) || result.PostQuantumKey != nil {
			t.Fatalf("lookup after a refused key: %+v", result)
		}

		// listed again, then a publication without one removes it
		if err := SetClientKey(ctx, clientId, published); err != nil {
			t.Fatal(err)
		}
		before = publications(clientPostQuantumKeyLabelNone, clientPostQuantumKeyResultRemoved)
		if err := SetClientKey(ctx, clientId, &protocol.ClientKey{PublicKey: ed25519PublicKey}); err != nil {
			t.Fatal(err)
		}
		if publications(clientPostQuantumKeyLabelNone, clientPostQuantumKeyResultRemoved) != before+1 {
			t.Fatal("a removal was not counted")
		}
		beforeLookups = lookups(clientPostQuantumKeyLabelNone)
		if result := lookup(); !bytes.Equal(result.PublicKey, ed25519PublicKey) || result.PostQuantumKey != nil {
			t.Fatalf("lookup after an Ed25519-only publication: %+v", result)
		}
		if lookups(clientPostQuantumKeyLabelNone) != beforeLookups+1 {
			t.Fatal("an Ed25519-only lookup was not counted")
		}
		before = publications(clientPostQuantumKeyLabelNone, clientPostQuantumKeyResultAbsent)
		if err := SetClientKey(ctx, clientId, &protocol.ClientKey{PublicKey: ed25519PublicKey}); err != nil {
			t.Fatal(err)
		}
		if publications(clientPostQuantumKeyLabelNone, clientPostQuantumKeyResultAbsent) != before+1 {
			t.Fatal("an Ed25519-only publication was not counted")
		}

		// a record left from an earlier Ed25519 key is never served with a later one
		if err := SetClientKey(ctx, clientId, published); err != nil {
			t.Fatal(err)
		}
		rotated := clientPostQuantumKeyTestEd25519Key(1)
		model.SetClientPublicKey(ctx, clientId, rotated.Public().(ed25519.PublicKey))
		beforeLookups = lookups(clientPostQuantumKeyLookupStale)
		if result := lookup(); !bytes.Equal(result.PublicKey, rotated.Public().(ed25519.PublicKey)) || result.PostQuantumKey != nil {
			t.Fatalf("lookup after a rotation outside the publication path: %+v", result)
		}
		if lookups(clientPostQuantumKeyLookupStale) != beforeLookups+1 {
			t.Fatal("a stale key was not counted")
		}

		// clearing the Ed25519 key removes the post-quantum key too
		if err := SetClientKey(ctx, clientId, &protocol.ClientKey{}); err != nil {
			t.Fatal(err)
		}
		beforeLookups = lookups(clientPostQuantumKeyLookupNoKey)
		if result := lookup(); result.PublicKey != nil || result.PostQuantumKey != nil {
			t.Fatalf("lookup after a clear: %+v", result)
		}
		if lookups(clientPostQuantumKeyLookupNoKey) != beforeLookups+1 {
			t.Fatal("a lookup of a client with no key was not counted")
		}
		if _, found, err := model.GetClientPostQuantumKey(ctx, clientId); err != nil || found {
			t.Fatalf("a clear left the post-quantum key: found=%t err=%v", found, err)
		}
	})
}
