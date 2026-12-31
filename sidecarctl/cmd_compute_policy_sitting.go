// `sidecarctl compute policy sitting|attach` (ATTEST-M12-02; DESIGN-COMPUTE §5.4; owner decisions 1199, 1200 and 1217):
// the two halves of a sitting that factury/release's compute-policy runs around its signature, on the release Mac and on
// the build machine. Neither holds a key.
//
//   - sitting <new dir> [--policy=<version.json>] [--projections=<file.json>] [--results=<file.json>]
//     [--tickets=<version>] [--revocation|--nightly] [--expires=<rfc3339>] [--staging] writes what a signer's keys are to sign into a new directory: the policy as <version>.json, once it is
//     signable (its form, its not_after and, for production, a production release's rules); the two files anyone can
//     work the picker's tags out again from (§40.12, D-PICK-8), a release's projections and a measurement's results, as
//     projections.json and results.json, held to the operator's registry of staging-only identifiers too; a batch of daily tickets
//     naming a policy version, one a day from the day after the sitting until the batch's expiry, at most 35 days on,
//     or, with --revocation, a first ticket starting at the sitting, or, with --nightly, the build machine's one ticket,
//     which starts at the sitting and lasts 72 hours; `statement`, the one text both keys sign, which lists the salted
//     hash of each; and `sitting.json`, each document's file and salt;
//   - attach <dir> [--store=<dir>] reads `statement.sigs`, both keys' lines over the statement in SHA256SUMS.sigs' form,
//     puts each document's signature together, checks each document under it as a device does, and only then writes
//     a .sig beside the policy and each of the picker's files and the batch, whole, into <store>/<batch id>/<yyyy-mm-dd>.bin. Again over
//     the same directory it changes nothing.

package main

import (
	"bytes"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/connect/releasesig"
	"github.com/urnetwork/sidecar"
)

const (
	// What both of a signer's keys sign, and their lines over it, as the release tool writes them.
	computePolicyStatementName     = "statement"
	computePolicyStatementSigsName = "statement.sigs"
	// The sitting's record.
	computePolicySittingName = "sitting.json"
	// An unsigned ticket's suffix, which no command that reads tickets takes.
	computePolicyUnsignedTicketSuffix = ".ticket"
)

// The commands' registration. It is the only change to the binary they need.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute policy sitting",
		usage:   "<new dir> [--policy=<version.json>] [--projections=<file.json>] [--results=<file.json>] [--tickets=<version>] [--revocation|--nightly] [--expires=<rfc3339>] " + computePolicyCloudEndorsementUsage + " [--staging]",
		summary: "Write what is to be signed for a compute policy, the picker's two public files and a batch of daily tickets, for factury/release's compute-policy to sign (§5.4).",
		run:     runComputePolicySitting,
	})
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute policy attach",
		usage:   "<sitting dir> [--store=<ticket store>]",
		summary: "Put a sitting's signatures together from the signed statement, check each as a device would, and write each file's .sig and the batch's tickets.",
		run:     runComputePolicyAttach,
	})
}

// `sidecarctl compute policy sitting`.
func runComputePolicySitting(args []string, out io.Writer) error {
	return runComputePolicySittingWithSettings(args, defaultComputePolicyCommandSettings(), out)
}

// `sidecarctl compute policy attach`.
func runComputePolicyAttach(args []string, out io.Writer) error {
	return runComputePolicyAttachWithSettings(args, defaultComputePolicyCommandSettings(), out)
}

// sitting.json.
type computePolicySitting struct {
	Staging bool `json:"staging"`
	// The policy's version, zero for a sitting of tickets alone.
	PolicyVersion uint64 `json:"policy_version"`
	// The batch's id, empty for a sitting without tickets.
	Batch string `json:"batch"`
	// In the statement's order.
	Documents []*computePolicySittingDocument `json:"documents"`
}

// A document of the sitting.
type computePolicySittingDocument struct {
	// Its path in the sitting's directory, with forward slashes.
	File string `json:"file"`
	// Its salt, in hexadecimal.
	Salt string `json:"salt"`
}

// The file of the picker's that name is in a sitting, <kind>.json.
func computePolicySittingTagFile(name string) (kind sidecar.ComputePolicyTagFile, tag bool) {
	for _, kind := range []sidecar.ComputePolicyTagFile{sidecar.ComputePolicyTagProjections, sidecar.ComputePolicyTagResults} {
		if name == string(kind)+".json" {
			return kind, true
		}
	}
	return "", false
}

// Parses sitting's command line and writes what is to be signed.
func runComputePolicySittingWithSettings(args []string, settings *computePolicyCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute policy sitting", flag.ContinueOnError)
	policyPath := flags.String("policy", "", "the policy to sign, as build wrote it")
	projectionsPath := flags.String("projections", "", "a release's projections to sign, as the harness bench wrote them")
	resultsPath := flags.String("results", "", "a measurement's results to sign, as the harness bench wrote them")
	ticketsVersion := flags.Uint64("tickets", 0, "make a batch of tickets that require this policy version")
	revocation := flags.Bool("revocation", false, "a revocation's batch, whose first ticket starts at the sitting")
	nightly := flags.Bool("nightly", false, "the build machine's batch: one ticket, from the sitting for 72 hours")
	expiresText := flags.String("expires", "", "the batch's expiry, RFC 3339; 35 days after the sitting by default, and at most")
	staging := flags.Bool("staging", false, "the staging policy and its tickets")
	endorsements := computePolicyCloudEndorsementFlag(flags)
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if settings, err = endorsements.read(settings); err != nil {
		return err
	}
	directory, err := computePolicyOnePath(positionals, "the sitting's new directory")
	if err != nil {
		return err
	}
	tags := *projectionsPath != "" || *resultsPath != ""
	if *policyPath == "" && *ticketsVersion == 0 && !tags {
		return sidecarctlUsageErrorf("name --policy, --projections, --results or --tickets")
	}
	if tags && *staging {
		return sidecarctlUsageErrorf("--projections and --results are a release's: they take no --staging")
	}
	if *ticketsVersion == 0 && (*revocation || *nightly || *expiresText != "") {
		return sidecarctlUsageErrorf("--revocation, --nightly and --expires are a batch's: name --tickets")
	}
	if *nightly && (*revocation || *expiresText != "") {
		return sidecarctlUsageErrorf("--nightly is one ticket from now for 72 hours: it takes no --revocation or --expires")
	}
	expires, err := parseComputePolicyInstant("expires", *expiresText)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(directory); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s exists, and nothing was written", directory)
	}
	sitting := &computePolicySitting{Staging: *staging, Documents: []*computePolicySittingDocument{}}
	documents := [][]byte{}
	builder := newComputePolicyCommandBuilder(settings, *staging)
	if *policyPath != "" || tags {
		if builder, err = newComputePolicyReleaseBuilder(settings, *staging); err != nil {
			return err
		}
	}
	if *policyPath != "" {
		document, err := readComputePolicyFile(*policyPath, "policy", settings.build.Attest.PolicyMaxByteCount)
		if err != nil {
			return err
		}
		policy, err := builder.CheckSignable(document)
		if err != nil {
			return err
		}
		if *ticketsVersion != 0 && *ticketsVersion != policy.Version {
			return sidecarctlUsageErrorf("--tickets=%d is not the version of this sitting's policy, %d", *ticketsVersion, policy.Version)
		}
		sitting.PolicyVersion = policy.Version
		sitting.Documents = append(sitting.Documents, &computePolicySittingDocument{File: sidecar.ComputePolicyFileName(policy.Version)})
		documents = append(documents, document)
		fmt.Fprintf(out, "policy version %d, sha256 %s, not_after %s\n", policy.Version, computePolicySha256(document), policy.NotAfter().Format(time.RFC3339))
	}
	for _, tag := range []struct {
		kind sidecar.ComputePolicyTagFile
		path string
	}{{kind: sidecar.ComputePolicyTagProjections, path: *projectionsPath}, {kind: sidecar.ComputePolicyTagResults, path: *resultsPath}} {
		if tag.path == "" {
			continue
		}
		document, err := readComputePolicyFile(tag.path, string(tag.kind)+" file", settings.build.Attest.PolicyMaxByteCount)
		if err != nil {
			return err
		}
		if err := builder.CheckTagFile(tag.kind, document); err != nil {
			return err
		}
		sitting.Documents = append(sitting.Documents, &computePolicySittingDocument{File: string(tag.kind) + ".json"})
		documents = append(documents, document)
		fmt.Fprintf(out, "the picker's %s, sha256 %s\n", tag.kind, computePolicySha256(document))
	}
	if *ticketsVersion != 0 {
		batch, err := sidecar.NewComputeTicketBatchBuilder(&sidecar.ComputeTicketBatchBuilderArgs{
			Settings: settings.build,
			Clock:    settings.clock,
			Random:   settings.random,
		}).Build(&sidecar.ComputeTicketBatchArgs{PolicyVersion: *ticketsVersion, Expires: expires, Revocation: *revocation, Nightly: *nightly})
		if err != nil {
			return err
		}
		tickets, err := batch.Documents()
		if err != nil {
			return err
		}
		sitting.Batch = batch.Batch.Id.String()
		for i, ticket := range tickets {
			name := strings.TrimSuffix(sidecar.ComputePolicyTicketDayFileName(batch.Tickets[i].NotBefore), ".bin") + computePolicyUnsignedTicketSuffix
			sitting.Documents = append(sitting.Documents, &computePolicySittingDocument{File: "tickets/" + sitting.Batch + "/" + name})
			documents = append(documents, ticket)
		}
		kind := "batch"
		if batch.Revocation {
			kind = "revocation's batch"
		}
		first, last := batch.Tickets[0], batch.Tickets[len(batch.Tickets)-1]
		fmt.Fprintf(out, "%s %s: version %d, expires %s, %d tickets from %s to %s\n", kind, batch.Batch.Id, batch.PolicyVersion,
			batch.Batch.Expires.Format(time.RFC3339), len(tickets), first.NotBefore.Format(time.RFC3339), last.NotBefore.Format(time.RFC3339))
	}
	random := settings.random
	if random == nil {
		random = cryptorand.Reader
	}
	statement, salted, err := builder.Statement(random, documents...)
	if err != nil {
		return err
	}
	for i, document := range salted {
		sitting.Documents[i].Salt = hex.EncodeToString(document.Salt)
	}
	record, err := json.MarshalIndent(sitting, "", "  ")
	if err != nil {
		return err
	}

	// the whole sitting into a hidden directory renamed into place, so nothing signs half of it
	staged, err := os.MkdirTemp(filepath.Dir(directory), "."+filepath.Base(directory)+".*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staged)
	if err := os.Chmod(staged, computePolicyStoreDirectoryMode); err != nil {
		return err
	}
	for i, document := range documents {
		path := filepath.Join(staged, filepath.FromSlash(sitting.Documents[i].File))
		if err := os.MkdirAll(filepath.Dir(path), computePolicyStoreDirectoryMode); err != nil {
			return err
		}
		if err := createComputePolicyFile(path, document); err != nil {
			return err
		}
	}
	if err := createComputePolicyFile(filepath.Join(staged, computePolicySittingName), append(record, '\n')); err != nil {
		return err
	}
	if err := createComputePolicyFile(filepath.Join(staged, computePolicyStatementName), statement.Bytes()); err != nil {
		return err
	}
	if err := os.Rename(staged, directory); err != nil {
		return err
	}
	if err := syncComputePolicyDirectory(filepath.Dir(directory)); err != nil {
		return err
	}
	fmt.Fprintf(out, "to sign: %s, sha256 %s, under %s\n", filepath.Join(directory, computePolicyStatementName), computePolicySha256(statement.Bytes()), statement.Namespace)
	return nil
}

// The sitting's record in directory.
func readComputePolicySitting(directory string, settings *computePolicyCommandSettings) (*computePolicySitting, error) {
	data, err := readComputePolicyFile(filepath.Join(directory, computePolicySittingName), "sitting's record", settings.build.Attest.PolicyMaxByteCount)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	sitting := &computePolicySitting{}
	if err := decoder.Decode(sitting); err != nil {
		return nil, fmt.Errorf("the sitting's record does not read: %w", err)
	}
	for _, document := range sitting.Documents {
		if document == nil || !filepath.IsLocal(filepath.FromSlash(document.File)) {
			return nil, errors.New("the sitting's record names a file outside its directory")
		}
	}
	return sitting, nil
}

// Parses attach's command line, checks every document under its signature, and writes what verifies, all or nothing.
func runComputePolicyAttachWithSettings(args []string, settings *computePolicyCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute policy attach", flag.ContinueOnError)
	store := flags.String("store", "", "the store of unreleased tickets, where the batch's directory is written")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	directory, err := computePolicyOnePath(positionals, "the sitting's directory")
	if err != nil {
		return err
	}
	sitting, err := readComputePolicySitting(directory, settings)
	if err != nil {
		return err
	}
	var batchId sidecar.Id
	if sitting.Batch != "" {
		if *store == "" {
			return sidecarctlUsageErrorf("this sitting has a batch of tickets: name --store")
		}
		if err := computePolicyDirectory(*store, "ticket store"); err != nil {
			return err
		}
		if batchId, err = sidecar.ParseId(sitting.Batch); err != nil {
			return fmt.Errorf("the sitting's record names no batch: %w", err)
		}
	}
	statement, err := readComputePolicyFile(filepath.Join(directory, computePolicyStatementName), "statement", settings.build.Attest.SignatureMaxByteCount)
	if err != nil {
		return err
	}
	sigs, err := readComputePolicyFile(filepath.Join(directory, computePolicyStatementSigsName), "statement's signatures", releasesig.SigsMaxSize)
	if err != nil {
		return err
	}
	builder := newComputePolicyCommandBuilder(settings, sitting.Staging)
	var policy *sidecar.ComputePolicy
	names := []string{}
	files := [][]byte{}
	tagSignatures := map[string][]byte{}
	for _, entry := range sitting.Documents {
		salt, err := hex.DecodeString(entry.Salt)
		if err != nil {
			return fmt.Errorf("the salt of %s: %w", entry.File, err)
		}
		document, err := readComputePolicyFile(filepath.Join(directory, filepath.FromSlash(entry.File)), "document", settings.build.Attest.PolicyMaxByteCount)
		if err != nil {
			return err
		}
		signature := sidecar.ComputePolicySignatureText(statement, salt, sigs)
		if kind, tag := computePolicySittingTagFile(entry.File); tag {
			if err := builder.VerifyTagFile(kind, document, signature); err != nil {
				return fmt.Errorf("the picker's %s do not verify as a reader verifies them, and nothing was written: %w", kind, err)
			}
			tagSignatures[entry.File+".sig"] = signature
			continue
		}
		if !strings.HasSuffix(entry.File, computePolicyUnsignedTicketSuffix) {
			if policy != nil {
				return errors.New("the sitting's record names two policies")
			}
			if policy, err = builder.Verify(document, signature); err != nil {
				return fmt.Errorf("version %d does not verify as a device verifies it, and nothing was written: %w", sitting.PolicyVersion, err)
			}
			if policy.Version != sitting.PolicyVersion || entry.File != sidecar.ComputePolicyFileName(policy.Version) {
				return fmt.Errorf("the policy is version %d, not the sitting's, and nothing was written", policy.Version)
			}
			continue
		}
		file, err := sidecar.ComputePolicyTicketSignedFile(document, signature)
		if err != nil {
			return err
		}
		ticket, err := builder.VerifyTicket(file)
		if err != nil {
			return fmt.Errorf("%s does not verify as a device verifies it, and nothing was written: %w", entry.File, err)
		}
		if sitting.Batch == "" || ticket.Batch.Id != batchId {
			return fmt.Errorf("%s is of another batch, and nothing was written", entry.File)
		}
		names = append(names, sidecar.ComputePolicyTicketDayFileName(ticket.NotBefore))
		files = append(files, file)
	}
	if (policy == nil) != (sitting.PolicyVersion == 0) || (len(files) == 0) != (sitting.Batch == "") {
		return errors.New("the sitting's documents are not those its record tells, and nothing was written")
	}
	if policy != nil {
		signaturePath := filepath.Join(directory, sidecar.ComputePolicySignatureFileName(policy.Version))
		written, err := putComputePolicyFile(signaturePath, policy.Signature())
		if err != nil {
			return err
		}
		if written {
			fmt.Fprintf(out, "signed version %d by %s into %s\n", policy.Version, computePolicySignerText(policy.Signer()), signaturePath)
		} else {
			fmt.Fprintf(out, "%s already holds this signature\n", signaturePath)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(tagSignatures)) {
		signaturePath := filepath.Join(directory, name)
		written, err := putComputePolicyFile(signaturePath, tagSignatures[name])
		if err != nil {
			return err
		}
		if written {
			fmt.Fprintf(out, "signed %s into %s\n", strings.TrimSuffix(name, ".sig"), signaturePath)
		} else {
			fmt.Fprintf(out, "%s already holds this signature\n", signaturePath)
		}
	}
	if sitting.Batch != "" {
		// the store's directory of the batch is named by its id's one text
		return putComputePolicyBatch(*store, batchId.String(), names, files, out)
	}
	return nil
}

// Writes a batch's files whole into store, through a hidden directory renamed into place, so release never reads half of
// it. A batch the store holds already is left as it is: release may have taken tickets from it since.
func putComputePolicyBatch(store string, batchId string, names []string, files [][]byte, out io.Writer) error {
	batchDirectory := filepath.Join(store, batchId)
	if _, err := os.Lstat(batchDirectory); !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(out, "the store already holds batch %s\n", batchId)
		return nil
	}
	if sorted := slices.Compact(slices.Sorted(slices.Values(names))); len(sorted) != len(names) {
		return errors.New("the batch has two tickets for one day, and nothing was written")
	}
	staged, err := os.MkdirTemp(store, "."+batchId+".*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staged)
	if err := os.Chmod(staged, computePolicyStoreDirectoryMode); err != nil {
		return err
	}
	for i, file := range files {
		if err := createComputePolicyFile(filepath.Join(staged, names[i]), file); err != nil {
			return err
		}
	}
	if err := os.Rename(staged, batchDirectory); err != nil {
		return err
	}
	if err := syncComputePolicyDirectory(store); err != nil {
		return err
	}
	fmt.Fprintf(out, "wrote batch %s, %d tickets, into %s\n", batchId, len(files), batchDirectory)
	return nil
}
