// The competition switch: the tests that assert server main can be frozen now
// skip while it is off, and every round release still runs their check.
package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Skips a test's assertion that server main can be frozen now while no round
// is being prepared. A test calls it after its own checks of the freezing
// machinery, which keep running, and right before that assertion.
func skipUnlessCompetitionRoundPreparation(t *testing.T) {
	t.Helper()
	if !competitionRoundPreparationOpen {
		t.Skip(competitionRoundPreparationSwitch + " is off while the competition is closed: server main cannot be frozen, because the frozen source repositories lack quic-go and the evaluator base image pins golang 1.27.4 while go.mod requires 1.27.5. Both need a sealed evaluator release before the next round, and source-record and bootstrap-source refuse a round release until then")
	}
}

// The freezability check comes first, so an unfreezable server is refused
// whatever the switch says; a freezable one still needs the switch on, and a
// server without the evaluator base image definition cannot be frozen.
func TestRoundReleaseRequiresFreezableServerAndOpenCompetition(t *testing.T) {
	for _, fixture := range roundReleaseUnfreezableFixtures() {
		root, _ := roundReleaseRepositories(t, fixture)
		for _, open := range []bool{false, true} {
			err := requireRoundReleaseReady(t.Context(), filepath.Join(root, "server"), open)
			if err == nil || !strings.Contains(err.Error(), "cannot be frozen") || !strings.Contains(err.Error(), fixture.want) {
				t.Fatalf("%s open=%t: unfreezable server accepted: %v", fixture.name, open, err)
			}
		}
	}
	freezable := roundReleaseServerFixture{name: "freezable", module: "module module.example/server\n\ngo 1.23.0\n", dockerfile: roundReleaseDockerfile("1.23.0")}
	root, _ := roundReleaseRepositories(t, freezable)
	serverRoot := filepath.Join(root, "server")
	if err := requireRoundReleaseReady(t.Context(), serverRoot, true); err != nil {
		t.Fatalf("freezable server refused while a round is being prepared: %v", err)
	}
	if err := requireRoundReleaseReady(t.Context(), serverRoot, false); err == nil || !strings.Contains(err.Error(), competitionRoundPreparationSwitch) {
		t.Fatalf("closed competition accepted a round release: %v", err)
	}
	sourceTestGit(t, serverRoot, "rm", "--quiet", evaluatorBaseDockerfilePath)
	sourceTestGit(t, serverRoot, "commit", "--quiet", "--no-gpg-sign", "-m", "synthetic missing base image")
	if err := requireRoundReleaseReady(t.Context(), serverRoot, true); err == nil || !strings.Contains(err.Error(), "cannot be frozen") {
		t.Fatalf("server without an evaluator base image accepted: %v", err)
	}
}

// The real source-record follows the switch for a freezable server: it records
// the epoch only while a round is being prepared.
func TestSourceRecordFollowsCompetitionSwitch(t *testing.T) {
	freezable := roundReleaseServerFixture{name: "freezable", module: "module module.example/server\n\ngo 1.23.0\n", dockerfile: roundReleaseDockerfile("1.23.0")}
	root, manifestPath := roundReleaseRepositories(t, freezable)
	code, stdout, stderr := runRoundReleaseChild(t, "source-record", root, manifestPath)
	if competitionRoundPreparationOpen {
		if code != 0 || !strings.Contains(stdout, `"repositories"`) {
			t.Fatalf("open competition refused a freezable round release (exit %d): %q", code, roundReleaseTail(stderr))
		}
		return
	}
	if code != 1 || strings.Contains(stdout, `"repositories"`) || !strings.Contains(stderr, competitionRoundPreparationSwitch) {
		t.Fatalf("closed competition recorded a round release (exit %d): stdout=%q stderr=%q", code, stdout, roundReleaseTail(stderr))
	}
}
