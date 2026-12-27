// The release's public Featured list (§43.14), before a release and between releases. feature-skills builds the next
// release's featured.json from the reviewed candidates, refusing each that fails a gate by the gate's name; review-skills
// is the daily offline review of the list that shipped. The release job supplies the archives, the default-branch
// inventory and the release scanners' reports. Neither command reads a member's imports, signs a policy, fetches a
// repository, or executes any file of one.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/urnetwork/sidecar"
)

// Registers both commands under their words.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute policy feature-skills",
		usage:   "<featured.json> --release=<version> --archives=<dir of <commit>.tar.gz> [--last=<featured.json>] < <reviewed candidates>",
		summary: "Hold each reviewed repository to the Featured gates, print each refusal by its gate, and write the release's list of the rest.",
		run:     runComputePolicyFeatureSkills,
	})
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute policy review-skills",
		usage:   "< <daily scan reports>",
		summary: "Compare the default branches with the release's Featured pins and queue public changes for review.",
		run:     runComputePolicyReviewSkills,
	})
}

// Runs feature-skills on the reviewed candidates of standard input.
func runComputePolicyFeatureSkills(args []string, out io.Writer) error {
	return featureSkills(args, os.Stdin, defaultComputePolicyCommandSettings(), out)
}

// Runs review-skills on the scan bundle of standard input, against the pins this binary was built with.
func runComputePolicyReviewSkills(args []string, out io.Writer) error {
	if len(args) != 0 {
		return sidecarctlUsageErrorf("review-skills reads the public scan bundle on standard input")
	}
	pins, err := sidecar.ProgramFeaturedSources()
	if err != nil {
		return err
	}
	settings := defaultComputePolicyCommandSettings()
	return reviewFeaturedSkills(os.Stdin, out, pins, settings)
}

// The whole of input, refused past the settings' bound.
func readFeaturedInput(input io.Reader, settings *computePolicyCommandSettings) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(input, settings.scanMaxInputByteCount+1))
	if err != nil || int64(len(data)) > settings.scanMaxInputByteCount {
		return nil, sidecar.ErrProgramFeaturedScan
	}
	return data, nil
}

// Prints the queue a person reviews, and nothing of it where any of the evidence is bad.
func reviewFeaturedSkills(input io.Reader, out io.Writer, pins []sidecar.ProgramFeaturedSource, settings *computePolicyCommandSettings) error {
	data, err := readFeaturedInput(input, settings)
	if err != nil {
		return err
	}
	queue, err := sidecar.ReviewProgramFeaturedSkills(data, pins, settings.clock.Now())
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(queue)
}

// Parses feature-skills' command line and writes the list of the candidates that pass. A refusal is an answer, printed
// for the release's reviewers, not a failure: the release goes on without that repository.
func featureSkills(args []string, input io.Reader, settings *computePolicyCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute policy feature-skills", flag.ContinueOnError)
	release := flags.String("release", "", "the release the list is part of")
	archives := flags.String("archives", "", "the folder of each candidate's archive at its pinned commit, <commit>.tar.gz")
	lastPath := flags.String("last", "", "the last release's featured.json")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	outPath, err := computePolicyOnePath(positionals, "the new list's path")
	if err != nil {
		return err
	}
	if *release == "" || *archives == "" {
		return sidecarctlUsageErrorf("feature-skills needs --release and --archives")
	}
	data, err := readFeaturedInput(input, settings)
	if err != nil {
		return err
	}
	// a misspelled field would lose a part of the review, so an unknown one is refused
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var candidates []*sidecar.ProgramFeaturedCandidate
	if err := decoder.Decode(&candidates); err != nil {
		return fmt.Errorf("the reviewed candidates don't read: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("the reviewed candidates are one list")
	}
	var last []byte
	if *lastPath != "" {
		last, err = readComputePolicyFile(*lastPath, "last release's list", settings.build.Attest.PolicyMaxByteCount)
		if err != nil {
			return err
		}
	}
	build, err := sidecar.BuildProgramFeaturedRelease(context.Background(), &sidecar.ProgramFeaturedBuildArgs{
		Release: *release, Candidates: candidates, Last: last, Clock: settings.clock,
		Archive: func(ctx context.Context, repo string, commit string, limit int64) ([]byte, error) {
			return readComputePolicyFile(filepath.Join(*archives, commit+".tar.gz"), "archive of "+repo, int(limit))
		},
	})
	if err != nil {
		return err
	}
	if err := createComputePolicyFile(outPath, build.Json); err != nil {
		return err
	}
	for _, refusal := range build.Refused {
		fmt.Fprintf(out, "refused %s (%s) at the %s gate: %s\n", refusal.Name, refusal.Repo, refusal.Gate, refusal.Reason)
	}
	fmt.Fprintf(out, "%d bytes into %s, sha256 %s\n", len(build.Json), outPath, computePolicySha256(build.Json))
	return nil
}
