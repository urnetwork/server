// Tests for `sidecarctl services missing`: it finds what is missing against the fragments as they are, says how each
// thing is made, and neither opens nor prints what a file holds.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

const sidecarBlocksDirectory = "../../warp/services/sidecar-blocks"

// The fragments of the checkout beside this one.
func sidecarBlockFragments(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(sidecarBlocksDirectory, "*.yml"))
	if err != nil || len(paths) == 0 {
		t.Skipf("not read: %s is not beside this checkout: %v", sidecarBlocksDirectory, err)
	}
	return paths
}

// Every secret file that a fragment names, and each of the files that none names, says how it is made and who reads it.
func TestEverySecretFileOfTheFragmentsSaysHowItIsMade(t *testing.T) {
	for _, path := range sidecarBlockFragments(t) {
		fragment, err := readServicesMissingFragment(path)
		if err != nil {
			t.Fatal(err)
		}
		for service, secretFiles := range fragment.services {
			for _, secretFile := range secretFiles {
				if how := servicesMissingHow(secretFile); how == "" || strings.Contains(how, "$1") {
					t.Errorf("%s of %s: %q", secretFile, service, how)
				}
			}
		}
	}
	for name, want := range map[string]string{
		"internal-gate-mxedge-platform.yml": "--class=mxedge-platform --out=internal-gate-mxedge-platform.yml ",
		"oauth-jwks-chg.json":               "warpctl oauth keygen <env> --set=chg",
		"pg-smtpedge.yml":                   "server/db/roles/smtpedge.sql",
	} {
		if how := servicesMissingHow(name); !strings.Contains(how, want) {
			t.Errorf("%s: %q", name, how)
		}
	}
	names := map[string]bool{}
	for _, file := range append(append([]servicesMissingFile{}, servicesMissingOtherFiles...), servicesMissingConfigFiles...) {
		if names[file.name] || file.how == "" || file.reader == "" {
			t.Errorf("%+v", file)
		}
		names[file.name] = true
	}
	// the names as the code reads them
	for _, name := range []string{
		server.InternalGateVerifyFileName, server.CertsDnsCredentialFileName, server.WebRiskKeyResourceName,
		controller.AbuseMailboxKeysResourceName, controller.AbuseStaffFileName, controller.ComputeLedgerSecretsResourceName,
		model.AbuseFlaggerFileName,
	} {
		if !names[name] {
			t.Errorf("%s is not asked for", name)
		}
	}
}

// Every fragment that has no value of ours to fill in, on a vault that lacks them all, then on one that has them.
func TestServicesMissingNamesWhatIsMissing(t *testing.T) {
	const secret = "never-in-the-output"
	const fragmentYaml = `version:
    services:
        evs:
            mount:
                vault: no
                config: yes
                site: no
            user: "65532:65532"
            secret_files:
                - evs-receipt-keys.json
                - internal-gate-evs.yml
            ports:
                - 80
            blocks:
                - g1: 1
`
	servicesYamlPath, fragmentPath, outDir := applyFragmentHome(t, fragmentYaml)
	envVault := filepath.Dir(servicesYamlPath)
	write := func(path string, data string) {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(envVault, "evs-receipt-keys.json"), "")
	run := func(fragments ...string) (string, int) {
		out := &bytes.Buffer{}
		code := sidecarctlCommands.run(append([]string{"services", "missing", "test"}, fragments...), out, out)
		if strings.Contains(out.String(), secret) || strings.Contains(out.String(), "192.0.2.10") {
			t.Fatalf("a value was printed:\n%s", out)
		}
		return out.String(), code
	}
	output, code := run(fragmentPath)
	for _, want := range []string{
		"MISSING  evs.yml: not applied",
		"MISSING  evs-receipt-keys.json (evs), empty; the block does not start without it",
		"MISSING  internal-gate-evs.yml (evs), gone; ",
		"--class=evs",
		"MISSING  internal-gate-verify.yml (api), gone; without it: api refuses every service's calls",
		"MISSING  dns.yml (dns, the signers, connect, api), gone",
		"warpctl dns plan test",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("the output lacks %q:\n%s", want, output)
		}
	}
	if code != 1 {
		t.Errorf("exit %d", code)
	}

	// all of it made; one secret stands in the vault that every env shares
	merged := filepath.Join(outDir, "services.yml")
	if code := sidecarctlCommands.run([]string{"services", "apply-fragment", "test", fragmentPath, "--out=" + merged}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if err := os.Rename(merged, servicesYamlPath); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"evs-receipt-keys.json", "internal-gate-evs.yml"} {
		write(filepath.Join(envVault, name), secret)
	}
	for _, file := range servicesMissingOtherFiles[1:] {
		write(filepath.Join(envVault, file.name), secret)
	}
	write(filepath.Join(filepath.Dir(envVault), "all", servicesMissingOtherFiles[0].name), secret)
	for _, file := range servicesMissingConfigFiles {
		write(filepath.Join(filepath.Dir(filepath.Dir(envVault)), "config", "test", file.name), "a: b\n")
	}
	if output, code := run(fragmentPath); code != 0 || strings.Contains(output, "MISSING") {
		t.Errorf("exit %d with everything made:\n%s", code, output)
	}

	// a block that lost one of its secret files' names is no longer whole
	servicesYaml, err := os.ReadFile(servicesYamlPath)
	if err != nil {
		t.Fatal(err)
	}
	write(servicesYamlPath, strings.Replace(string(servicesYaml), "                - internal-gate-evs.yml\n", "", 1))
	if output, code := run(fragmentPath); code != 1 || !strings.Contains(output, "MISSING  evs.yml: not applied, or not whole") {
		t.Errorf("exit %d without a secret file's name:\n%s", code, output)
	}
}

// Every fragment as it is in the repository is answered for, those with places to fill in too, and nothing is written.
func TestServicesMissingTakesEveryFragment(t *testing.T) {
	fragments := sidecarBlockFragments(t)
	servicesYamlPath, _, _ := applyFragmentHome(t, applyFragmentEvsYaml)
	out := &bytes.Buffer{}
	if code := sidecarctlCommands.run(append([]string{"services", "missing", "test"}, fragments...), out, out); code != 1 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	for _, want := range []string{
		"MISSING  dnssigner.yml: not applied, and its lines [", "MISSING  tlsedge.yml: not applied", "MISSING  dns-zsk.private (dnssigner), gone",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	if data, err := os.ReadFile(servicesYamlPath); err != nil || string(data) != applyFragmentBaseYaml {
		t.Errorf("the vault's services.yml was written: %v", err)
	}
}
