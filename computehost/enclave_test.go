// Exercise the optional enclave installation with search configured as unavailable.
package computehost

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A linked host must never invoke an adapter to determine readiness.
type hostTestEnclaveAuthority struct{ t *testing.T }

// No operation was submitted.
func (self *hostTestEnclaveAuthority) AuthorizeEnclave(context.Context, *computeservice.ComputeCaller, computeservice.EnclaveBrokerCheck) error {
	self.t.Fatal("attempted authorization at startup")
	return computeservice.ErrEnclaveInvalid
}

// No offer was requested.
func (self *hostTestEnclaveAuthority) EnclaveOffer(context.Context, *computeservice.ComputeCaller, computeservice.EnclaveBrokerCheck) (*computeservice.EnclaveBrokerOffer, error) {
	self.t.Fatal("attempted pricing at startup")
	return nil, computeservice.ErrEnclaveInvalid
}

// Check that the block actually forwards both C3 inputs to the engine.
// A missing group disables only the broker. Other routes stay ready.
func TestComputeBlockEnclaveInstallation(t *testing.T) {
	for _, installed := range []bool{false, true} {
		var c3, searchChecked atomic.Bool
		deps := &HostDeps{AuthState: hostTestAuthState{}, SecretFile: func(name string) ([]byte, error) {
			// Search checks for its optional signer once even when no enclave is installed.
			if name != HostSearchSignerClientFileName || searchChecked.Swap(true) {
				t.Fatal("unexpected credential lookup at startup")
			}
			return nil, os.ErrNotExist
		}, GroupLinked: func(group computeservice.ComputeMigrationGroup) bool {
			if group == computeservice.ComputeMigrationGroupC3 {
				c3.Store(true)
				return false
			}
			return group == computeservice.ComputeMigrationGroupC1 || group == computeservice.ComputeMigrationGroupC2
		}}
		if installed {
			deps.Enclaves = &computeservice.ComputeEnclaveInstallation{
				Authority: &hostTestEnclaveAuthority{t: t},
				Attribution: func(context.Context, computeservice.EnclaveIncarnation, time.Time) (controller.ComputeEnclaveChargeSource, error) {
					t.Fatal("attempted billing at startup")
					return controller.ComputeEnclaveChargeSource{}, computeservice.ErrEnclaveInvalid
				},
			}
		}
		host, err := NewHost(t.Context(), sidecartest.NewFakeHost(t.Context(), nil, nil, nil, nil).ServiceHost(), nil, deps)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(host.Close)
		if !searchChecked.Load() {
			t.Fatal("missing search signer lookup at startup")
		}
		if c3.Load() != installed {
			t.Fatalf("C3 linkage checked %v with explicit installation %v", c3.Load(), installed)
		}
		if !host.Ready() {
			t.Fatal("missing C3 closed unrelated routes", host.Missing())
		}
	}
}
