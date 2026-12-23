package startifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/urfoundation/sn/v2026/protocol"
)

// Registration v2 golden vectors, produced by the canonical implementation
// (sn protocol TestClientKeyRegistrationV2GoldenVector) with the golden signer
// 0xf2fdd092e615e638930d31467ededb0fd15696b0: generation 3 is the v1 -> v2
// step after the v1 generation 2, generation 4 a v2 rotation, and N1 a client
// first registered under v2. connect's reproduction pins the same bytes.
const (
	clientKeyV2GoldenSignerHex = "4c0883a69102937d6231471b5dbb6204fe512961708279a2b0a19a7c0f6e1d9c"
	clientKeyV2GoldenV1G2      = `{"schema":"urnetwork-operator-client-key-registration-v1","domain":{"chain_id":945,"genesis_hash":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32],"netuid":521,"coordinator":"0x00112233445566778899aabbccddeeff00112233","settlement_vault":"0x445566778899aabbccddeeff0011223344556677","deployment_id_hash":[2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33],"policy_hash":[3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34],"no_id":7},"client_id":[16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31],"network_id":[32,33,34,35,36,37,38,39,40,41,42,43,44,45,46,47],"generation":2,"present":true,"public_key":[96,97,98,99,100,101,102,103,104,105,106,107,108,109,110,111,112,113,114,115,116,117,118,119,120,121,122,123,124,125,126,127],"previous_hash":[3,83,91,248,27,22,106,89,243,149,106,33,187,232,160,200,58,175,114,154,91,93,246,219,60,31,148,107,232,199,143,201],"effective_boundary":{"epoch":4,"block":1002,"hash":[64,65,66,67,68,69,70,71,72,73,74,75,76,77,78,79,80,81,82,83,84,85,86,87,88,89,90,91,92,93,94,95]},"signer":"0xf2fdd092e615e638930d31467ededb0fd15696b0","signature":[70,195,152,151,59,23,87,127,80,129,47,132,53,110,42,47,62,0,128,236,23,108,63,106,68,238,143,99,68,194,98,70,114,218,44,167,75,188,88,98,148,98,88,77,116,165,57,11,77,20,87,69,204,87,77,105,116,205,224,239,236,104,52,88,0]}`
	clientKeyV2GoldenG3        = `{"schema":"urnetwork-client-key-registration-v2","domain":{"chain_id":945,"genesis_hash":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32],"netuid":521,"coordinator":"0x00112233445566778899aabbccddeeff00112233","settlement_vault":"0x445566778899aabbccddeeff0011223344556677","deployment_id_hash":[2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33],"policy_hash":[3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34],"no_id":7},"client_id":[16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31],"generation":3,"present":true,"public_key":[96,97,98,99,100,101,102,103,104,105,106,107,108,109,110,111,112,113,114,115,116,117,118,119,120,121,122,123,124,125,126,127],"previous_hash":[67,145,233,39,131,4,186,176,131,112,36,210,184,215,103,172,251,227,46,175,230,194,233,43,73,131,248,200,124,172,216,125],"effective_boundary":{"epoch":4,"block":1003,"hash":[64,65,66,67,68,69,70,71,72,73,74,75,76,77,78,79,80,81,82,83,84,85,86,87,88,89,90,91,92,93,94,95]},"signer":"0xf2fdd092e615e638930d31467ededb0fd15696b0","signature":[158,129,147,22,77,94,222,233,142,197,251,3,66,209,128,194,54,192,237,88,158,38,136,48,148,178,78,119,178,11,249,186,60,224,45,42,86,188,20,72,187,23,37,89,191,217,141,174,142,93,179,19,236,112,100,83,235,236,156,73,19,88,138,113,0]}`
	clientKeyV2GoldenG4        = `{"schema":"urnetwork-client-key-registration-v2","domain":{"chain_id":945,"genesis_hash":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32],"netuid":521,"coordinator":"0x00112233445566778899aabbccddeeff00112233","settlement_vault":"0x445566778899aabbccddeeff0011223344556677","deployment_id_hash":[2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33],"policy_hash":[3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34],"no_id":7},"client_id":[16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31],"generation":4,"present":true,"public_key":[128,129,130,131,132,133,134,135,136,137,138,139,140,141,142,143,144,145,146,147,148,149,150,151,152,153,154,155,156,157,158,159],"previous_hash":[11,117,143,111,211,198,193,199,125,109,255,145,55,67,207,8,168,76,216,161,52,28,140,15,174,122,161,85,183,24,4,87],"effective_boundary":{"epoch":5,"block":1004,"hash":[64,65,66,67,68,69,70,71,72,73,74,75,76,77,78,79,80,81,82,83,84,85,86,87,88,89,90,91,92,93,94,95]},"signer":"0xf2fdd092e615e638930d31467ededb0fd15696b0","signature":[184,36,22,232,9,163,135,51,70,195,17,114,250,82,54,153,250,17,36,148,48,64,144,253,97,172,13,54,220,58,70,96,67,89,13,188,133,227,103,34,101,4,203,202,164,152,170,240,47,24,217,0,211,78,210,145,201,71,73,180,81,10,20,58,0]}`
	clientKeyV2GoldenN1        = `{"schema":"urnetwork-client-key-registration-v2","domain":{"chain_id":945,"genesis_hash":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32],"netuid":521,"coordinator":"0x00112233445566778899aabbccddeeff00112233","settlement_vault":"0x445566778899aabbccddeeff0011223344556677","deployment_id_hash":[2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33],"policy_hash":[3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33,34],"no_id":7},"client_id":[48,49,50,51,52,53,54,55,56,57,58,59,60,61,62,63],"generation":1,"present":true,"public_key":[160,161,162,163,164,165,166,167,168,169,170,171,172,173,174,175,176,177,178,179,180,181,182,183,184,185,186,187,188,189,190,191],"previous_hash":[0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0],"effective_boundary":{"epoch":5,"block":1004,"hash":[64,65,66,67,68,69,70,71,72,73,74,75,76,77,78,79,80,81,82,83,84,85,86,87,88,89,90,91,92,93,94,95]},"signer":"0xf2fdd092e615e638930d31467ededb0fd15696b0","signature":[234,55,103,141,144,57,168,209,242,207,31,241,46,173,76,172,12,195,233,143,159,70,148,151,62,186,178,163,213,27,64,80,26,114,13,73,101,246,24,219,152,112,36,11,180,71,54,46,61,246,58,254,233,197,211,217,164,157,247,76,116,44,62,254,0]}`
	clientKeyV2GoldenG3Digest  = "0d8df4efdcfe9d0faa5d7199d23d50505150b59312dc18dd6baba3fc0d33c60a"
	clientKeyV2GoldenG3Content = "0b758f6fd3c6c1c77d6dff913743cf08a84cd8a1341c8c0fae7aa155b7180457"
	clientKeyV2GoldenG4Content = "f0dfee7cb89c130b7b4662ebae8d801e5455117e44362b68fadae903f48bec69"
	clientKeyV2GoldenN1Content = "e9886ddbfc64f51a87425b1f0fe22eb558af747e710b349e813d7c8a4b4e3a76"
)

// The reproduction signs the golden fields to the golden bytes, digest and
// content hash, reads every golden vector back exactly, and links them.
func TestClientKeyRegistrationV2GoldenVectors(t *testing.T) {
	key, err := crypto.HexToECDSA(clientKeyV2GoldenSignerHex)
	if err != nil {
		t.Fatal(err)
	}
	v1, err := DecodeClientKeyRegistration([]byte(clientKeyV2GoldenV1G2))
	if err != nil || v1.IsV2() {
		t.Fatalf("decode the golden v1 generation: %v", err)
	}
	step := ClientKeyRegistration{Domain: v1.Domain, ClientID: v1.ClientID, Generation: 3, Present: true, PublicKey: v1.PublicKey, EffectiveBoundary: protocol.ClientKeyEffectiveBoundary{Epoch: 4, Block: 1003, Hash: v1.EffectiveBoundary.Hash}}
	step.PreviousHash, err = v1.ContentHash()
	if err != nil {
		t.Fatal(err)
	}
	if err := SignClientKeyRegistrationV2(&step, key); err != nil {
		t.Fatal(err)
	}
	encoded, err := step.Bytes()
	if err != nil || string(encoded) != clientKeyV2GoldenG3 {
		t.Fatalf("signing the golden fields differs: %v\n got %s\nwant %s", err, encoded, clientKeyV2GoldenG3)
	}
	digest, err := step.Digest()
	if err != nil || hex.EncodeToString(digest[:]) != clientKeyV2GoldenG3Digest {
		t.Fatalf("signing digest %x: %v", digest, err)
	}
	var prior *ClientKeyRegistration = &v1
	for _, golden := range []struct{ encoded, content string }{{clientKeyV2GoldenG3, clientKeyV2GoldenG3Content}, {clientKeyV2GoldenG4, clientKeyV2GoldenG4Content}} {
		registration, err := DecodeClientKeyRegistration([]byte(golden.encoded))
		if err != nil || !registration.IsV2() || registration.EvidenceKind() != ClientKeyRegistrationV2EvidenceKind {
			t.Fatalf("decode a golden v2 generation: %v", err)
		}
		hash, err := registration.ContentHash()
		if err != nil || hex.EncodeToString(hash[:]) != golden.content || sha256.Sum256([]byte(golden.encoded)) != hash {
			t.Fatalf("content hash %x: %v", hash, err)
		}
		if err := registration.Follows(prior); err != nil {
			t.Fatalf("golden generation %d does not follow: %v", registration.Generation, err)
		}
		owned := registration
		prior = &owned
	}
	n1, err := DecodeClientKeyRegistration([]byte(clientKeyV2GoldenN1))
	if err != nil || n1.Generation != 1 || n1.StartsServedHistory() != nil {
		t.Fatalf("a client first registered under v2: %v", err)
	}
	if hash, err := n1.ContentHash(); err != nil || hex.EncodeToString(hash[:]) != clientKeyV2GoldenN1Content {
		t.Fatalf("v2 generation one content hash %x: %v", hash, err)
	}
	// sn's v1 decoder, which the v1 payout artifacts use, refuses v2 bytes
	if _, err := protocol.DecodeClientKeyRegistration([]byte(clientKeyV2GoldenG3)); err == nil {
		t.Fatal("sn's v1 decoder read a v2 registration")
	}
}

// The v2 bytes name no network, and nothing that names one decodes as v2.
func TestClientKeyRegistrationV2NamesNoNetwork(t *testing.T) {
	if strings.Contains(clientKeyV2GoldenG3, "network_id") {
		t.Fatal("a v2 registration names a network")
	}
	withNetwork := strings.Replace(clientKeyV2GoldenG3, `"generation":`, `"network_id":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16],"generation":`, 1)
	if _, err := DecodeClientKeyRegistration([]byte(withNetwork)); err == nil {
		t.Fatal("a v2 registration with a network decoded")
	}
	registration, err := DecodeClientKeyRegistration([]byte(clientKeyV2GoldenG3))
	if err != nil {
		t.Fatal(err)
	}
	registration.NetworkID = [16]byte{1}
	if _, err := registration.Digest(); err == nil {
		t.Fatal("a v2 registration naming a network has a digest")
	}
	if _, err := registration.MarshalJSON(); err == nil {
		t.Fatal("a v2 registration naming a network has an encoding")
	}
	for _, encoded := range []string{clientKeyV2GoldenG3 + " ", strings.Replace(clientKeyV2GoldenG3, ClientKeyRegistrationV2Schema, protocol.ClientKeyRegistrationSchema, 1), `{"schema":"urnetwork-client-key-registration-v3"}`} {
		if decoded, err := DecodeClientKeyRegistration([]byte(encoded)); err == nil || decoded != (ClientKeyRegistration{}) {
			t.Fatalf("%.60q decoded", encoded)
		}
	}
}

// The step re-states its v1 head; v2 then changes values; nothing returns to
// v1; a v1 history is never served past its first generation.
func TestClientKeyRegistrationV2SuccessorRules(t *testing.T) {
	key, err := crypto.HexToECDSA(clientKeyV2GoldenSignerHex)
	if err != nil {
		t.Fatal(err)
	}
	v1, err := DecodeClientKeyRegistration([]byte(clientKeyV2GoldenV1G2))
	if err != nil {
		t.Fatal(err)
	}
	if err := v1.StartsServedHistory(); err == nil {
		t.Fatal("a v1 history was served from generation 2")
	}
	g3, err := DecodeClientKeyRegistration([]byte(clientKeyV2GoldenG3))
	if err != nil || g3.StartsServedHistory() != nil {
		t.Fatalf("the step starts a served history: %v", err)
	}
	changed := g3
	changed.PublicKey[0] ^= 1
	if err := SignClientKeyRegistrationV2(&changed, key); err != nil {
		t.Fatal(err)
	}
	if err := changed.Follows(&v1); err == nil {
		t.Fatal("a step that changes the key followed its v1 head")
	}
	repeated := g3
	repeated.Generation = 4
	repeated.PreviousHash, err = g3.ContentHash()
	if err != nil {
		t.Fatal(err)
	}
	if err := SignClientKeyRegistrationV2(&repeated, key); err != nil {
		t.Fatal(err)
	}
	if err := repeated.Follows(&g3); err == nil {
		t.Fatal("a v2 generation repeated its predecessor's key")
	}
	back := protocol.ClientKeyRegistration(v1)
	back.Generation, back.PublicKey = 4, [32]byte{0x66}
	back.PreviousHash, err = g3.ContentHash()
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.SignClientKeyRegistration(&back, key); err != nil {
		t.Fatal(err)
	}
	if err := ClientKeyRegistrationOfV1(back).Follows(&g3); err == nil {
		t.Fatal("a history returned from v2 to v1")
	}
}

// A v2 registration's wrapper has the v2 kind, prepares for publication, and
// carries its exact bytes; a v1 payload under the v2 kind does not prepare.
func TestClientKeyRegistrationV2EvidenceWrapper(t *testing.T) {
	artifactKey, err := crypto.HexToECDSA(strings.Repeat("13", 32))
	if err != nil {
		t.Fatal(err)
	}
	g3, err := DecodeClientKeyRegistration([]byte(clientKeyV2GoldenG3))
	if err != nil {
		t.Fatal(err)
	}
	// a wrapper names its deployment, which the golden domain hashes as
	// bytes 2..33, so the test reseals the step under a deployment of its own
	key, err := crypto.HexToECDSA(clientKeyV2GoldenSignerHex)
	if err != nil {
		t.Fatal(err)
	}
	deployment := "client-key-v2-evidence-test"
	g3.Domain.DeploymentIDHash = sha256.Sum256([]byte(deployment))
	g3.Generation, g3.PreviousHash = 1, [32]byte{}
	if err := SignClientKeyRegistrationV2(&g3, key); err != nil {
		t.Fatal(err)
	}
	encoded, contentHash, err := SealClientKeyHistoryRegistrationEvidence(deployment, g3, artifactKey, time.Unix(1700000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareClientKeyEvidence(encoded, contentHash)
	if err != nil || prepared.ContentHash() != contentHash {
		t.Fatalf("a v2 wrapper does not prepare: %v", err)
	}
	payload, err := g3.Bytes()
	if err != nil || !bytes.Contains(encoded, payload) || !bytes.Contains(encoded, []byte(`"kind":"`+ClientKeyRegistrationV2EvidenceKind+`"`)) {
		t.Fatalf("the wrapper does not carry the v2 kind and bytes: %v", err)
	}
	v1 := protocol.ClientKeyRegistration(g3)
	v1.Schema, v1.NetworkID = protocol.ClientKeyRegistrationSchema, [16]byte{7}
	if err := protocol.SignClientKeyRegistration(&v1, key); err != nil {
		t.Fatal(err)
	}
	v1Bytes, err := v1.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	mislabeled, mislabeledHash, err := sealClientKeyEvidence(deployment, v1.Domain, ClientKeyRegistrationV2EvidenceKind, v1Bytes, artifactKey, time.Unix(1700000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareClientKeyEvidence(mislabeled, mislabeledHash); err == nil {
		t.Fatal("a v1 payload under the v2 kind prepared")
	}
	// stored by content key only, like the v1 kind
	if EvidenceHistoryIndexed(ClientKeyRegistrationV2EvidenceKind) {
		t.Fatal("the v2 registration kind is history indexed")
	}
}
