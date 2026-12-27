// Gates every round release on the server checkout it is prepared from. The
// owner closed the competition on 2026-12-21 ("Skip while closed"): server
// main has moved past the frozen evaluator protocol, and a sealed evaluator
// release has to catch the protocol up before the next round.
package main

import (
	"context"
	"errors"
	"fmt"
	"go/version"
	"path/filepath"
	"regexp"

	"github.com/docopt/docopt-go"
	"golang.org/x/mod/modfile"
)

// Whether a competition round is being prepared. It is off while the
// competition is closed, because server main cannot be frozen under the
// current evaluator protocol:
//   - the frozen source repositories lack quic-go, which server's go.mod
//     requires through ../quic-go since 5b01105d9 (2026-11-21);
//   - the evaluator base image pins golang 1.27.4, and server's go.mod
//     requires 1.27.5 since 69b334a16 (2026-12-11).
//
// Both need a sealed evaluator release before the next round, and that release
// turns this on. While it is off, the tests that assert server main can be
// frozen now skip and name it. The round-release paths (source-record, which
// build-base.sh runs for every evaluator base image, and bootstrap-source,
// which opens a season) run the same freezability check whatever its value
// and refuse an unfreezable server checkout. While it is off they refuse a
// freezable one too, so no round is prepared with those tests skipped.
const competitionRoundPreparationOpen = false

// Names the switch in refusals and skips.
const competitionRoundPreparationSwitch = "competitionRoundPreparationOpen (connect/sim-latency/source_round_release.go)"

// Repository-relative; its digest-pinned golang image builds every frozen server.
const evaluatorBaseDockerfilePath = "connect/sim-latency/evaluator/container/Dockerfile.base"

var evaluatorGoImagePattern = regexp.MustCompile(`(?m)^ARG GO_IMAGE=golang:([0-9]+\.[0-9]+(?:\.[0-9]+)?)-[a-z0-9]+@sha256:[0-9a-f]{64}$`)

// Compares a server module's Go requirement, including a newer explicit
// toolchain line, with the digest-pinned golang image of the evaluator base.
// The image builds with GOTOOLCHAIN=local, so an older image cannot build it.
func evaluatorGoPinSupportsModule(moduleBytes, dockerfileBytes []byte) bool {
	module, err := modfile.Parse("go.mod", moduleBytes, nil)
	if err != nil || module.Go == nil {
		return false
	}
	match := evaluatorGoImagePattern.FindSubmatch(dockerfileBytes)
	if len(match) != 2 {
		return false
	}
	actual, required := "go"+string(match[1]), "go"+module.Go.Version
	if module.Toolchain != nil && version.Compare(module.Toolchain.Name, required) > 0 {
		required = module.Toolchain.Name
	}
	return version.IsValid(actual) && version.IsValid(required) && version.Compare(actual, required) >= 0
}

// A server commit can be frozen as a round's source when every required local
// module belongs to a frozen source repository, in both modes, and the
// evaluator base image at that commit pins a toolchain its go.mod accepts.
// Every input is read from the exact commit, never from a worktree.
func verifyServerCommitFreezable(ctx context.Context, serverRoot, commit string) error {
	for _, staging := range []bool{false, true} {
		if err := verifyFrozenSourceGraphForMode(ctx, serverRoot, commit, staging); err != nil {
			return err
		}
	}
	module, err := sourceGitBlobAtCommit(ctx, serverRoot, commit, "go.mod", defaultSourceEpochSettings().MaximumSourceConfigBytes)
	if err != nil {
		return err
	}
	dockerfile, err := sourceGitBlobAtCommit(ctx, serverRoot, commit, evaluatorBaseDockerfilePath, defaultSourceEpochSettings().MaximumSourceConfigBytes)
	if err != nil {
		return err
	}
	if !evaluatorGoPinSupportsModule(module, dockerfile) {
		return errors.New("the evaluator base image's golang toolchain is older than go.mod requires")
	}
	return nil
}

// Refuses to prepare a round release from the server checkout at serverRoot
// unless its exact head could itself be frozen and the competition is open.
// The freezability check runs before the switch is read, so preparing a round
// never skips it.
func requireRoundReleaseReady(ctx context.Context, serverRoot string, open bool) error {
	head, err := sourceGitText(ctx, serverRoot, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !sourceGitShaPattern.MatchString(head) {
		return fmt.Errorf("round release server checkout %s has no exact head: %v", serverRoot, err)
	}
	if err := verifyServerCommitFreezable(ctx, serverRoot, head); err != nil {
		return fmt.Errorf("server %s cannot be frozen, so no round release can be prepared from it until a sealed evaluator release catches the protocol up: %w", head, err)
	}
	if !open {
		return fmt.Errorf("the competition is closed: %s is off; the sealed evaluator release turns it on, and the tests that assert server main can be frozen then run again", competitionRoundPreparationSwitch)
	}
	return nil
}

// The explicit --repos-root, else the same discovery the source paths use. The
// discovered repository set is the same in both modes, so a command can read
// it before it knows its mode.
func roundReleaseRepositoriesRoot(opts docopt.Opts) (string, error) {
	if root := optString(opts, "--repos-root", ""); root != "" {
		return filepath.Abs(root)
	}
	return findRepositoriesRoot()
}
