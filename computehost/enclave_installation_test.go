package computehost

import (
	"context"
	"errors"
	"strings"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// A deployment whose configuration names no Cathedral deployment installs no enclave, a whole one installs the
// network's own authority, charge terms and policy check, and a broken one is an error that installs none.
func TestEnclaveInstallationComesFromTheConfiguration(t *testing.T) {
	policy := func() *sidecar.ComputePolicy { return nil }
	build := func(text string) (*computeservice.ComputeEnclaveInstallation, error) {
		return NewEnclaveInstallation(&EnclaveInstallationArgs{
			Policy: policy, Config: func() ([]byte, error) { return []byte(text), nil }, Env: operator.GlobalEnv(),
			Tier: func(context.Context, sidecar.Id) (string, error) {
				t.Fatal("read a tier with no launch")
				return "", nil
			},
		})
	}
	for _, blank := range []string{"", "cathedral:\n", "cathedral:\n  api_base_url: \"\"\n"} {
		if installation, err := build(blank); err != nil || installation != nil {
			t.Fatalf("%q installed enclaves: %+v, %v", blank, installation, err)
		}
	}
	whole := "cathedral:\n  api_base_url: https://rooms.example\n  dedicated_host: hotel-synthetic\n  chip_id: \"00c41b0000000001\"\n" +
		"  room_images:\n    \"2026.12.2-test\": registry.example/ur-enclave@sha256:" + strings.Repeat("4a", 32) + "\n"
	installation, err := build(whole)
	if err != nil || installation == nil || installation.Authority == nil || installation.Attribution == nil ||
		installation.AuthorizeDeployment == nil || installation.Cathedral == nil || installation.Cathedral.DedicatedHotel != "hotel-synthetic" ||
		installation.Mcp != nil {
		t.Fatalf("a whole configuration: %+v, %v", installation, err)
	}
	// with no policy verified yet the installed check refuses
	if err := installation.AuthorizeDeployment(t.Context(), &computeservice.ComputeCaller{}, computeservice.EnclaveBrokerCheck{}, installation.Cathedral); err == nil {
		t.Fatal("a launch passed with no policy")
	}
	if installation, err := build(strings.Replace(whole, "hotel-synthetic", "\"\"", 1)); !errors.Is(err, computeservice.ErrComputeEnclaveConfig) || installation != nil {
		t.Fatalf("half a configuration: %+v, %v", installation, err)
	}
	unreadable := errors.New("synthetic")
	if installation, err := NewEnclaveInstallation(&EnclaveInstallationArgs{Policy: policy, Config: func() ([]byte, error) { return nil, unreadable }}); !errors.Is(err, unreadable) || installation != nil {
		t.Fatalf("an unreadable configuration: %+v, %v", installation, err)
	}
	if installation, err := NewEnclaveInstallation(&EnclaveInstallationArgs{}); err == nil || installation != nil {
		t.Fatal("an installation with no policy to follow")
	}
}
