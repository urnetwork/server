//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-1 to TEEP-11 (Sidecar INTEGRATION.md 11.3.30; DESIGN-COMPUTE §4.7, §5.3-5.6, §6.6, §6.7, §9.7, §10.10): TEE
// inference at launch, which gates version 0. This file holds the entry points. An entry that skips reports its case
// not run against what it waits on, never a weaker run; the others run in user_teep_<what>_test.go.
//
// The guarded Chutes route and the router's synthetic TDX evidence run together in
// sidecar's TestTeeRouterThroughGuardedBrokerToChutes. TestComputeTeeInstalledHost
// in server/computet3 exercises the shared stores, including lost billing replies.
package sidecare2e

import "testing"

// The compute host accepts explicit TEE authorities. The stack must supply its
// own test policy, billing lookup and provider transport before exercising it.
const userTeepBrokerWait = "the sidecare2e deployment's test policy, TEE billing authority and fake transport"

// FakeInferenceProvider's TEE half, which every stack leg names.
const userTeepFakeWait = "FakeInferenceProvider's TEE half with FakeTeeEvidence"

// The stand-in second TEE provider, Partner P's adapter being deferred (QD-1836).
const userTeepStandInWait = "a stand-in second TEE provider (slug ptest) and its G-PROV check on recorded vectors"

// A second TEE provider's models answer in verified hardware.
func TestE2eUserTeep1(t *testing.T) {
	t.Skip("TEEP-1 waits on " + userTeepBrokerWait + "; " + userTeepFakeWait + "; " + userTeepStandInWait +
		"; live leg: Partner P after its gate (QD-1836)")
}

// Every refusal of the checks, on the provider's vectors.
func TestE2eUserTeep2(t *testing.T) {
	t.Skip("TEEP-2 waits on " + userTeepBrokerWait + "; " + userTeepFakeWait + "'s negative vectors end to end; " +
		userTeepStandInWait + " (the refusals are unit-tested in sidecar's attest_verifier_tee_test.go and " +
		"infer_tee_admission_test.go)")
}

// The binding scheme ties the key to the device's own nonce.
func TestE2eUserTeep3(t *testing.T) {
	t.Skip("TEEP-3 waits on " + userTeepBrokerWait + "; " + userTeepStandInWait + " with the binding scheme " +
		"partner-p-e2e-v1; a broker fault that swaps or withholds prepare's keys")
}

// The E2E envelope round trips, streaming included.
func TestE2eUserTeep4(t *testing.T) {
	t.Skip("TEEP-4 waits on " + userTeepBrokerWait + "; " + userTeepFakeWait + "'s streamed envelope; the " +
		"provider's test vectors (Partner P deferred, QD-1836); live leg: Partner P's staging endpoint")
}

// The usage inside the ciphertext checks the charge.
func TestE2eUserTeep5(t *testing.T) {
	t.Skip("TEEP-5 waits on " + userTeepBrokerWait + "; " + userTeepFakeWait + " whose clear usage can be set " +
		"apart from the usage it seals; " + userTeepStandInWait)
}

// Paying the provider directly, checked request by request.
func TestE2eUserTeep6(t *testing.T) {
	runUserTeep6(t)
}

// The disclosure: shown, never asked, and honest about the audit.
func TestE2eUserTeep7(t *testing.T) {
	runUserTeep7(t)
}

// The 90-day recheck: a changed fact, a failed rule.
func TestE2eUserTeep8(t *testing.T) {
	runUserTeep8(t)
}

// TEEP-8's Also: a model with too few machines.
func TestE2eUserTeep8FewInstances(t *testing.T) {
	t.Skip(userTeepFewInstancesWait)
}

// A TEE request never reaches a route outside the TEE.
func TestE2eUserTeep9(t *testing.T) {
	runUserTeep9(t)
}

// No codename reaches a person.
func TestE2eUserTeep10(t *testing.T) {
	runUserTeep10(t)
}

// Chutes joins after its gate, paid in gamma.
func TestE2eUserTeep11(t *testing.T) {
	runUserTeep11(t)
}
