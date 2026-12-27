//go:build js && wasm && sidecar_page && sidecar_testhooks

// Added to sidecarwasm in the page a case opens (build.sh). A release carries the compute policy and the featured skills
// its signers passed, and this checkout carries neither. Where a case gives the page a release of its own, the page
// verifies that policy under the case's release keys, reads that list and offers the models that release lists, as every
// other device of the world does through the same seams. A page with none given is as the build without this file.

package main

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"syscall/js"
	"time"

	"github.com/urnetwork/connect/releasesig"
	"github.com/urnetwork/sidecar"
)

// The release a case gives the page (sidecare2e's sitePageRelease).
type testPageRelease struct {
	// The release's two public keys as their raw bytes, and the policy they stand behind with its signature.
	Ed25519Key []byte `json:"ed25519_key"`
	MlDsa87Key []byte `json:"ml_dsa_87_key"`
	Policy     []byte `json:"policy"`
	Signature  []byte `json:"signature"`
	// Whether a person signs in to the plans that policy names, which a release turns on (PlanSettings.SignInOn).
	PlanSignIn bool `json:"plan_sign_in"`
	// How often the page asks its own origin for a newer policy, in place of every 6 hours; none asks for no other.
	FetchIntervalMs int64 `json:"fetch_interval_ms"`
	// featured.json, and what its names are reserved for.
	Featured   []byte                                            `json:"featured"`
	Identities map[string]sidecar.ProgramFeaturedIdentityForTest `json:"identities"`
	// infer_manifest.json; none leaves the one this build embeds.
	Manifest json.RawMessage `json:"manifest"`
}

func init() {
	given := js.Global().Get("sidecarPageTest").Get("release")
	if given.Type() != js.TypeString {
		return
	}
	release := &testPageRelease{}
	if err := json.Unmarshal([]byte(given.String()), release); err != nil {
		panic("the case's release: " + err.Error())
	}
	if release.Featured != nil {
		if _, err := sidecar.SetProgramFeaturedReleaseForTest(release.Featured, release.Identities); err != nil {
			panic("the case's featured skills: " + err.Error())
		}
	}
	if release.Manifest != nil {
		if err := sidecar.SetInferReleaseManifestForTest(release.Manifest); err != nil {
			panic("the case's models: " + err.Error())
		}
	}
	if release.Policy != nil {
		registerPageComponent(&pageComponentRegistration{name: "test release", configure: release.configure})
	}
}

// Has the network's Sidecar take the case's policy as its release's copy, and fetch a newer one where the case publishes
// them, from where the page's build does.
func (self *testPageRelease) configure(settings *sidecar.SidecarSettings) error {
	if len(self.Ed25519Key) != ed25519.PublicKeySize {
		return errors.New("the case's release has no Ed25519 key")
	}
	mlDsa87Key, err := mldsa.NewPublicKey(mldsa.MLDSA87(), self.MlDsa87Key)
	if err != nil {
		return err
	}
	keys := releasesig.Keys{Ed25519: []ed25519.PublicKey{self.Ed25519Key}, MlDsa87: []*mldsa.PublicKey{mlDsa87Key}}
	attest := *sidecar.DefaultAttestSettings()
	if settings.Attest != nil {
		attest = *settings.Attest
	}
	if 0 < self.FetchIntervalMs {
		attest.FetchInterval = time.Duration(self.FetchIntervalMs) * time.Millisecond
		attest.FetchMinInterval = attest.FetchInterval
	} else {
		attest.FetchBaseUrls = nil
	}
	attest.SetTestReleaseForTest(keys, false, self.Policy, self.Signature)
	settings.Attest = &attest
	if self.PlanSignIn {
		plan := *sidecar.DefaultPlanSettings()
		if settings.Plan != nil {
			plan = *settings.Plan
		}
		plan.SignInOn = true
		settings.Plan = &plan
	}
	return nil
}
