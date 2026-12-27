//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// An agents' enclave of a person in MODEL-7 and MODEL-9: admitted by their own device, listed in their vault and running
// the measured daemon's model relay. The machine under it is the fixture's.
package sidecare2e

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	userPlanEnclaveImage = "enclave-fixture-1"
	userPlanEnclaveShape = "cpu-1"
	userPlanEnclaveLife  = 24 * time.Hour
	userPlanIdentityAlg  = "mldsa65-ed25519"
)

// The route an enclave that may reach the Internet by itself applies.
type userPlanEnclaveRoute struct{}

// See sidecar.WebFetchEnclaveEgress.
func (userPlanEnclaveRoute) EnclaveEgressRoute() (*sidecar.WebFetchEnclaveRoute, error) {
	return &sidecar.WebFetchEnclaveRoute{Mode: sidecar.WebFetchEnclaveModeDirect}, nil
}

// Enrolls an agents' enclave named name for person, sponsored by their first device, and starts its model relay.
func (self *userPlanWorld) addEnclave(t testing.TB, ctx context.Context, team *WorldTeam, person *userPlanPerson, name string) *userPlanDevice {
	t.Helper()
	return self.addEnclaveAt(t, ctx, team, person, name, sidecar.EnclaveProviderReference)
}

// See addEnclave: the enclave runs at provider.
func (self *userPlanWorld) addEnclaveAt(t testing.TB, ctx context.Context, team *WorldTeam, person *userPlanPerson, name, provider string) *userPlanDevice {
	t.Helper()
	sponsor := person.devices[0]
	if !sponsor.T3Device.Follower().Client().State().AuthFeatureOn(sidecar.AuthFeatureEnclaves) {
		t.Fatal("the team's network does not take enclaves")
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Name: name, Count: 1, Root: person.member.Root, MemberId: person.member.MemberId, Settings: self.configure,
	})
	if err != nil {
		t.Fatal(err)
	}
	device := devices[0]
	enclaveId, identity := sidecar.NewEnclaveId(), device.Sidecar().Identity()
	if _, err := team.FileStatement(ctx, sponsor.T3Device, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(),
		IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: userPlanIdentityAlg, MemberId: person.member.MemberId.Bytes(),
		TagIds:       [][]byte{sidecar.EnclaveTagAtom().Bytes(), sidecar.EnclaveIdTagAtom(enclaveId).Bytes()},
		Capabilities: uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE),
		NotAfter:     self.T3().Host().ClockOrReal().Now().Add(userPlanEnclaveLife).UnixMilli(),
	}); err != nil {
		t.Fatalf("the sponsor's admission of the enclave: %v", err)
	}
	if err := team.Follow(ctx, devices); err != nil {
		t.Fatal(err)
	}

	saveUserPlanEnclave(t, ctx, sponsor, identity.SidecarId, &sidecar.EnclaveSettingsFile{
		EnclaveId: enclaveId, Name: name, Role: "agents", Provider: provider, Egress: "direct",
	})

	// The measured daemon installs its egress before anything that asks for a route.
	remove, err := device.Sidecar().InstallWebFetchEnclaveEgress(userPlanEnclaveRoute{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	installed := self.install(t, ctx, device, nil)
	if err := device.Sidecar().InstallEnclaveDirectDialerForTest(installed.leaf); err != nil {
		t.Fatal(err)
	}
	if err := device.Sidecar().StartEnclaveModelRelay(ctx, identity.SidecarId); err != nil {
		t.Fatalf("start the enclave's model relay: %v", err)
	}
	return installed
}

// Lists an enclave in its sponsor's vault, as a launch does once its incarnation, sidecarId, runs.
func saveUserPlanEnclave(t testing.TB, ctx context.Context, sponsor *userPlanDevice, sidecarId sidecar.Id, file *sidecar.EnclaveSettingsFile) {
	t.Helper()
	saveUserEnclave(t, ctx, sponsor.Sidecar(), sidecarId, file)
}

// See saveUserPlanEnclave: the same from any device of the sponsor's.
func saveUserEnclave(t testing.TB, ctx context.Context, sponsor *sidecar.Sidecar, sidecarId sidecar.Id, file *sidecar.EnclaveSettingsFile) {
	t.Helper()
	role := protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS
	if file.Role == "indexer" {
		role = protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER
	}
	identity := sponsor.Identity()
	bootstrap, err := sidecar.NewEnclaveBootstrap(&sidecar.EnclaveBootstrapArgs{
		EnclaveId: file.EnclaveId, Incarnation: 1, NetworkId: identity.NetworkId, SidecarId: identity.SidecarId,
		Role: role, ImageVersion: userPlanEnclaveImage,
		PayloadRootSha256: bytes.Repeat([]byte{0x5a}, 32), BrokerUrl: "https://compute.example",
	}, sidecar.DefaultEnclaveFormatSettings())
	if err != nil {
		t.Fatal(err)
	}
	store, err := sponsor.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(ctx, file.EnclaveId)
	if err != nil {
		t.Fatal(err)
	}
	file.Version, file.Shape = 1, userPlanEnclaveShape
	file.Incarnations = []*sidecar.EnclaveProvisionState{{Incarnation: 1, Step: sidecar.EnclaveStepRunning, Tries: 1,
		SidecarId: &sidecarId, Bootstrap: bootstrap, StepMs: time.Now().UnixMilli()}}
	if _, err := store.Write(ctx, read, file); err != nil {
		t.Fatalf("list the enclave in the person's vault: %v", err)
	}
}
