// The provider balance check starts only where there is an account to read, and reads no file but the providers' own.
package taskworker

import (
	"errors"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
)

// Every group linked.
func testComputeGroupsLinked(string) bool { return true }

// An installer's args over text as compute_gamma.yml, with enabled adapters in the env "synthetic".
func testComputeProviderBalanceArgs(t *testing.T, text string, enabled ...computeservice.ComputeProviderId) *ComputeProviderBalanceArgs {
	t.Helper()
	providers := computeservice.DefaultComputeProviderSettings()
	providers.Environment = "synthetic"
	for _, id := range enabled {
		providers.ProviderEnvironments[id] = []string{"synthetic"}
	}
	config, err := computeservice.ParseGammaTreasuryConfig([]byte(text), nil)
	if err != nil {
		t.Fatal(err)
	}
	return &ComputeProviderBalanceArgs{
		Providers: providers,
		Config:    func() (*computeservice.GammaTreasuryConfig, error) { return config, nil },
	}
}

// The synthetic account of 32 bytes of b.
func testComputeGammaAccount(b byte) string {
	var account computeservice.GammaAccountId
	for i := range account {
		account[i] = b
	}
	return account.Ss58()
}

// An account this release's adapter reads installs the run. No listed account, a listed one whose adapter the release
// does not enable here, and a binary without either group each install none, so the chain never starts.
func TestComputeProviderBalanceInstallsOnlyForAnAccount(t *testing.T) {
	engy := "mint_coldkey: " + testComputeGammaAccount(1) + "\nproviders:\n  engy:\n    method: gamma\n    netuid: 53\n    service_hotkey: " + testComputeGammaAccount(2) +
		"\n    api_key_hotkey: " + testComputeGammaAccount(3) + "\n    floor_usd: 1\n"
	installed := func(linked func(string) bool, args *ComputeProviderBalanceArgs) bool {
		deps := &work.ComputeJobDeps{}
		installComputeProviderBalanceRun(deps, linked, NewComputeProviderBalanceRun(args))
		return deps.ProviderBalanceRun != nil
	}
	if !installed(testComputeGroupsLinked, testComputeProviderBalanceArgs(t, engy, computeservice.ComputeProviderIdEngy)) {
		t.Fatal("an enabled provider's listed account installed no balance check")
	}
	if installed(testComputeGroupsLinked, testComputeProviderBalanceArgs(t, engy)) {
		t.Fatal("an account whose adapter this release does not enable started the check")
	}
	if installed(testComputeGroupsLinked, testComputeProviderBalanceArgs(t, "providers: {}\n", computeservice.ComputeProviderIdEngy)) {
		t.Fatal("a file with no account started the check")
	}
	for _, unlinked := range []string{work.ComputeJobGroupLedger, work.ComputeJobGroupProviders} {
		if installed(func(group string) bool { return group != unlinked }, testComputeProviderBalanceArgs(t, engy, computeservice.ComputeProviderIdEngy)) {
			t.Fatalf("a binary without %s installed the check", unlinked)
		}
	}
	// its forecast counts the running enclaves where this binary links their rows, and a rate given to it stands
	for _, linked := range []bool{false, true} {
		run := NewComputeProviderBalanceRun(testComputeProviderBalanceArgs(t, engy, computeservice.ComputeProviderIdEngy))
		installComputeProviderBalanceRun(&work.ComputeJobDeps{}, func(group string) bool { return linked || group != work.ComputeJobGroupEnclaves }, run)
		if (run.args.Rates != nil) != linked {
			t.Fatalf("the enclaves' rows linked %v: rates %v", linked, run.args.Rates)
		}
	}
	broken := testComputeProviderBalanceArgs(t, engy, computeservice.ComputeProviderIdEngy)
	broken.Config = func() (*computeservice.GammaTreasuryConfig, error) { return nil, errors.New("synthetic") }
	if !installed(testComputeGroupsLinked, broken) {
		t.Fatal("a file that does not parse hid the check rather than failing its runs")
	}
}

// Chutes' account paid in gamma is read under K_P on the compute hosts, so a worker with no other account starts none.
func TestComputeProviderBalanceLeavesTheComputeHostsAccount(t *testing.T) {
	chutes := "mint_coldkey: " + testComputeGammaAccount(1) + "\nproviders:\n  chutes:\n    method: gamma\n    netuid: 64\n    service_hotkey: " + testComputeGammaAccount(2) +
		"\n    api_key_hotkey: " + testComputeGammaAccount(3) + "\n    floor_usd: 1\n"
	args := testComputeProviderBalanceArgs(t, chutes, computeservice.ComputeProviderIdChutes)
	config, _ := args.Config()
	if !computeservice.ComputeHostBalanceProviders(config)[computeservice.ComputeProviderIdChutes] {
		t.Fatal("Chutes' gamma account is not the compute hosts' to read")
	}
	if NewComputeProviderBalanceRun(args).Due() {
		t.Fatal("the worker, which holds no K_P, took the compute hosts' account")
	}
}

// The adapters read the worker's compute-providers.yml and no other of its files, and an error never quotes one.
func TestComputeProviderBalanceReadsOnlyTheProvidersFile(t *testing.T) {
	text := []byte("engy:\n  receipt_keys: []\n")
	defer server.Vault.PushSimpleResource(computeservice.ComputeProvidersSecretFileName, text)()
	data, err := computeProviderCredentialsFile(computeservice.ComputeProvidersSecretFileName)
	if err != nil || !slices.Equal(data, text) {
		t.Fatalf("the providers' file did not read: %v", err)
	}
	defer server.Vault.PushSimpleResource("synthetic-other.yml", []byte("synthetic: secret\n"))()
	if data, err := computeProviderCredentialsFile("synthetic-other.yml"); err == nil || data != nil {
		t.Fatal("an adapter read another of the worker's files")
	}
}
