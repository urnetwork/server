//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What PAY-7's tests share: the public treasury config, the primary's incident row and its two approvals, made with
// ephemeral operator keys. No credential, real signer or chain is configured.
package sidecare2e

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
)

// A new enclave is refused before the provider and the room journal hear of it.
func (self *payEnclaves) refuseCreation(ctx context.Context) {
	t := self.world.t
	t.Helper()
	ref := computeservice.EnclaveIncarnation{NetworkId: self.device.Sidecar().Identity().NetworkId, EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1}
	req, err := self.request(ref, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
	if err != nil {
		t.Fatal(err)
	}
	before := len(self.provider.Calls())
	got, err := self.rooms.Create(ctx, req)
	if got != nil || !errors.Is(err, computeservice.ErrEnclavePaused) || len(self.provider.Calls()) != before {
		t.Fatalf("a stopped admission reached the provider: %+v, %v", got, err)
	}
	if room, err := self.rooms.Read(ctx, ref); room != nil || !errors.Is(err, computeservice.ErrEnclaveNotFound) {
		t.Fatalf("a refused admission reached the room journal: %+v, %v", room, err)
	}
}

// Public identities from the private fixture. There is no provider URL.
func userPayGammaConfig(t testing.TB) *computeservice.GammaTreasuryConfig {
	t.Helper()
	a, b, c := computeservice.GammaAccountId{1}, computeservice.GammaAccountId{2}, computeservice.GammaAccountId{3}
	text := fmt.Sprintf("mint_coldkey: %s\nproviders:\n  engy:\n    method: gamma\n    netuid: 53\n    service_hotkey: %s\n    api_key_hotkey: %s\n    floor_usd: 200\n  chutes:\n    method: manual\n    netuid: 64\n    floor_usd: 500\n", a.Ss58(), b.Ss58(), c.Ss58())
	config, err := computeservice.ParseGammaTreasuryConfig([]byte(text), nil)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

// The primary holds incident, a second set keeps it, and a top-up is refused before its first step is prepared.
func requireUserPayStopped(ctx context.Context, t testing.TB, stop *computeservice.ComputeChainStop, config *computeservice.GammaTreasuryConfig, incident *computemodel.ComputeChainStopState) {
	t.Helper()
	if standing, err := stop.Standing(ctx); err != nil || !standing {
		t.Fatalf("expected the primary stop: %t, %v", standing, err)
	}
	got, err := stop.Set(ctx, "another-reader", "retry the standing stop")
	if err != nil || got == nil || got.IncidentId != incident.IncidentId || got.Revision != incident.Revision {
		t.Fatalf("a retry replaced the stop: %+v, %v", got, err)
	}
	prepared := false
	err = computeservice.GammaOperatorTopup(ctx, stop, config, computeservice.DefaultGammaTreasurySettings(), computeservice.ComputeProviderIdEngy, computeLedgerCredit,
		func(context.Context, computeservice.GammaProviderTriple, int64, computemodel.ComputeGammaOpKind) (*computeservice.GammaPreparedStep, error) {
			prepared = true
			return nil, errors.New("unexpected venue contact")
		}, func(*computemodel.ComputeGammaOp) error { return errors.New("unexpected chain receipt") })
	if !errors.Is(err, computeservice.ErrGammaPaymentPaused) || prepared {
		t.Fatal("a stopped retry reached the venue")
	}
}

// The operators who may clear a stop, their keys generated in memory. Only their public keys reach the roster.
type userPayOperators struct {
	t     testing.TB
	names []string
	keys  map[string]*userPayOperatorKeys
}

// One operator's two private keys.
type userPayOperatorKeys struct {
	ssh   ssh.Signer
	mldsa *mldsa.PrivateKey
}

// Makes each named operator an SSH key and an ML-DSA key of their own.
func newUserPayOperators(t testing.TB, names ...string) *userPayOperators {
	t.Helper()
	self := &userPayOperators{t: t, names: names, keys: map[string]*userPayOperatorKeys{}}
	for _, name := range names {
		private, err := rsa.GenerateKey(rand.Reader, 4096)
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(private)
		if err != nil {
			t.Fatal(err)
		}
		postQuantum, err := mldsa.GenerateKey(mldsa.MLDSA87())
		if err != nil {
			t.Fatal(err)
		}
		self.keys[name] = &userPayOperatorKeys{ssh: signer, mldsa: postQuantum}
	}
	return self
}

// One operator's line in compute_chain_stop.yml, by the keys of holder.
func (self *userPayOperators) line(name, holder string) string {
	keys := self.keys[holder]
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(keys.ssh.PublicKey())))
	return fmt.Sprintf("  %s:\n    rsa: %q\n    mldsa: %q\n", name, public, "ml-dsa-87 "+base64.StdEncoding.EncodeToString(keys.mldsa.PublicKey().Bytes()))
}

// The parsed compute_chain_stop.yml, whose approvals last window, or its default of 24 hours for none.
func (self *userPayOperators) roster(window string) *computeservice.ComputeChainOperators {
	self.t.Helper()
	file := "operators:\n"
	if window != "" {
		file = "clear_window: " + window + "\n" + file
	}
	for _, name := range self.names {
		file += self.line(name, name)
	}
	roster, err := computeservice.ParseComputeChainOperators([]byte(file))
	if err != nil {
		self.t.Fatal(err)
	}
	return roster
}

// One operator's approval of incident's clear, made at signed: both signatures of the challenge status prints.
func (self *userPayOperators) sign(by, incidentId string, signed time.Time) *computeservice.ComputeChainClear {
	self.t.Helper()
	keys := self.keys[by]
	proof := &computeservice.ComputeChainClear{By: by, Env: "private-pay", IncidentId: incidentId, Signed: signed}
	var err error
	if proof.SshSignature, err = sidecar.ComputeSshsigSign(rand.Reader, keys.ssh, "ur-release", proof.Message()); err != nil {
		self.t.Fatal(err)
	}
	signature, err := keys.mldsa.Sign(nil, proof.Message(), &mldsa.Options{Context: "ur-release"})
	if err != nil {
		self.t.Fatal(err)
	}
	proof.MldsaSignature = []byte("ml-dsa-87 ur-release " + base64.StdEncoding.EncodeToString(signature) + "\n")
	return proof
}

// Two operators clear incident with keys of their own, and one of them cannot do it alone.
func clearUserPayIncident(ctx context.Context, t testing.TB, stop *computeservice.ComputeChainStop, incident *computemodel.ComputeChainStopState) (*computeservice.ComputeChainOperators, *computeservice.ComputeChainClear) {
	t.Helper()
	operators := newUserPayOperators(t, "operator-one", "operator-two")
	keys := operators.roster("")
	var proofs []*computeservice.ComputeChainClear
	for _, by := range operators.names {
		proofs = append(proofs, operators.sign(by, incident.IncidentId, *incident.SetTime))
	}
	first, err := stop.Clear(ctx, keys, proofs[0])
	if err != nil || first == nil || first.Revision != incident.Revision || first.FirstBy != proofs[0].By {
		t.Fatalf("first approval: %+v, %v", first, err)
	}
	if _, err := stop.Clear(ctx, keys, proofs[0]); err == nil {
		t.Fatal("one operator supplied both approvals")
	}
	partial := *proofs[1]
	partial.MldsaSignature = nil
	if _, err := stop.Clear(ctx, keys, &partial); err == nil {
		t.Fatal("an incomplete second approval was accepted")
	}
	if standing, err := stop.Standing(ctx); err != nil || !standing {
		t.Fatal("cleared before the second valid approval")
	}
	second, err := stop.Clear(ctx, keys, proofs[1])
	if err != nil || second == nil || second.Revision != incident.Revision+1 || second.SecondBy != proofs[1].By {
		t.Fatalf("independent second approval: %+v, %v", second, err)
	}
	if err := computeservice.GammaCheckPayment(ctx, stop); err != nil {
		t.Fatalf("payment gate stayed closed after two approvals: %v", err)
	}
	return keys, proofs[0]
}
