//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The signed release of the enclaves' image, as a world with a person's own cloud needs it. A device offers and makes an
// enclave there only once it read that release, verified it and found the image in it for the machines on offer, with the
// measurement that the policy pins (sidecar/cloud_enclave_offer.go, DESIGN-COMPUTE 11.3, FS-145). A real one is on ur's
// page under ur's keys, which no world of ours reaches or trusts.
package sidecare2e

import (
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The version of the image, which is that of ur's release.
const userCloudImage = "2026.12.1"

// The profiles that the policy pins of the image in each cloud, and Google beside the CPUs' vendors.
type userCloudRelease struct {
	google   *computetest.FakeGce
	profiles map[string][]*sidecar.ComputePolicyProfile
}

func newUserCloudRelease(t testing.TB, evidence *computetest.FakeTeeEvidence) *userCloudRelease {
	t.Helper()
	google, err := evidence.NewGce(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &userCloudRelease{google: google, profiles: map[string][]*sidecar.ComputePolicyProfile{}}
}

// Has the release list the image with profiles in cloud. The policy pins the same ones.
func (self *userCloudRelease) list(cloud string, profiles ...*sidecar.ComputePolicyProfile) {
	for _, profile := range profiles {
		profile.GuestVersion = userCloudImage
	}
	self.profiles[cloud] = profiles
}

// The same for TDX machines at Google, whose firmware Google endorses, so the profile names the endorsement in its place.
func (self *userCloudRelease) listEndorsed(t testing.TB, profiles ...*sidecar.ComputePolicyProfile) {
	t.Helper()
	firmware := &computetest.FakeGceFirmware{}
	for _, profile := range profiles {
		mrtd, err := hex.DecodeString(profile.Mrtd)
		if err != nil || len(mrtd) != sha512.Size384 {
			t.Fatalf("the image's profile %s has no firmware to endorse: %q, %v", profile.Id, profile.Mrtd, err)
		}
		firmware.Tdx = append(firmware.Tdx, [sha512.Size384]byte(mrtd))
		profile.Mrtd, profile.Endorsement = "", sidecar.ComputePolicyEndorsementGce
	}
	if err := self.google.Endorse(firmware); err != nil {
		t.Fatal(err)
	}
	self.list(sidecar.CloudGcp, profiles...)
}

// Has a device made with settings read the release, for every machine that settings offer. Call it before the device is made.
func (self *userCloudRelease) install(t testing.TB, settings *sidecar.CloudSettings) {
	t.Helper()
	cpus := map[string]string{"tdx": sidecar.ComputePolicyCpuTdx, "sev-snp": sidecar.ComputePolicyCpuSnp}
	listed := map[string]string{sidecar.CloudGcp: sidecar.CloudReleaseCloudGcp, sidecar.CloudAws: sidecar.CloudReleaseCloudAws}
	args := &computetest.FakeGceReleaseArgs{Version: userCloudImage}
	for _, cloud := range slices.Sorted(maps.Keys(listed)) {
		if settings.Clouds[cloud] == nil {
			continue
		}
		machineTypes := settings.Clouds[cloud].ShapeMachineTypes
		for _, shape := range slices.Sorted(maps.Keys(machineTypes)) {
			vcpus := uint32(0)
			if _, err := fmt.Sscanf(shape, "cpu-%d", &vcpus); err != nil {
				t.Fatalf("a computer of another kind of shape, %q: %v", shape, err)
			}
			for _, profile := range self.profiles[cloud] {
				if profile.Cpu == cpus[sidecar.CloudEnclaveMachine(cloud, machineTypes[shape])] {
					args.Machines = append(args.Machines, &computetest.FakeGceReleaseMachine{Cloud: listed[cloud], MachineType: machineTypes[shape], Vcpus: vcpus, Profile: profile})
				}
			}
		}
	}
	release, err := self.google.Release(args)
	if err != nil {
		t.Fatal(err)
	}
	source, err := release.Source()
	if err != nil {
		t.Fatal(err)
	}
	collateral, err := self.google.CollateralClient(sidecar.RealClock{})
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.SetEnclaveReleaseForTest(source, release.Keys, collateral); err != nil {
		t.Fatal(err)
	}
}
