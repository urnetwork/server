// `sidecarctl compute policy build|verify|publish|status` (ATTEST-M12-02; DESIGN-COMPUTE §5.4, §14.10, D-ATTEST-2,
// D-ATTEST-8, D-ATTEST-9): the compute policy's pipeline, on the builder sidecar's root gives
// (sidecar/attest_policy_build.go). It signs nothing: the policy and its tickets are signed in factury/release (go run .
// compute-policy; owner decisions 1199, 1200 and 1217), by the keys that sign the apps' releases or by the build
// machine's own pair, and it runs these commands and those of cmd_compute_policy_sitting.go:
//
//   - build <out.json> [--previous=<version.json>] [--changes=<changes.json>] [--tags=<results.json>] [--version=<n>]
//     [--not-after=<rfc3339>] [--staging] writes a policy's canonical bytes into a new file from the policy before it,
//     verified under the .sig beside it as a device verifies it, and the sitting's change set and optional cumulative
//     picker measurements, refusing what the builder refuses (a version not above the last, a not_after past 90 days,
//     a profile with no review record, a disclosure whose fact changed without its version raised), and prints each
//     change and the bytes' SHA-256 for the owner to read before signing. A staging policy, a gated line's first home
//     (§4.7, §19.2), expires 7 days after it is built;
//   - verify <version.json|yyyy-mm-dd.bin> [--staging] runs the device's verifier over a policy and its .sig, or over a
//     day's ticket, now, and says who signed it;
//   - publish <version.json> [--tree=<dir>] [--release=<dir>] [--staging] puts it and its .sig, verified, into a
//     serving tree as <version>.json and <version>.json.sig, only above the tree's newest version, and into the
//     release's copy (sidecar/attest_policy_release/'s compute-policy.json, or compute-policy-staging.json), only above
//     the copy there, which a release then embeds;
//   - status <tree> [--store=<dir>] [--staging] prints the days to the newest policy's not_after and to the newest
//     ticket's horizon, sidecar.ComputePolicyHorizon's figures, which server/monitor pages on at 14 and 10 days, and in
//     lines of their own the instant remote work stops if nothing more is signed, and the one it stops at if nothing
//     more is published.
//
// Every check pins the release keys connect/releasesig holds and the build machine's, which sidecar's
// attest_policy_builder_keys.txt holds. No command reads a private key, none writes over a file it
// did not make but the release's copy, which it replaces only by a higher version, and each writes through a temporary
// file, so a reader never sees part of one. The freshness tickets' release is cmd_compute_policy_tickets.go's.
//
// A production sitting and publish hold the document to a production release's rules (sidecar's
// attest_policy_production_release.go; §5.4's codenames, D-TEEP-7; K-109; K-111): no string holds an entry of the
// operator's private registry of staging-only identifiers, named by UR_COMPUTE_POLICY_PRODUCTION_DENY_FILE as an
// absolute path independently of the policy being released; every display identity it names is one this build
// approves, none until a provider's agreement to be named is recorded, so a production sitting refuses every policy
// naming a provider until then; and each TEE provider's disclosure carries the external audit's pending line until
// the audit passes. Staging goes without them (Q-TEEP-8). The release corpus scan that reads the same registry over a
// release's strings is cmd_compute_policy_scan.go's.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/urnetwork/connect/releasesig"
	"github.com/urnetwork/sidecar"
)

// The commands' registration. It is the only change to the binary they need.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute policy build",
		usage:   "<out.json> [--previous=<version.json>] [--changes=<changes.json>] [--tags=<results.json>] [--version=<n>] [--not-after=<rfc3339>] " + computePolicyCloudEndorsementUsage + " [--staging]",
		summary: "Write a compute policy's canonical bytes from the verified policy before it and a sitting's change set, and print each change for review before it is signed (§5.4).",
		run:     runComputePolicyBuild,
	})
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute policy verify",
		usage:   "<version.json|yyyy-mm-dd.bin> [--staging]",
		summary: "Verify a compute policy and its .sig, or a day's ticket, as a device of this build verifies it.",
		run:     runComputePolicyVerify,
	})
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute policy publish",
		usage:   "<version.json> [--tree=<serving dir>] [--release=<attest_policy_release dir>] [--staging]",
		summary: "Put a verified compute policy into a serving tree as <version>.json and its .sig, and into the release's copy, each only above what is there.",
		run:     runComputePolicyPublish,
	})
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute policy status",
		usage:   "<serving dir> [--store=<ticket store>] [--staging]",
		summary: "Print the days to the newest compute policy's not_after and to the newest ticket's horizon, which the monitor pages on at 14 and 10 days (§14.7).",
		run:     runComputePolicyStatus,
	})
}

// How the pipeline's commands run. Tests replace the release keys, the clock and the random source.
type computePolicyCommandSettings struct {
	// The pipeline's: the format's limits, §5.4's bounds, the lifetimes and the status warnings.
	build *sidecar.ComputePolicyBuildSettings
	// The release keys every check pins: nil, this build's (connect/releasesig's ReleaseKeys); a test gives test keys.
	releaseKeys *releasesig.Keys
	// The build machine's keys, the same way: nil, this build's.
	builderKeys *releasesig.Keys
	clock       sidecar.Clock
	// The operator's registry of staging-only identifiers, required for production sign and publish and for the
	// release corpus scan: its absolute path, from UR_COMPUTE_POLICY_PRODUCTION_DENY_FILE.
	productionDenyFile string
	// The registry's bounds: 16 KiB, and 64 identifiers.
	productionDenyFileMaxByteCount   int
	productionDenyMaxIdentifierCount int
	// The display identities a production policy may name: this build's, sidecar.ComputePolicyProductionApprovedIdentities,
	// none until a provider's agreement to be named is recorded (K-109); a test gives synthetic ones.
	productionApproved []string
	// Whether the external audit of the code that checks the TEE has passed: this build's,
	// sidecar.ComputePolicyExternalAuditPassed, false until K-111 passes.
	externalAuditPassed bool
	// The release corpus scan's input bound: 256 MiB, the scanner's own bound on what it sends
	// (build/all/release-disclosure-corpus.py).
	scanMaxInputByteCount int64
	// How much of the scan's input one read takes: 64 KiB.
	scanReadByteCount int
	// What a ticket batch's id and a statement's salts are drawn from; nil, crypto/rand.
	random io.Reader
	// The clouds' launch endorsements that --cloud-endorsement named (cmd_compute_policy_endorsement.go).
	cloudEndorsements [][]byte
}

// The settings of a run. A caller changes its own copy.
func defaultComputePolicyCommandSettings() *computePolicyCommandSettings {
	return &computePolicyCommandSettings{
		build:                            sidecar.DefaultComputePolicyBuildSettings(),
		clock:                            sidecar.RealClock{},
		productionDenyFile:               os.Getenv(computePolicyProductionDenyFileEnv),
		productionDenyFileMaxByteCount:   16 * 1024,
		productionDenyMaxIdentifierCount: 64,
		productionApproved:               sidecar.ComputePolicyProductionApprovedIdentities(),
		externalAuditPassed:              sidecar.ComputePolicyExternalAuditPassed,
		scanMaxInputByteCount:            256 * 1024 * 1024,
		scanReadByteCount:                64 * 1024,
	}
}

// The local pipeline settings for the production or staging namespace.
func computePolicyCommandBuilderArgs(settings *computePolicyCommandSettings, staging bool) *sidecar.ComputePolicyBuilderArgs {
	return &sidecar.ComputePolicyBuilderArgs{
		Settings:    settings.build,
		Staging:     staging,
		ReleaseKeys: settings.releaseKeys,
		BuilderKeys: settings.builderKeys,
		Clock:       settings.clock,

		CloudEndorsements: settings.cloudEndorsements,
	}
}

// A builder over settings for the production policy or, with staging, the staging policy.
func newComputePolicyCommandBuilder(settings *computePolicyCommandSettings, staging bool) *sidecar.ComputePolicyBuilder {
	return sidecar.NewComputePolicyBuilder(computePolicyCommandBuilderArgs(settings, staging))
}

// The builder for a sitting and publish. Production needs the operator's registry before either can proceed, and holds
// the policy to a production release's rules: the registry, the approved display identities and the audit's line.
func newComputePolicyReleaseBuilder(settings *computePolicyCommandSettings, staging bool) (*sidecar.ComputePolicyBuilder, error) {
	args := computePolicyCommandBuilderArgs(settings, staging)
	if !staging {
		identifiers, err := readComputePolicyProductionDenyFile(settings)
		if err != nil {
			return nil, err
		}
		args.ProductionRelease = &sidecar.ComputePolicyProductionRelease{
			DenyIdentifiers:     identifiers,
			ApprovedIdentities:  slices.Clone(settings.productionApproved),
			ExternalAuditPassed: settings.externalAuditPassed,
		}
		if args.ProductionRelease.ApprovedIdentities == nil {
			// nil would take this build's list; the settings' own, empty, approves none
			args.ProductionRelease.ApprovedIdentities = []string{}
		}
	}
	return sidecar.NewComputePolicyBuilder(args), nil
}

// The file at path, refused past maxByteCount bytes unread beyond that.
func readComputePolicyFile(path string, what string, maxByteCount int) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("the %s does not open: %w", what, err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, int64(max(0, maxByteCount))+1))
	if err != nil {
		return nil, fmt.Errorf("the %s does not read: %w", what, err)
	}
	if maxByteCount < len(data) {
		return nil, fmt.Errorf("the %s at %s is past %d bytes", what, path, maxByteCount)
	}
	return data, nil
}

// The environment variable naming the operator's registry of staging-only identifiers.
const computePolicyProductionDenyFileEnv = "UR_COMPUTE_POLICY_PRODUCTION_DENY_FILE"

// Reads the operator's private registry, settings.productionDenyFile, as one UTF-8 identifier per LF or CRLF line,
// with an optional final newline, within the settings' bounds. The builder validates the identifiers. File errors
// omit the path and content.
func readComputePolicyProductionDenyFile(settings *computePolicyCommandSettings) ([]string, error) {
	path := settings.productionDenyFile
	if path == "" {
		return nil, fmt.Errorf("set %s to the operator's production policy deny file", computePolicyProductionDenyFileEnv)
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%s must name an absolute path", computePolicyProductionDenyFileEnv)
	}
	// Open nonblocking so a FIFO can be rejected using its descriptor even if the path changes.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("the production policy deny file must be a readable regular file")
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("the production policy deny file must be a readable regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(max(0, settings.productionDenyFileMaxByteCount))+1))
	if err != nil || settings.productionDenyFileMaxByteCount < len(data) {
		return nil, fmt.Errorf("the production policy deny file must be readable and at most %d bytes", settings.productionDenyFileMaxByteCount)
	}
	if !utf8.Valid(data) || bytes.HasPrefix(data, []byte("\ufeff")) {
		return nil, errors.New("the production policy deny file must use UTF-8 without a byte order mark")
	}
	lines := strings.ReplaceAll(string(data), "\r\n", "\n")
	identifiers := strings.Split(strings.TrimSuffix(lines, "\n"), "\n")
	if settings.productionDenyMaxIdentifierCount < len(identifiers) {
		return nil, fmt.Errorf("the production policy deny file must have at most %d identifiers", settings.productionDenyMaxIdentifierCount)
	}
	if slices.Contains(identifiers, "") {
		return nil, errors.New("the production policy deny file must contain a nonempty identifier on each line")
	}
	return identifiers, nil
}

// A policy document at path and its .sig beside it, verified as a device of builder's namespace verifies them now.
func readComputePolicyVerified(builder *sidecar.ComputePolicyBuilder, path string, settings *computePolicyCommandSettings) (*sidecar.ComputePolicy, error) {
	document, err := readComputePolicyFile(path, "policy", settings.build.Attest.PolicyMaxByteCount)
	if err != nil {
		return nil, err
	}
	return verifyComputePolicyFile(builder, path, document, settings)
}

// Verifies the already-read document with the signature beside path, using the device's checks.
func verifyComputePolicyFile(builder *sidecar.ComputePolicyBuilder, path string, document []byte, settings *computePolicyCommandSettings) (*sidecar.ComputePolicy, error) {
	signature, err := readComputePolicyFile(path+".sig", "policy's signature", settings.build.Attest.SignatureMaxByteCount)
	if err != nil {
		return nil, err
	}
	return builder.Verify(document, signature)
}

// An RFC 3339 instant from a flag's text, zero for none.
func parseComputePolicyInstant(flagName string, text string) (time.Time, error) {
	if text == "" {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, sidecarctlUsageErrorf("--%s=%q is not an RFC 3339 instant", flagName, text)
	}
	return at.UTC(), nil
}

// The SHA-256 of data, lowercase hex.
func computePolicySha256(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// A duration in days, to a tenth, as status and the commands print it.
func computePolicyDays(duration time.Duration) string {
	return fmt.Sprintf("%.1f days", duration.Hours()/24)
}

// Who signed, as the commands print it.
func computePolicySignerText(signer sidecar.ComputePolicySigner) string {
	whose := "release"
	if signer.Builder {
		whose = "build machine's"
	}
	return fmt.Sprintf("the %s keys ed25519 %s and ml-dsa-87 %s at %s under %s", whose, signer.Ed25519KeyId, signer.MlDsa87KeyId,
		signer.SignedAt.UTC().Format(time.RFC3339), signer.Namespace)
}

// Syncs a directory, so what was created, renamed or removed in it survives a crash.
func syncComputePolicyDirectory(directory string) error {
	file, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

// Writes data through a temporary file in path's directory, synced, and answers its name; the caller links or renames
// it into place and removes what is left.
func stageComputePolicyFile(path string, data []byte, mode fs.FileMode) (string, error) {
	staged, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return "", err
	}
	if _, err := staged.Write(data); err != nil {
		staged.Close()
		os.Remove(staged.Name())
		return "", err
	}
	if err := staged.Chmod(mode); err != nil {
		staged.Close()
		os.Remove(staged.Name())
		return "", err
	}
	if err := staged.Sync(); err != nil {
		staged.Close()
		os.Remove(staged.Name())
		return "", err
	}
	if err := staged.Close(); err != nil {
		os.Remove(staged.Name())
		return "", err
	}
	return staged.Name(), nil
}

// The permissions every file the pipeline writes takes: public files, read by the serving path and a release build.
const computePolicyFileMode fs.FileMode = 0o644

// Creates path with data, refusing one that exists: through a temporary file linked into place, so a failure leaves
// nothing and a reader never sees part of it.
func createComputePolicyFile(path string, data []byte) error {
	staged, err := stageComputePolicyFile(path, data, computePolicyFileMode)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	if err := os.Link(staged, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s exists, and nothing was written over it", path)
		}
		return err
	}
	return syncComputePolicyDirectory(filepath.Dir(path))
}

// Replaces path with data through a temporary file renamed over it, so a reader sees the old file or the new.
func replaceComputePolicyFile(path string, data []byte) error {
	staged, err := stageComputePolicyFile(path, data, computePolicyFileMode)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	if err := os.Rename(staged, path); err != nil {
		return err
	}
	return syncComputePolicyDirectory(filepath.Dir(path))
}

// Creates path with data where it is absent; where it holds data already, nothing is done; where it holds anything
// else, it is refused as a conflict, since one version has one document.
func putComputePolicyFile(path string, data []byte) (bool, error) {
	existing, err := os.ReadFile(path)
	switch {
	case err == nil && bytes.Equal(existing, data):
		return false, nil
	case err == nil:
		return false, fmt.Errorf("%s holds other bytes, and one version has one document: nothing was written over it", path)
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	return true, createComputePolicyFile(path, data)
}

// The versions a serving tree holds, by their files' names, highest first. The tree must be a directory.
func computePolicyTreeVersions(tree string) ([]uint64, error) {
	entries, err := os.ReadDir(tree)
	if err != nil {
		return nil, fmt.Errorf("the serving tree %s does not read: %w", tree, err)
	}
	versions := []uint64{}
	for _, entry := range entries {
		if version, ok := sidecar.ParseComputePolicyFileName(entry.Name()); ok && entry.Type().IsRegular() {
			versions = append(versions, version)
		}
	}
	slices.Sort(versions)
	slices.Reverse(versions)
	return versions, nil
}

// The newest policy in tree that verifies as builder's namespace verifies it, nil where none does, and a line for each
// version above it that did not.
func computePolicyTreeNewest(builder *sidecar.ComputePolicyBuilder, tree string, settings *computePolicyCommandSettings) (*sidecar.ComputePolicy, []string, error) {
	versions, err := computePolicyTreeVersions(tree)
	if err != nil {
		return nil, nil, err
	}
	refusals := []string{}
	for _, version := range versions {
		policy, err := readComputePolicyVerified(builder, filepath.Join(tree, sidecar.ComputePolicyFileName(version)), settings)
		if err == nil {
			return policy, refusals, nil
		}
		refusals = append(refusals, fmt.Sprintf("version %d in the tree does not verify: %s", version, err))
	}
	return nil, refusals, nil
}

// `sidecarctl compute policy build`.
func runComputePolicyBuild(args []string, out io.Writer) error {
	return runComputePolicyBuildWithSettings(args, defaultComputePolicyCommandSettings(), out)
}

// `sidecarctl compute policy verify`.
func runComputePolicyVerify(args []string, out io.Writer) error {
	return runComputePolicyVerifyWithSettings(args, defaultComputePolicyCommandSettings(), out)
}

// `sidecarctl compute policy publish`.
func runComputePolicyPublish(args []string, out io.Writer) error {
	return runComputePolicyPublishWithSettings(args, defaultComputePolicyCommandSettings(), out)
}

// `sidecarctl compute policy status`.
func runComputePolicyStatus(args []string, out io.Writer) error {
	return runComputePolicyStatusWithSettings(args, defaultComputePolicyCommandSettings(), out)
}

// One path from positionals: a usage error for any other count.
func computePolicyOnePath(positionals []string, what string) (string, error) {
	if len(positionals) != 1 || positionals[0] == "" {
		return "", sidecarctlUsageErrorf("want %s, got %q", what, positionals)
	}
	return positionals[0], nil
}

// The change set at path, nil for none.
func readComputePolicyChanges(path string, settings *computePolicyCommandSettings) (*sidecar.ComputePolicyChangeSet, error) {
	if path == "" {
		return nil, nil
	}
	data, err := readComputePolicyFile(path, "change set", settings.build.Attest.PolicyMaxByteCount)
	if err != nil {
		return nil, err
	}
	return sidecar.ParseComputePolicyChangeSet(data, settings.build)
}

// Prints a build for review before it is signed: its version, file, size and SHA-256, and each change.
func printComputePolicyBuild(out io.Writer, build *sidecar.ComputePolicyBuild, path string) {
	fmt.Fprintf(out, "built version %d into %s: %d bytes, sha256 %s\n", build.Policy.Version, path, len(build.Document), computePolicySha256(build.Document))
	for _, change := range build.Changes {
		fmt.Fprintf(out, "  %s\n", change)
	}
}

// Parses build's command line and writes the policy.
func runComputePolicyBuildWithSettings(args []string, settings *computePolicyCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute policy build", flag.ContinueOnError)
	previousPath := flags.String("previous", "", "the policy before it, <version>.json with its .sig beside it")
	changesPath := flags.String("changes", "", "the sitting's change set")
	tagsPath := flags.String("tags", "", "cumulative picker measurements from the held-out benchmark")
	version := flags.Uint64("version", 0, "the new version; the one after the previous by default")
	notAfterText := flags.String("not-after", "", "the new not_after, RFC 3339; 90 days after now by default, 7 for staging")
	staging := flags.Bool("staging", false, "the staging policy")
	endorsements := computePolicyCloudEndorsementFlag(flags)
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if settings, err = endorsements.read(settings); err != nil {
		return err
	}
	outPath, err := computePolicyOnePath(positionals, "the new policy's path")
	if err != nil {
		return err
	}
	notAfter, err := parseComputePolicyInstant("not-after", *notAfterText)
	if err != nil {
		return err
	}
	builder := newComputePolicyCommandBuilder(settings, *staging)
	var previous *sidecar.ComputePolicy
	if *previousPath != "" {
		previous, err = readComputePolicyVerified(builder, *previousPath, settings)
		if err != nil {
			return fmt.Errorf("the policy before it, %s, does not verify as a device verifies it: %w", *previousPath, err)
		}
	}
	changes, err := readComputePolicyChanges(*changesPath, settings)
	if err != nil {
		return err
	}
	if *tagsPath != "" {
		if changes == nil {
			changes = &sidecar.ComputePolicyChangeSet{}
		}
		if changes.Tags != nil {
			return errors.New("choose either --tags or the tags in --changes")
		}
		document, err := readComputePolicyFile(*tagsPath, "picker measurements", settings.build.Attest.PolicyMaxByteCount)
		if err != nil {
			return err
		}
		changes.Tags, err = sidecar.ParseTagResults(document, settings.build.Attest)
		if err != nil {
			return fmt.Errorf("invalid --tags: %w", err)
		}
	}
	build, err := builder.Build(&sidecar.ComputePolicyBuildArgs{Previous: previous, Version: *version, NotAfter: notAfter, Changes: changes})
	if err != nil {
		return err
	}
	if err := createComputePolicyFile(outPath, build.Document); err != nil {
		return err
	}
	printComputePolicyBuild(out, build, outPath)
	fmt.Fprintf(out, "it is not signed: read the changes, then run factury/release's compute-policy, which signs it\n")
	return nil
}

// Parses verify's command line and verifies the policy as a device would.
func runComputePolicyVerifyWithSettings(args []string, settings *computePolicyCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute policy verify", flag.ContinueOnError)
	staging := flags.Bool("staging", false, "verify as a staging or CI build does")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	documentPath, err := computePolicyOnePath(positionals, "the policy's or the day's ticket's path")
	if err != nil {
		return err
	}
	builder := newComputePolicyCommandBuilder(settings, *staging)
	if strings.HasSuffix(documentPath, ".bin") {
		return verifyComputePolicyTicketFile(builder, documentPath, settings, out)
	}
	policy, err := readComputePolicyVerified(builder, documentPath, settings)
	if err != nil {
		return fmt.Errorf("%s does not verify as a device of this build verifies it: %w", documentPath, err)
	}
	now := settings.clock.Now()
	profileCount := 0
	for _, provider := range policy.Providers {
		profileCount += len(provider.Profiles)
	}
	fmt.Fprintf(out, "version %d verifies, sha256 %s, signed by %s\n", policy.Version, computePolicySha256(policy.Document()), computePolicySignerText(policy.Signer()))
	fmt.Fprintf(out, "  not_after %s, %s from now\n", policy.NotAfter().Format(time.RFC3339), computePolicyDays(policy.NotAfter().Sub(now)))
	fmt.Fprintf(out, "  %d TEE providers with %d profiles, %d direct providers, %d disclosures, %d revoked profiles\n", len(policy.Providers), profileCount,
		len(policy.Direct.Providers), len(policy.Disclosures), len(policy.Revoked.Profiles))
	if !policy.Current(now) {
		return fmt.Errorf("version %d verifies but is past its not_after: a device refuses remote work under it", policy.Version)
	}
	return nil
}

// Verifies the ticket file at path as a device does, and prints what it says: whether a device would work under it now
// is the error, so a publisher that finds it served can leave it.
func verifyComputePolicyTicketFile(builder *sidecar.ComputePolicyBuilder, path string, settings *computePolicyCommandSettings, out io.Writer) error {
	file, err := readComputePolicyFile(path, "ticket", settings.build.Attest.TicketMaxByteCount)
	if err != nil {
		return err
	}
	ticket, err := builder.VerifyTicket(file)
	if err != nil {
		return fmt.Errorf("%s does not verify as a device of this build verifies it: %w", path, err)
	}
	fmt.Fprintf(out, "ticket for version %d from %s until %s, signed by %s\n", ticket.PolicyVersion, ticket.NotBefore.Format(time.RFC3339),
		ticket.NotAfter.Format(time.RFC3339), computePolicySignerText(ticket.Signer()))
	if !ticket.Current(settings.clock.Now(), settings.build.Attest) {
		return fmt.Errorf("%s verifies but is not current", path)
	}
	return nil
}

// Puts policy's document and signature into tree as <version>.json and its .sig, only above the tree's newest
// version, the same bytes again doing nothing; the signature goes first, so the document never stands without it.
func publishComputePolicyToTree(tree string, policy *sidecar.ComputePolicy, out io.Writer) error {
	versions, err := computePolicyTreeVersions(tree)
	if err != nil {
		return err
	}
	if 0 < len(versions) && policy.Version < versions[0] {
		return fmt.Errorf("version %d is not above the tree's newest, %d, and nothing was written", policy.Version, versions[0])
	}
	documentPath := filepath.Join(tree, sidecar.ComputePolicyFileName(policy.Version))
	signaturePath := filepath.Join(tree, sidecar.ComputePolicySignatureFileName(policy.Version))
	signatureWritten, err := putComputePolicyFile(signaturePath, policy.Signature())
	if err != nil {
		return err
	}
	documentWritten, err := putComputePolicyFile(documentPath, policy.Document())
	if err != nil {
		return err
	}
	if !signatureWritten && !documentWritten {
		fmt.Fprintf(out, "the tree already serves version %d as %s\n", policy.Version, documentPath)
		return nil
	}
	fmt.Fprintf(out, "published version %d into the tree as %s and its .sig\n", policy.Version, documentPath)
	return nil
}

// Puts policy into release, attest_policy_release/, as the release's copy, only above the copy there, which must
// itself verify: a copy this build does not take is a question for a person, never overwritten.
func publishComputePolicyToRelease(release string, builder *sidecar.ComputePolicyBuilder, policy *sidecar.ComputePolicy, settings *computePolicyCommandSettings, out io.Writer) error {
	if info, err := os.Stat(release); err != nil || !info.IsDir() {
		return fmt.Errorf("the release's copy's directory %s is not a directory", release)
	}
	documentName, signatureName := sidecar.ComputePolicyReleaseCopyNames(builder.Staging())
	documentPath := filepath.Join(release, documentName)
	signaturePath := filepath.Join(release, signatureName)
	_, documentErr := os.Stat(documentPath)
	_, signatureErr := os.Stat(signaturePath)
	switch {
	case errors.Is(documentErr, fs.ErrNotExist) && errors.Is(signatureErr, fs.ErrNotExist):
	case documentErr != nil || signatureErr != nil:
		return fmt.Errorf("the release's copy in %s is half there, which a release refuses: check why and remove it by hand", release)
	default:
		existing, err := readComputePolicyVerified(builder, documentPath, settings)
		if err != nil {
			return fmt.Errorf("the release's copy in %s does not verify, and nothing was written over it: check why and remove it by hand: %w", release, err)
		}
		switch {
		case policy.Version < existing.Version:
			return fmt.Errorf("version %d is older than the release's copy, version %d, and nothing was written", policy.Version, existing.Version)
		case policy.Version == existing.Version && bytes.Equal(policy.Document(), existing.Document()):
			fmt.Fprintf(out, "the release's copy is already version %d\n", policy.Version)
			return nil
		case policy.Version == existing.Version:
			return fmt.Errorf("the release's copy is version %d with other bytes, and one version has one document", policy.Version)
		}
	}
	if err := replaceComputePolicyFile(signaturePath, policy.Signature()); err != nil {
		return err
	}
	if err := replaceComputePolicyFile(documentPath, policy.Document()); err != nil {
		return err
	}
	fmt.Fprintf(out, "wrote version %d as the release's copy, %s and its .sig\n", policy.Version, documentPath)
	return nil
}

// Parses publish's command line and puts the verified policy where it names.
func runComputePolicyPublishWithSettings(args []string, settings *computePolicyCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute policy publish", flag.ContinueOnError)
	tree := flags.String("tree", "", "the serving tree, which holds <version>.json and tickets/")
	release := flags.String("release", "", "sidecar's attest_policy_release/, the copy a release embeds")
	staging := flags.Bool("staging", false, "the staging policy")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	documentPath, err := computePolicyOnePath(positionals, "the policy's path")
	if err != nil {
		return err
	}
	if *tree == "" && *release == "" {
		return sidecarctlUsageErrorf("name --tree, --release or both")
	}
	builder, err := newComputePolicyReleaseBuilder(settings, *staging)
	if err != nil {
		return err
	}
	document, err := readComputePolicyFile(documentPath, "policy", settings.build.Attest.PolicyMaxByteCount)
	if err != nil {
		return fmt.Errorf("%s does not verify as a device of this build verifies it, and nothing was published: %w", documentPath, err)
	}
	if _, err := builder.CheckProductionRelease(document); err != nil {
		return fmt.Errorf("the production release check refused publication, and nothing was published: %w", err)
	}
	policy, err := verifyComputePolicyFile(builder, documentPath, document, settings)
	if err != nil {
		return fmt.Errorf("%s does not verify as a device of this build verifies it, and nothing was published: %w", documentPath, err)
	}
	if !policy.Current(settings.clock.Now()) {
		return fmt.Errorf("version %d is past its not_after, and nothing was published", policy.Version)
	}
	if *tree != "" {
		if err := publishComputePolicyToTree(*tree, policy, out); err != nil {
			return err
		}
	}
	if *release != "" {
		if err := publishComputePolicyToRelease(*release, builder, policy, settings, out); err != nil {
			return err
		}
	}
	return nil
}

// Every ticket file under directory that verifies as builder's namespace verifies it, and a line for each that does
// not. Hidden names are a writer's temporary files, and are skipped.
func readComputePolicyTicketFiles(builder *sidecar.ComputePolicyBuilder, directory string, settings *computePolicyCommandSettings) ([]*computePolicyTicketFile, []string, error) {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return []*computePolicyTicketFile{}, []string{}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	tickets := []*computePolicyTicketFile{}
	refusals := []string{}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !entry.Type().IsRegular() || !strings.HasSuffix(name, ".bin") {
			continue
		}
		path := filepath.Join(directory, name)
		file, err := readComputePolicyFile(path, "ticket", settings.build.Attest.TicketMaxByteCount)
		if err == nil {
			var ticket *sidecar.ComputePolicyTicket
			if ticket, err = builder.VerifyTicket(file); err == nil {
				tickets = append(tickets, &computePolicyTicketFile{path: path, file: file, ticket: ticket})
				continue
			}
		}
		refusals = append(refusals, fmt.Sprintf("%s does not verify: %s", path, err))
	}
	return tickets, refusals, nil
}

// One ticket file read and verified: where it lies, its bytes and the ticket.
type computePolicyTicketFile struct {
	path   string
	file   []byte
	ticket *sidecar.ComputePolicyTicket
}

// Parses status's command line and prints the horizon.
func runComputePolicyStatusWithSettings(args []string, settings *computePolicyCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute policy status", flag.ContinueOnError)
	store := flags.String("store", "", "the ticket host's store of unreleased tickets")
	staging := flags.Bool("staging", false, "the staging policy's tree")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	tree, err := computePolicyOnePath(positionals, "the serving tree")
	if err != nil {
		return err
	}
	builder := newComputePolicyCommandBuilder(settings, *staging)
	now := settings.clock.Now()
	newest, refusals, err := computePolicyTreeNewest(builder, tree, settings)
	if err != nil {
		return err
	}
	released, ticketRefusals, err := readComputePolicyTicketFiles(builder, filepath.Join(tree, sidecar.ComputePolicyTicketDirectory), settings)
	if err != nil {
		return err
	}
	refusals = append(refusals, ticketRefusals...)
	unreleased := []*computePolicyTicketFile{}
	if *store != "" {
		storeTickets, storeRefusals, err := readComputePolicyStore(builder, *store, settings)
		if err != nil {
			return err
		}
		unreleased = storeTickets
		refusals = append(refusals, storeRefusals...)
	}
	tickets := []*sidecar.ComputePolicyTicket{}
	for _, entry := range slices.Concat(released, unreleased) {
		tickets = append(tickets, entry.ticket)
	}
	horizon := sidecar.NewComputePolicyHorizon(now, newest, tickets)
	pages := []string{}
	if newest == nil {
		fmt.Fprintf(out, "policy: none in %s verifies\n", tree)
	} else {
		fmt.Fprintf(out, "policy: version %d, not_after %s, %s left\n", newest.Version, newest.NotAfter().Format(time.RFC3339), computePolicyDays(horizon.PolicyLeft()))
	}
	if horizon.PolicyExpiring(settings.build) {
		pages = append(pages, fmt.Sprintf("the policy is within %s of its not_after, or past it: sign a new one with factury/release's compute-policy", computePolicyDays(settings.build.PolicyExpiryWarning)))
	}
	var current *sidecar.ComputePolicyTicket
	for _, entry := range released {
		if entry.ticket.Current(now, settings.build.Attest) && (current == nil || entry.ticket.NotBefore.After(current.NotBefore)) {
			current = entry.ticket
		}
	}
	if current == nil {
		fmt.Fprintf(out, "released: no ticket in %s is current\n", tree)
	} else {
		fmt.Fprintf(out, "released: the ticket from %s of batch %s, naming version %d, current until %s\n", current.NotBefore.Format(time.RFC3339),
			current.Batch.Id, current.PolicyVersion, computePolicyMinTimeText(current.NotAfter, current.Batch.Expires))
		fmt.Fprintf(out, "published until: %s\n", computePolicyMinTimeText(current.NotAfter, current.Batch.Expires))
	}
	if horizon.Ticket == nil {
		fmt.Fprintf(out, "ticket horizon: no signed ticket verifies\n")
	} else {
		batch := horizon.Ticket.Batch
		fmt.Fprintf(out, "ticket horizon: batch %s, signed %s, expires %s, %s left\n", batch.Id, batch.SignedAt.Format(time.RFC3339),
			batch.Expires.Format(time.RFC3339), computePolicyDays(horizon.TicketLeft()))
	}
	if horizon.TicketHorizonNear(settings.build) {
		if horizon.Ticket != nil && horizon.Ticket.Signer().Builder {
			pages = append(pages, fmt.Sprintf("the build machine's last ticket is within %s of its end, or past it: its nightly job is late", computePolicyDays(settings.build.NightlyTicketWarning)))
		} else {
			pages = append(pages, fmt.Sprintf("the newest signed ticket is within %s of its horizon, or past it: sign new tickets with factury/release's compute-policy", computePolicyDays(settings.build.TicketHorizonWarning)))
		}
	}
	if newest != nil && horizon.Ticket != nil {
		fmt.Fprintf(out, "due: %s\n", computePolicyMinTimeText(newest.NotAfter(), horizon.TicketHorizon()))
	}
	if *store != "" {
		fmt.Fprintf(out, "store: %d unreleased tickets\n", len(unreleased))
	}
	for _, page := range pages {
		fmt.Fprintf(out, "page: %s\n", page)
	}
	for _, refusal := range refusals {
		fmt.Fprintf(out, "refused: %s\n", refusal)
	}
	switch {
	case newest == nil:
		return errors.New("no policy in the tree verifies: devices fetching it take none")
	case horizon.PolicyLeft() <= 0:
		return fmt.Errorf("version %d is past its not_after: remote work has stopped", newest.Version)
	case horizon.Ticket == nil || horizon.TicketLeft() <= 0:
		return errors.New("no signed ticket carries remote work past now: remote work stops as the last released one ends")
	case 0 < len(refusals):
		return fmt.Errorf("%d files did not verify", len(refusals))
	}
	return nil
}

// The earlier of a and b, as the commands print an instant.
func computePolicyMinTimeText(a time.Time, b time.Time) string {
	if b.Before(a) {
		a = b
	}
	return a.Format(time.RFC3339)
}
