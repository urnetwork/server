//go:build ignore

// Signs the compute policy that build.sh's ur carries, and writes the public keys that it takes for the build machine's:
//
//	go run sign.go OUTPUT
//
// The keys are a test's, and no release has them. The words of each notice are the fake's.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"

	"github.com/urnetwork/connect/releasesig"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "sign.go OUTPUT")
		os.Exit(64)
	}
	if err := sign(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func sign(output string) error {
	signer, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "a release's policy", Clock: sidecar.RealClock{}})
	if err != nil {
		return err
	}
	policy := signer.NewPolicy(1)
	if policy.Disclosure(sidecar.ListenersDisclosureId) == nil {
		return fmt.Errorf("the policy has no %s", sidecar.ListenersDisclosureId)
	}
	signed, err := signer.Sign(policy, computetest.FakePolicySignerBuilder)
	if err != nil {
		return err
	}
	builder, keys := signer.Keys().Builder, ""
	for _, key := range []struct {
		kind   string
		public []byte
	}{{releasesig.Ed25519Name, builder.Ed25519.Public().(ed25519.PublicKey)}, {releasesig.MlDsa87Name, builder.MlDsa87.PublicKey().Bytes()}} {
		keys += fmt.Sprintf("policy %s %s %s\n", key.kind, releasesig.KeyId(key.kind, key.public), base64.StdEncoding.EncodeToString(key.public))
	}
	for name, content := range map[string][]byte{
		"attest_policy_builder_keys.txt": []byte(keys), "compute-policy.json": signed.Document, "compute-policy.json.sig": signed.Signature,
	} {
		if err := os.WriteFile(filepath.Join(output, name), content, 0o644); err != nil {
			return err
		}
	}
	return nil
}
