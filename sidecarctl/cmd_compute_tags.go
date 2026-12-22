// `sidecarctl compute tags sign|verify` (DESIGN-COMPUTE §40.12, D-PICK-8): the owner's signature on the two files
// anyone can work the picker's tags out again from, a release's projections and a measurement's results, which the
// harness bench writes unsigned (sidecartest/conformance/harnessbench's TagPublication):
//
//   - sign <projections|results> <file.json> --key=<name-cert.pub> signs the file with the compute-policy key as
//     compute policy sign signs a policy: on its holder's token through ssh-keygen, the certificate alone read here,
//     the file held to the operator's registry of staging-only identifiers first, since it is public, and what came
//     back checked as a reader checks it before <file.json>.sig is written;
//   - verify <projections|results> <file.json> checks a file and its .sig as a reader does, now.
//
// Neither touches the policy: a sitting takes a results file into one with compute policy build's --tags.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/urnetwork/sidecar"
)

// The commands' registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute tags sign",
		usage:   "<projections|results> <file.json> --key=<name-cert.pub>",
		summary: "Sign a release's projections or a measurement's results with the compute-policy key through ssh-keygen -Y sign, and check what came back as a reader would (§40.12).",
		run:     runComputeTagsSign,
	})
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute tags verify",
		usage:   "<projections|results> <file.json>",
		summary: "Verify a published projections or results file and its .sig as a reader of this build's release key does.",
		run:     runComputeTagsVerify,
	})
}

// `sidecarctl compute tags sign`.
func runComputeTagsSign(args []string, out io.Writer) error {
	return runComputeTagsSignWithSettings(args, defaultComputePolicyCommandSettings(), out)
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

// Parses sign's command line and writes the file's .sig.
func runComputeTagsSignWithSettings(args []string, settings *computePolicyCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute tags sign", flag.ContinueOnError)
	keyPath := flags.String("key", "", "the compute-policy key's OpenSSH certificate, <name>-cert.pub")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	kind, path, err := computeTagsFile(positionals)
	if err != nil {
		return err
	}
	builder, err := newComputePolicyReleaseBuilder(settings, false)
	if err != nil {
		return err
	}
	signaturePath := path + ".sig"
	if _, err := os.Stat(signaturePath); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s exists, and nothing was signed: remove it to sign again", signaturePath)
	}
	document, err := readComputePolicyFile(path, string(kind)+" file", settings.build.Attest.PolicyMaxByteCount)
	if err != nil {
		return err
	}
	if err := builder.CheckTagFile(kind, document); err != nil {
		return err
	}
	line, err := readComputePolicyCertificate(*keyPath, settings)
	if err != nil {
		return err
	}
	certificate, err := builder.Signer(line, settings.clock.Now())
	if err != nil {
		return err
	}
	signature, err := settings.sign(context.Background(), settings, *keyPath, builder.Namespace(), document)
	if err != nil {
		return err
	}
	if err := builder.VerifyTagFile(kind, document, signature, certificate); err != nil {
		return fmt.Errorf("what came back from signing does not verify, and nothing was written: %w", err)
	}
	if err := createComputePolicyFile(signaturePath, signature); err != nil {
		return err
	}
	fmt.Fprintf(out, "signed the %s, sha256 %s, by %s into %s\n", kind, computePolicySha256(document), certificate.KeyId, signaturePath)
	return nil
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
	if err := newComputePolicyCommandBuilder(settings, false).VerifyTagFile(kind, document, signature, nil); err != nil {
		return fmt.Errorf("%s does not verify as a reader of this build's release key verifies it: %w", path, err)
	}
	fmt.Fprintf(out, "the %s verify, sha256 %s\n", kind, computePolicySha256(document))
	return nil
}
