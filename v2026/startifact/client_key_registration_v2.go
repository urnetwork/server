// Registration v2 (owner decisions 52 and 53, 2026-12-12): client-key
// registrations with no account field. A v1 registration names the client's
// network_id, and GET /key/<client_id>/history serves it without sign-in, so
// anyone holding device ids could join devices to accounts. A v2 registration
// is the v1 record without network_id: no commitment and no label. The server
// keeps "a device never changes account" in st_client_key_head.network_id.
//
// A history moves to v2 once: the first v2 generation re-states the v1 head
// (the same presence and key) and links that head's content hash; v2
// generations then follow as v1 ones did, and nothing returns to v1. From the
// step on, the server serves a client's v2 generations only.
//
// The canonical definition is sn protocol.ClientKeyRegistrationV2. It is
// reproduced here so the server's v2 writer can land, off, before the sn
// release that validators run; TestClientKeyRegistrationV2GoldenVectors pins
// this reproduction to the canonical bytes, and if it fails this file is wrong.
// Once the source lock pins an sn main with the type, the server can use sn's.
package startifact

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/urfoundation/sn/v2026/protocol"
)

const (
	ClientKeyRegistrationV2Schema = "urnetwork-client-key-registration-v2"
	// the wrapper kind of a v2 registration: a v1 reader refuses it by kind
	ClientKeyRegistrationV2EvidenceKind = "client-key-registration-v2"
)

// One generation of a client's key history as the server keeps it, v1 or v2
// by Schema. The fields are sn's v1 registration's; a v2 registration names
// no network, so its NetworkID is zero and absent from its bytes.
type ClientKeyRegistration protocol.ClientKeyRegistration

// A v1 registration as a history generation.
func ClientKeyRegistrationOfV1(registration protocol.ClientKeyRegistration) ClientKeyRegistration {
	return ClientKeyRegistration(registration)
}

func (self ClientKeyRegistration) IsV2() bool {
	return self.Schema == ClientKeyRegistrationV2Schema
}

// The kind of the evidence wrapper that carries this registration.
func (self ClientKeyRegistration) EvidenceKind() string {
	if self.IsV2() {
		return ClientKeyRegistrationV2EvidenceKind
	}
	return ClientKeyRegistrationEvidenceKind
}

// The v2 wire: the v1 fields in the v1 order without network_id.
type clientKeyRegistrationV2Wire struct {
	Schema            string                              `json:"schema"`
	Domain            protocol.ClientKeyHistoryDomain     `json:"domain"`
	ClientID          [16]byte                            `json:"client_id"`
	Generation        uint64                              `json:"generation"`
	Present           bool                                `json:"present"`
	PublicKey         [32]byte                            `json:"public_key"`
	PreviousHash      [32]byte                            `json:"previous_hash"`
	EffectiveBoundary protocol.ClientKeyEffectiveBoundary `json:"effective_boundary"`
	Signer            common.Address                      `json:"signer"`
	Signature         [65]byte                            `json:"signature"`
}

func (self clientKeyRegistrationV2Wire) registration() ClientKeyRegistration {
	return ClientKeyRegistration{Schema: self.Schema, Domain: self.Domain, ClientID: self.ClientID, Generation: self.Generation, Present: self.Present, PublicKey: self.PublicKey, PreviousHash: self.PreviousHash, EffectiveBoundary: self.EffectiveBoundary, Signer: self.Signer, Signature: self.Signature}
}

// The canonical encoding of the registration's schema, signed or not. Bytes
// is the checked form.
func (self ClientKeyRegistration) MarshalJSON() ([]byte, error) {
	if !self.IsV2() {
		return json.Marshal(protocol.ClientKeyRegistration(self))
	}
	if self.NetworkID != ([16]byte{}) {
		return nil, errors.New("client-key v2 registration names a network")
	}
	return json.Marshal(clientKeyRegistrationV2Wire{Schema: self.Schema, Domain: self.Domain, ClientID: self.ClientID, Generation: self.Generation, Present: self.Present, PublicKey: self.PublicKey, PreviousHash: self.PreviousHash, EffectiveBoundary: self.EffectiveBoundary, Signer: self.Signer, Signature: self.Signature})
}

// sn's fixed-width domain and boundary signing payloads
// (protocol.ClientKeyHistoryDomain.payload, ClientKeyEffectiveBoundary.payload).
func clientKeyDomainPayload(domain protocol.ClientKeyHistoryDomain) []byte {
	data := binary.BigEndian.AppendUint64(nil, domain.ChainID)
	data = append(data, domain.GenesisHash[:]...)
	data = binary.BigEndian.AppendUint16(data, domain.Netuid)
	data = append(data, domain.Coordinator[:]...)
	data = append(data, domain.SettlementVault[:]...)
	data = append(data, domain.DeploymentIDHash[:]...)
	data = append(data, domain.PolicyHash[:]...)
	return binary.BigEndian.AppendUint64(data, domain.NoID)
}

func clientKeyBoundaryPayload(boundary protocol.ClientKeyEffectiveBoundary) []byte {
	data := binary.BigEndian.AppendUint64(nil, boundary.Epoch)
	data = binary.BigEndian.AppendUint64(data, boundary.Block)
	return append(data, boundary.Hash[:]...)
}

// What the operator signs: sn's digest for v1, and for v2 the v1 layout
// without the network id under the v2 schema tag.
func (self ClientKeyRegistration) Digest() ([32]byte, error) {
	if !self.IsV2() {
		return protocol.ClientKeyRegistration(self).Digest()
	}
	if err := errors.Join(self.Domain.Validate(), self.EffectiveBoundary.Validate()); err != nil {
		return [32]byte{}, err
	}
	if self.ClientID == ([16]byte{}) || self.NetworkID != ([16]byte{}) || self.Generation == 0 || self.Signer == (common.Address{}) || self.Present == (self.PublicKey == ([32]byte{})) || (self.Generation == 1) != (self.PreviousHash == ([32]byte{})) {
		return [32]byte{}, errors.New("client-key v2 registration identity, generation or key is invalid")
	}
	data := append([]byte(ClientKeyRegistrationV2Schema), 0)
	data = append(data, clientKeyDomainPayload(self.Domain)...)
	data = append(data, self.ClientID[:]...)
	data = binary.BigEndian.AppendUint64(data, self.Generation)
	if self.Present {
		data = append(data, 1)
	} else {
		data = append(data, 0)
	}
	data = append(data, self.PublicKey[:]...)
	data = append(data, self.PreviousHash[:]...)
	data = append(data, clientKeyBoundaryPayload(self.EffectiveBoundary)...)
	data = append(data, self.Signer[:]...)
	return sha256.Sum256(data), nil
}

// Signs the registration as v2 with the operator's root key, which the
// caller has already checked is a well-formed local owner. Failure leaves the
// input intact.
func SignClientKeyRegistrationV2(registration *ClientKeyRegistration, key *ecdsa.PrivateKey) error {
	if registration == nil || key == nil || key.D == nil {
		return errors.New("client-key v2 registration signing owner is unavailable")
	}
	owned := *registration
	owned.Schema, owned.NetworkID, owned.Signer = ClientKeyRegistrationV2Schema, [16]byte{}, crypto.PubkeyToAddress(key.PublicKey)
	digest, err := owned.Digest()
	if err != nil {
		return err
	}
	signature, err := crypto.Sign(digest[:], key)
	if err != nil {
		return err
	}
	copy(owned.Signature[:], signature)
	*registration = owned
	return nil
}

// A canonical low-s signature that recovers to the stated signer, as sn
// checks it. Not an onchain authority verdict.
func (self ClientKeyRegistration) VerifySignature() error {
	if !self.IsV2() {
		return protocol.ClientKeyRegistration(self).VerifySignature()
	}
	digest, err := self.Digest()
	if err != nil {
		return err
	}
	if !crypto.ValidateSignatureValues(self.Signature[64], new(big.Int).SetBytes(self.Signature[:32]), new(big.Int).SetBytes(self.Signature[32:64]), true) {
		return errors.New("client-key statement signature is not canonical")
	}
	publicKey, err := crypto.SigToPub(digest[:], self.Signature[:])
	if err != nil || crypto.PubkeyToAddress(*publicKey) != self.Signer {
		return errors.Join(errors.New("client-key statement operator signature differs"), err)
	}
	return nil
}

// The complete canonical signed bytes, which content custody covers.
func (self ClientKeyRegistration) Bytes() ([]byte, error) {
	if err := self.VerifySignature(); err != nil {
		return nil, err
	}
	return self.MarshalJSON()
}

// The byte identity a successor links to, never the signing digest.
func (self ClientKeyRegistration) ContentHash() ([32]byte, error) {
	encoded, err := self.Bytes()
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

// The successor rule across both schemas: v1 -> v1 is sn's Follows; the one
// v1 -> v2 step re-states the v1 head exactly as the next generation; v2 -> v2
// changes the value as v1 steps do; nothing returns to v1. A nil prior is a
// history's generation one.
func (self ClientKeyRegistration) Follows(prior *ClientKeyRegistration) error {
	if !self.IsV2() {
		if prior == nil {
			return protocol.ClientKeyRegistration(self).Follows(nil)
		}
		if prior.IsV2() {
			return errors.New("client-key history cannot return from v2 to v1")
		}
		priorV1 := protocol.ClientKeyRegistration(*prior)
		return protocol.ClientKeyRegistration(self).Follows(&priorV1)
	}
	if err := self.VerifySignature(); err != nil {
		return err
	}
	if prior == nil {
		if self.Generation != 1 || self.PreviousHash != ([32]byte{}) {
			return errors.New("client-key v2 registration has no exact initial predecessor")
		}
		return nil
	}
	priorHash, err := prior.ContentHash()
	if err != nil {
		return err
	}
	if prior.Generation == math.MaxUint64 || self.Generation != prior.Generation+1 || self.PreviousHash != priorHash || self.Domain != prior.Domain || self.ClientID != prior.ClientID {
		return errors.New("client-key v2 registration does not extend its exact generation history")
	}
	if prior.IsV2() {
		if self.Present == prior.Present && self.PublicKey == prior.PublicKey {
			return errors.New("client-key v2 registration repeats its current value")
		}
	} else if self.Present != prior.Present || self.PublicKey != prior.PublicKey {
		return errors.New("client-key v2 registration does not re-state its exact v1 head")
	}
	if self.EffectiveBoundary.Epoch < prior.EffectiveBoundary.Epoch || self.EffectiveBoundary.Block < prior.EffectiveBoundary.Block || self.EffectiveBoundary.Block == prior.EffectiveBoundary.Block && self.EffectiveBoundary != prior.EffectiveBoundary {
		return errors.New("client-key registration rolls back its effective boundary")
	}
	return nil
}

// The first generation of a served history: generation one, or the v2 step
// whose v1 head is no longer served.
func (self ClientKeyRegistration) StartsServedHistory() error {
	if self.Generation == 1 {
		return self.Follows(nil)
	}
	if !self.IsV2() {
		return errors.New("client-key history served without its first generation")
	}
	return self.VerifySignature()
}

// Reads either schema by its schema field with that schema's strict canonical
// decoder: no unknown field (a v2 network_id included), alias or trailing
// JSON. Failure returns the zero value.
func DecodeClientKeyRegistration(encoded []byte) (ClientKeyRegistration, error) {
	if len(encoded) == 0 || len(encoded) > protocol.MaxClientKeyStatementBytes {
		return ClientKeyRegistration{}, errors.New("client-key statement exceeds its fixed byte bound")
	}
	var named struct {
		Schema string `json:"schema"`
	}
	if err := json.NewDecoder(bytes.NewReader(encoded)).Decode(&named); err != nil {
		return ClientKeyRegistration{}, err
	}
	switch named.Schema {
	case protocol.ClientKeyRegistrationSchema:
		registration, err := protocol.DecodeClientKeyRegistration(encoded)
		if err != nil {
			return ClientKeyRegistration{}, err
		}
		return ClientKeyRegistration(registration), nil
	case ClientKeyRegistrationV2Schema:
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.DisallowUnknownFields()
		var wire clientKeyRegistrationV2Wire
		if err := decoder.Decode(&wire); err != nil {
			return ClientKeyRegistration{}, err
		}
		var trailing any
		if err := decoder.Decode(&trailing); err != io.EOF {
			return ClientKeyRegistration{}, errors.New("client-key statement has trailing JSON")
		}
		registration := wire.registration()
		canonical, err := registration.MarshalJSON()
		if err != nil || !bytes.Equal(canonical, encoded) {
			return ClientKeyRegistration{}, errors.Join(errors.New("client-key statement JSON is not canonical"), err)
		}
		if err := registration.VerifySignature(); err != nil {
			return ClientKeyRegistration{}, err
		}
		return registration, nil
	}
	return ClientKeyRegistration{}, errors.New("client-key registration schema is unknown")
}

// Seals a registration of either schema in the wrapper its kind names.
func SealClientKeyHistoryRegistrationEvidence(deploymentID string, registration ClientKeyRegistration, key *ecdsa.PrivateKey, createdAt time.Time) ([]byte, string, error) {
	encoded, err := registration.Bytes()
	if err != nil {
		return nil, "", err
	}
	return sealClientKeyEvidence(deploymentID, registration.Domain, registration.EvidenceKind(), encoded, key, createdAt)
}
