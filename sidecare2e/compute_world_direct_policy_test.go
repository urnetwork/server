//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"sync"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The policy last verified for the direct world's broker, and the signed copy it was verified from.
type directBrokerPolicy struct {
	stateLock sync.Mutex
	policy    *sidecar.ComputePolicy
	signed    *computetest.FakeSignedPolicy
}

// The signed policy as the broker holds it: verified under the fixture's release key, since a broker answers no TEE
// row by a policy that carries no signature. Nil where it does not verify now.
func (self *directComputeWorld) verifiedPolicy() *sidecar.ComputePolicy {
	held := &self.brokerPolicy
	held.stateLock.Lock()
	defer held.stateLock.Unlock()
	signed := self.policy
	if held.policy != nil && held.signed == signed {
		return held.policy
	}
	verifier, err := self.fakePolicy.Verifier(false)
	if err != nil {
		return nil
	}
	policy, err := verifier.Verify(signed.Document, signed.Signature, self.clock.Now())
	if err != nil {
		return nil
	}
	held.policy, held.signed = policy, signed
	return policy
}
