// How a block reads compute_gamma.yml: once as it starts, into its providers' settings; a file that is missing or does
// not read closes Chutes and keeps the block, and the providers beside it, running.
package computehost

import (
	"errors"
	"os"
	"testing"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// Chutes in gamma, with how it tells a call's usage.
func hostTestTreasuryText() string {
	return "mint_coldkey: " + computeservice.GammaAccountId{8}.Ss58() + "\nproviders:\n  chutes:\n    method: gamma\n    netuid: 64\n" +
		"    service_hotkey: " + computeservice.GammaAccountId{9}.Ss58() + "\n    api_key_hotkey: " + computeservice.GammaAccountId{7}.Ss58() +
		"\n    floor_usd: 200\n    usage: stream\n"
}

// The block starts whatever the file says; its settings carry the file's payment and Chutes' facts where it reads, and
// the caller's settings stay as they were.
func TestComputeHostReadsTheTreasuryFile(t *testing.T) {
	config, err := computeservice.ParseGammaTreasuryConfig([]byte(hostTestTreasuryText()), nil)
	if err != nil {
		t.Fatal(err)
	}
	for label, c := range map[string]struct {
		config *computeservice.GammaTreasuryConfig
		err    error
		pays   bool
	}{
		"read":         {config: config, pays: true},
		"missing":      {},
		"not readable": {err: errors.New("the file does not read")},
	} {
		reads := 0
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		settings := DefaultHostSettings()
		engine := newBlockEngine(t.Context(), settings, &HostDeps{
			AuthState:   hostTestAuthState{},
			Clusters:    &hostTestClusters{FakeBlobs: sidecartest.NewFakeBlobs(clock, nil, nil, nil)},
			Clock:       clock,
			GroupLinked: func(group computeservice.ComputeMigrationGroup) bool { return true },
			SecretFile:  func(name string) ([]byte, error) { return nil, os.ErrNotExist },
			Treasury: func() (*computeservice.GammaTreasuryConfig, error) {
				reads++
				return c.config, c.err
			},
		})
		host, ok := engine.(*Host)
		if !ok || !host.Ready() {
			t.Fatalf("%s: the block did not start: %T", label, engine)
		}
		if reads != 1 {
			t.Errorf("%s: the file was read %d times", label, reads)
		}
		host.Close()
		if settings.Compute != nil && settings.Compute.Providers != nil && settings.Compute.Providers.Chutes != nil {
			t.Errorf("%s: the caller's settings were changed", label)
		}
		filled := hostTreasurySettings(hostComputeSettings(nil), hostTreasury(func() (*computeservice.GammaTreasuryConfig, error) { return c.config, c.err }))
		payment := filled.Providers.Payment(computeservice.ComputeProviderIdChutes)
		if pays := payment.Method == computeservice.ComputeProviderPaymentGamma; pays != c.pays || (filled.Providers.Chutes != nil) != c.pays {
			t.Errorf("%s: Chutes' payment %+v", label, payment)
		}
	}
}

// The env's own file, as a block reads it with no seam given.
func TestComputeHostTreasuryFileIsTheEnvs(t *testing.T) {
	t.Cleanup(server.Config.PushSimpleResource(computeservice.GammaTreasuryConfigFileName, []byte(hostTestTreasuryText())))
	config, err := readHostTreasury()
	if err != nil || config == nil || config.Provider(computeservice.ComputeProviderIdChutes).Usage != computeservice.ComputeChutesUsageStream {
		t.Fatalf("the env's file reads %+v, %v", config, err)
	}
	t.Cleanup(server.Config.PushSimpleResource(computeservice.GammaTreasuryConfigFileName, []byte("providers: [")))
	if config, err := readHostTreasury(); err == nil || config != nil {
		t.Fatalf("a broken file reads %+v, %v", config, err)
	}
}
