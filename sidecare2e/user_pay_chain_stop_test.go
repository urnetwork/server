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

// Sign only the local incident challenge. The fixture generates both
// operators' keys in memory and passes only public keys to the parser.
func clearUserPayIncident(ctx context.Context, t testing.TB, stop *computeservice.ComputeChainStop, incident *computemodel.ComputeChainStopState) (*computeservice.ComputeChainOperators, *computeservice.ComputeChainClear) {
	t.Helper()
	var file strings.Builder
	file.WriteString("operators:\n")
	var proofs []*computeservice.ComputeChainClear
	for _, by := range []string{"operator-one", "operator-two"} {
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
		format := base64.StdEncoding
		public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
		fmt.Fprintf(&file, "  %s:\n    rsa: %q\n    mldsa: %q\n", by, public, "ml-dsa-87 "+format.EncodeToString(postQuantum.PublicKey().Bytes()))
		proof := &computeservice.ComputeChainClear{By: by, Env: "private-pay", IncidentId: incident.IncidentId, Signed: *incident.SetTime}
		proof.SshSignature, err = sidecar.ComputeSshsigSign(rand.Reader, signer, "ur-release", proof.Message())
		if err != nil {
			t.Fatal(err)
		}
		signature, err := postQuantum.Sign(nil, proof.Message(), &mldsa.Options{Context: "ur-release"})
		if err != nil {
			t.Fatal(err)
		}
		proof.MldsaSignature = []byte("ml-dsa-87 ur-release " + format.EncodeToString(signature) + "\n")
		proofs = append(proofs, proof)
	}
	keys, err := computeservice.ParseComputeChainOperators([]byte(file.String()))
	if err != nil {
		t.Fatal(err)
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
