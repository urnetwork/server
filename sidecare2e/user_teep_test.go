//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-1 to TEEP-11 (Sidecar INTEGRATION.md 11.3.30; DESIGN-COMPUTE §4.7, §5.3-5.6, §6.6, §6.7, §9.7, §10.10): TEE
// inference at launch, which gates version 0. Each entry point reports its case not run against what it waits on,
// never a weaker run.
//
// What the cases share and what stands of it. The device's client of the broker's TEE routes is registered
// (sidecar infer_tee_broker_client.go), so every Sidecar's router constructs the TEE path; Chutes' provider adapter
// and its broker half are registered (computeservice provider_chutes.go, broker_chutes.go). What no case can drive
// yet: the broker's TEE install, since no deployment has the durable grants and operations store, the billing
// authority (computeTeeAuthority) or Chutes' account store the broker's prepare and invoke need, and this module's
// compute host passes the engine no verified policy or provider client; FakeInferenceProvider's TEE half
// (sidecartest/computetest has none); and the stand-in second TEE provider (slug ptest), Partner P's adapter being
// deferred (QD-1836). The broker's half of the path is held today by computeservice's
// TestComputeChutesProviderCarriesTheDevicesCall and the device's by the root's
// TestTeePathServesAChutesModelThroughTheBrokerClient.
package sidecare2e

import "testing"

// What every case waits on before the stack can carry a TEE call end to end.
const userTeepBrokerWait = "the broker's TEE install (a durable grants and operations store, the billing authority " +
	"and Chutes' account store; the compute host's verified policy and provider client)"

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
	t.Skip("TEEP-6 waits on " + userTeepBrokerWait + "; the direct-USD store and compute_direct_topup " +
		"(teep-direct-usd-topup-job); a fake provider account; Chutes' USDC fallback on NewFakeBase after K-112")
}

// The disclosure: shown, never asked, and honest about the audit.
func TestE2eUserTeep7(t *testing.T) {
	t.Skip("TEEP-7 waits on " + userTeepBrokerWait + " for step 2 (a child agent and a gateway call reach the " +
		"TEE model); steps 1, 3 and 4 and the Chutes Also, through the signed policy's disclosures, are not written yet")
}

// The 90-day recheck: a changed fact, a failed rule.
func TestE2eUserTeep8(t *testing.T) {
	t.Skip("TEEP-8 waits on " + userTeepFakeWait + " and a catalog read of the provider's TEE models (Chutes' " +
		"is refused) for step 3 and the catalog's leaving and return; steps 1 and 2 are not written yet")
}

// A TEE request never reaches a route outside the TEE.
func TestE2eUserTeep9(t *testing.T) {
	t.Skip("TEEP-9 waits on " + userTeepBrokerWait + "; " + userTeepFakeWait + " beside its plain route; a " +
		"route-rewrite fault at the broker; TEE rows in the broker's catalog, which no adapter's catalog read gives")
}

// No codename reaches a person.
func TestE2eUserTeep10(t *testing.T) {
	t.Skip("TEEP-10 waits on the release corpus scan through the library policy builder with test keys, not " +
		"written yet, and on " + userTeepBrokerWait + " for ur infer's TEE error strings past the router's refusal")
}

// Chutes joins once its gate passes, paid in gamma, with no agreement.
func TestE2eUserTeep11(t *testing.T) {
	t.Skip("TEEP-11 waits on " + userTeepBrokerWait + "; Chutes paid in gamma (chutes-gamma-first: Payment's " +
		"gamma form, the hourly balance read, btauth/1 on its routes); a catalog read of Chutes' models; " +
		userTeepFakeWait + "; FakeGammaChain; Chutes' invocation id header and K-112's confirmations (owner item 4)")
}
