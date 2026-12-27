// `sidecarctl compute tags verify <projections|results> <file.json>` (DESIGN-COMPUTE §40.12, D-PICK-8): checks one of the
// two files anyone can work the picker's tags out again from, a release's projections and a measurement's results, and
// its .sig as a reader does, now. The harness bench writes both unsigned (sidecartest/conformance/harnessbench's
// TagPublication), and compute policy sitting and attach have them signed (cmd_compute_policy_sitting.go). None of it
// touches the policy: compute policy build's --tags takes a results file into one.

package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/urnetwork/sidecar"
)

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute tags verify",
		usage:   "<projections|results> <file.json>",
		summary: "Verify a published projections or results file and its .sig as a reader of this build's release keys does.",
		run:     runComputeTagsVerify,
	})
}

// `sidecarctl compute tags verify`.
func runComputeTagsVerify(args []string, out io.Writer) error {
	return runComputeTagsVerifyWithSettings(args, defaultComputePolicyCommandSettings(), out)
}

// The kind of file and its path from positionals.
func computeTagsFile(positionals []string) (sidecar.ComputePolicyTagFile, string, error) {
	if len(positionals) != 2 || positionals[1] == "" {
		return "", "", sidecarctlUsageErrorf("want projections or results and the file's path, got %q", positionals)
	}
	kind := sidecar.ComputePolicyTagFile(positionals[0])
	switch kind {
	case sidecar.ComputePolicyTagProjections, sidecar.ComputePolicyTagResults:
		return kind, positionals[1], nil
	}
	return "", "", sidecarctlUsageErrorf("want projections or results, got %q", positionals[0])
}

// Parses verify's command line and checks the file as a reader would.
func runComputeTagsVerifyWithSettings(args []string, settings *computePolicyCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute tags verify", flag.ContinueOnError)
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	kind, path, err := computeTagsFile(positionals)
	if err != nil {
		return err
	}
	document, err := readComputePolicyFile(path, string(kind)+" file", settings.build.Attest.PolicyMaxByteCount)
	if err != nil {
		return err
	}
	signature, err := readComputePolicyFile(path+".sig", string(kind)+" file's signature", settings.build.Attest.SignatureMaxByteCount)
	if err != nil {
		return err
	}
	if err := newComputePolicyCommandBuilder(settings, false).VerifyTagFile(kind, document, signature); err != nil {
		return fmt.Errorf("%s does not verify as a reader of this build's release keys verifies it: %w", path, err)
	}
	fmt.Fprintf(out, "the %s verify, sha256 %s\n", kind, computePolicySha256(document))
	return nil
}
