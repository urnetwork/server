// The --cloud-endorsement flag over real files (cmd_compute_policy_endorsement.go).

package main

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each --cloud-endorsement reaches the builder as the file has it, in the order given, and the caller's settings stay as
// they were. A file that isn't there or is empty names itself.
func TestComputePolicyReadsCloudEndorsements(t *testing.T) {
	directory := t.TempDir()
	tdx, snp, empty := filepath.Join(directory, "tdx.binarypb"), filepath.Join(directory, "snp.binarypb"), filepath.Join(directory, "empty")
	for path, text := range map[string]string{tdx: "first", snp: "second", empty: ""} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(args ...string) (*computePolicyCommandSettings, *computePolicyCommandSettings, error) {
		flags := flag.NewFlagSet("test", flag.ContinueOnError)
		endorsements := computePolicyCloudEndorsementFlag(flags)
		if _, err := parseSidecarctlArgs(flags, args); err != nil {
			return nil, nil, err
		}
		settings := defaultComputePolicyCommandSettings()
		given, err := endorsements.read(settings)
		return settings, given, err
	}
	settings, given, err := read("--cloud-endorsement="+tdx, "out.json", "--cloud-endorsement="+snp)
	if err != nil {
		t.Fatal(err)
	}
	if args := computePolicyCommandBuilderArgs(given, true); len(settings.cloudEndorsements) != 0 || len(args.CloudEndorsements) != 2 ||
		string(args.CloudEndorsements[0]) != "first" || string(args.CloudEndorsements[1]) != "second" {
		t.Fatalf("%q", args.CloudEndorsements)
	}
	for _, path := range []string{empty, filepath.Join(directory, "none")} {
		if _, _, err := read("--cloud-endorsement=" + path); err == nil || !strings.Contains(err.Error(), "launch endorsement") {
			t.Errorf("%s: %v", path, err)
		}
	}
}
