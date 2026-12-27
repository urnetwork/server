//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_cloud_test.go -- what a device asks of us before it makes a sealed computer in the person's own Google Cloud
// or AWS account: the policy names the image for each cloud, and a signed release at GitHub lists what that image measures
// to there. With both, an app offers the sealed kinds and makes one up to the cloud's own page. No cloud stands here.
//
//	apt.ur.io                              the policy's lines for both clouds, their texts and tiers (signPolicy)
//	github.com                             the release's files, each somewhere else, as at GitHub
//	release-assets.githubusercontent.com   there
//
// A release's files are checked under the release's keys, which are in every program. The journeys' programs hold a further
// pair, testdata/alone/cloud_release_keys.txt, whose private halves are drawn from alonePolicySeed; no released program has it.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/releasesig"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The release that the sealed computers' image is from.
const aloneCloudVersion = "2026.12.27-1000"

// The public keys of the pair that signs it, which the journeys' programs trust beside the release's own.
const aloneCloudKeysPath = "testdata/alone/cloud_release_keys.txt"

type aloneCloudImage struct {
	gce *computetest.FakeGce
	// what the policy pins for each cloud, by the cloud's id there
	profiles map[string]*sidecar.ComputePolicyProfile
}

// The image as each cloud's machines measure it: AWS's by the launch measurement, Google's by the register values of its boot.
func newAloneCloudImage(t testing.TB, chip *computetest.FakeTeeEvidence) *aloneCloudImage {
	t.Helper()
	gce, err := chip.NewGce(nil)
	if err != nil {
		t.Fatal(err)
	}
	self := &aloneCloudImage{gce: gce, profiles: map[string]*sidecar.ComputePolicyProfile{
		sidecar.EnclaveProviderGcp: gce.SnpProfile("gcp-snp-"+aloneCloudVersion, "ur-enclave"),
		sidecar.EnclaveProviderAws: chip.SnpProfile("aws-snp-"+aloneCloudVersion, chip.SnpImage("journeys ur-enclave")),
	}}
	root := sha256.Sum256([]byte("journeys ur-enclave payload"))
	for _, profile := range self.profiles {
		profile.GuestVersion, profile.PayloadRootSha256 = aloneCloudVersion, hex.EncodeToString(root[:])
	}
	return self
}

// Adds what the policy says of the two clouds: the image for each, and the text and the tier of each.
func aloneCloudPolicy(t testing.TB, chip *computetest.FakeTeeEvidence, signer *computetest.FakeComputePolicy, document *sidecar.ComputePolicy) {
	t.Helper()
	image := newAloneCloudImage(t, chip)
	roots := map[string][]*sidecar.ComputePolicyProviderRoot{sidecar.EnclaveProviderGcp: image.gce.Roots(), sidecar.EnclaveProviderAws: {}}
	for _, cloud := range slices.Sorted(maps.Keys(image.profiles)) {
		document.Providers = append(document.Providers, &sidecar.ComputePolicyProvider{
			Id: cloud, Cpus: []string{sidecar.ComputePolicyCpuSnp}, Label: sidecar.ComputeLabelAp,
			Schemes: []string{sidecar.ComputePolicySchemeEnclave, sidecar.ComputePolicySchemeEnclaveSession, sidecar.ComputePolicySchemeEnclaveSshSetup},
			Roots:   roots[cloud], Models: []*sidecar.ComputePolicyModel{}, Profiles: []*sidecar.ComputePolicyProfile{image.profiles[cloud]},
		})
		// the tier of each, which compute-policy-tiers.json gives it, comes with its text
		document.Disclosures = append(document.Disclosures, signer.Disclosure("enclave:"+cloud, 1, time.UnixMilli(document.Disclosures[0].SinceMs)))
	}
}

// The release that lists the policy's image for every computer that an app offers in either cloud.
func aloneCloudRelease(t testing.TB, chip *computetest.FakeTeeEvidence) *computetest.FakeGceRelease {
	t.Helper()
	image := newAloneCloudImage(t, chip)
	args := &computetest.FakeGceReleaseArgs{Version: aloneCloudVersion}
	for cloud, listed := range map[string]string{sidecar.CloudGcp: sidecar.CloudReleaseCloudGcp, sidecar.CloudAws: sidecar.CloudReleaseCloudAws} {
		for shape, machine := range sidecar.DefaultCloudSettings().Clouds[cloud].ShapeMachineTypes {
			vcpus := uint32(0)
			if _, err := fmt.Sscanf(shape, "cpu-%d", &vcpus); err != nil {
				t.Fatalf("a computer of another kind of shape, %q: %v", shape, err)
			}
			args.Machines = append(args.Machines, &computetest.FakeGceReleaseMachine{Cloud: listed, MachineType: machine, Vcpus: vcpus, Profile: image.profiles[cloud]})
		}
	}
	release, err := image.gce.Release(args)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// Serves the release where a device reads it.
func serveAloneCloudRelease(t testing.TB, chip *computetest.FakeTeeEvidence, internet *aloneServices) {
	t.Helper()
	base, err := url.Parse(sidecar.DefaultAttestSettings().CloudReleaseUrl)
	if err != nil || base.Host != aloneReleasesHost {
		t.Fatalf("a release of ours is somewhere else than at %s: %v (%v)", aloneReleasesHost, base, err)
	}
	made := aloneCloudRelease(t, chip).Files
	files := map[string][]byte{"SHA256SUMS": made.Sums, releasesig.SigName: made.Signature, releasesig.SigsName: made.Signatures,
		"ur-cloud-images.json": made.Manifest, "enclave-measurements.json": made.Measurements}
	page := base.Path + "/v" + aloneCloudVersion + "/"
	internet.mux(aloneReleasesHost).HandleFunc("GET "+page+"{file}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+aloneReleaseAssetsHost+page+r.PathValue("file"), http.StatusFound)
	})
	internet.mux(aloneReleaseAssetsHost).HandleFunc("GET "+page+"{file}", func(w http.ResponseWriter, r *http.Request) {
		if body := files[r.PathValue("file")]; body != nil {
			w.Write(body)
			return
		}
		http.NotFound(w, r)
	})
}

// The keys that the programs are built with are those that sign here, and none of the release's.
func TestAloneWorldCloudReleaseIsTheAppsRelease(t *testing.T) {
	chip, err := computetest.NewFakeTeeEvidence(&computetest.FakeTeeEvidenceArgs{Seed: alonePolicySeed, Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chip.Close)
	release, want := aloneCloudRelease(t, chip), ""
	for _, key := range release.Keys.Ed25519 {
		want += fmt.Sprintf("release %s %s %s\n", releasesig.Ed25519Name, releasesig.KeyId(releasesig.Ed25519Name, key), base64.StdEncoding.EncodeToString(key))
	}
	for _, key := range release.Keys.MlDsa87 {
		want += fmt.Sprintf("release %s %s %s\n", releasesig.MlDsa87Name, releasesig.KeyId(releasesig.MlDsa87Name, key.Bytes()), base64.StdEncoding.EncodeToString(key.Bytes()))
	}
	held, err := os.ReadFile(aloneCloudKeysPath)
	if err != nil || string(held) != want {
		t.Fatalf("%s holds other keys (%v); it has to hold:\n%s", aloneCloudKeysPath, err, want)
	}
	policy, err := os.ReadFile(alonePolicyKeysPath)
	if err != nil {
		t.Fatal(err)
	}
	// the core refuses a key that signs both
	for _, line := range strings.Split(strings.TrimSpace(want), "\n") {
		if fields := strings.Fields(line); strings.Contains(string(policy), fields[3]) {
			t.Errorf("the policy's %s signs the release too", fields[1])
		}
	}
}
