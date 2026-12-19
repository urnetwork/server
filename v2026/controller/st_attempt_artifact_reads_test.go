package controller

import (
	"testing"

	stconn "github.com/urnetwork/server/v2026/st"
	"gopkg.in/yaml.v3"
)

// st.yml attempt_artifact_reads keeps the attempt object reads open by
// default and signs them in per profile. A value other than open or sign-in
// signs in, rather than refusing the st subsystem (owner decision 51,
// 2026-12-12).
func TestStAttemptArtifactReadsSwitch(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		yaml    string
		mainnet bool
		testnet bool
	}{
		{yaml: ""},
		{yaml: "attempt_artifact_reads: open\ntestnet-attempt-artifact-reads: open\n"},
		{yaml: "attempt_artifact_reads: sign-in\n", mainnet: true},
		{yaml: "testnet-attempt-artifact-reads: sign-in\n", testnet: true},
		{yaml: "attempt_artifact_reads: closed\n", mainnet: true},
	} {
		var file stVaultFile
		if err := yaml.Unmarshal([]byte(c.yaml), &file); err != nil {
			t.Fatal(err)
		}
		for profile, want := range map[string]bool{stconn.ProfileMainnet: c.mainnet, stconn.ProfileTestnet: c.testnet} {
			cfg, err := stConfigForProfile(profile, file, nil)
			if err != nil || cfg.AttemptArtifactReadsSignIn != want {
				t.Fatalf("%q %s: sign-in %v, want %t (%v)", c.yaml, profile, cfg != nil && cfg.AttemptArtifactReadsSignIn, want, err)
			}
		}
	}
}

// st.yml attempt_object_expiry keeps the attempt objects by default and
// deletes them only when on, per profile; any other value keeps them, since a
// validator that cannot read an old epoch's objects stalls at its restart
// (owner decision 51, 2026-12-12).
func TestStAttemptObjectExpirySwitch(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		yaml    string
		mainnet bool
		testnet bool
	}{
		{yaml: ""},
		{yaml: "attempt_object_expiry: off\ntestnet-attempt-object-expiry: off\n"},
		{yaml: "attempt_object_expiry: on\n", mainnet: true},
		{yaml: "testnet-attempt-object-expiry: on\n", testnet: true},
		{yaml: "attempt_object_expiry: yes-please\n"},
	} {
		var file stVaultFile
		if err := yaml.Unmarshal([]byte(c.yaml), &file); err != nil {
			t.Fatal(err)
		}
		for profile, want := range map[string]bool{stconn.ProfileMainnet: c.mainnet, stconn.ProfileTestnet: c.testnet} {
			cfg, err := stConfigForProfile(profile, file, nil)
			if err != nil || cfg.AttemptObjectsExpire != want {
				t.Fatalf("%q %s: expire %v, want %t (%v)", c.yaml, profile, cfg != nil && cfg.AttemptObjectsExpire, want, err)
			}
		}
	}
}
