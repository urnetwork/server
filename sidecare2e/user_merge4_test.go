//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-4 (QD-1522, QD-1530, QD-1583, QD-1618): a release reviewer compares the modules this checkout names with those
// its binaries hold, and an operator asks for a baseline release by its seals. sidecar/check's
// TestTheReleaseResolvesTheSameSiblings carries the same module files through the release step itself, which needs the
// go command, and TestTheReleaseTakesSnBeforeServer reads the release's order.

package sidecare2e

import (
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

// Where one place that names or holds a shared module took it from: a version, or the path that replaces it.
type merge4Source struct {
	place  string
	module string
	source string
}

// The modules every module file and binary must share.
const (
	merge4QuicGo   = "github.com/urnetwork/quic-go"
	merge4Asm      = "github.com/segmentio/asm"
	merge4Protobuf = "google.golang.org/protobuf"
)

// See the file's comment.
func TestE2eUserMerge4(t *testing.T) {
	// it calls no service, so a run under chaos has nothing to cut (run.py's WITHOUT_FAULTS)
	reportUserCase(t, "MERGE-4", "default")
	finish := closeMerge1(t, "MERGE-4")

	// every module file, by its directory below the checkouts' top
	sources := []*merge4Source{}
	for _, module := range []string{"sidecar", "sidecar/cli", "sidecar/smtpproof", "sidecar/mlsinterop", "server"} {
		sources = append(sources, merge4ModuleFile(t, module)...)
	}
	// and the binaries built from them: the CLI people install, and this one, which holds the services
	urBinary := os.Getenv("UR_S5_NATIVE_BINARY")
	if urBinary == "" {
		t.Skip("set UR_S5_NATIVE_BINARY to the paired native ur binary")
	}
	ur, err := buildinfo.ReadFile(urBinary)
	if err != nil {
		t.Fatalf("read what the CLI was built from: %v", err)
	}
	services, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("this binary does not say what it was built from")
	}
	sources = append(sources, merge4Built("the CLI binary", "sidecar/cli", ur)...)
	sources = append(sources, merge4Built("the services' binary", "server", services)...)
	for _, finding := range merge4Findings(sources) {
		t.Error(finding)
	}
	for _, module := range []string{merge4QuicGo, merge4Asm, merge4Protobuf} {
		places := []string{}
		for _, source := range sources {
			if source.module == module {
				places = append(places, source.place)
			}
		}
		if !slices.Contains(places, "sidecar") || !slices.Contains(places, "sidecar/cli") || !slices.Contains(places, "the CLI binary") {
			t.Errorf("%s was found in %q alone", module, places)
		}
	}
	// any one that differs is named
	for index, source := range sources {
		changed := slices.Clone(sources)
		changed[index] = &merge4Source{place: source.place, module: source.module, source: source.source + "-changed"}
		if findings := merge4Findings(changed); len(findings) != 1 || !strings.Contains(findings[0], source.place) || !strings.Contains(findings[0], source.module) {
			t.Errorf("%s with another %s gave %q", source.place, source.module, findings)
		}
	}

	merge4Releases(t)
	finish()
}

// Requires every place to take each shared module from the one source the release allows.
func merge4Findings(sources []*merge4Source) (findings []string) {
	allowed := map[string]string{merge4QuicGo: "quic-go", merge4Asm: "v1.2.1", merge4Protobuf: "v1.36.12"}
	for _, source := range sources {
		if source.source != allowed[source.module] {
			findings = append(findings, fmt.Sprintf("%s takes %s from %s, want %s", source.place, source.module, source.source, allowed[source.module]))
		}
	}
	return findings
}

// What module's go.mod names of the shared modules, a replacement as its directory below the checkouts' top.
func merge4ModuleFile(t testing.TB, module string) (sources []*merge4Source) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(module), "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	file, err := modfile.Parse(module+"/go.mod", data, nil)
	if err != nil {
		t.Fatal(err)
	}
	replacements := map[string]string{}
	for _, replace := range file.Replace {
		replacements[replace.Old.Path] = path.Join(module, replace.New.Path)
	}
	for _, require := range file.Require {
		if !slices.Contains([]string{merge4QuicGo, merge4Asm, merge4Protobuf}, require.Mod.Path) {
			continue
		}
		source := require.Mod.Version
		if replacement, ok := replacements[require.Mod.Path]; ok {
			source = replacement
		}
		sources = append(sources, &merge4Source{place: module, module: require.Mod.Path, source: source})
	}
	if module == "sidecar" && (len(file.Tool) != 1 || file.Tool[0].Path != merge4Protobuf+"/cmd/protoc-gen-go") {
		t.Errorf("sidecar's generator is not the protobuf module's own: %+v", file.Tool)
	}
	return sources
}

// What a binary built in module holds of the shared modules.
func merge4Built(place string, module string, info *debug.BuildInfo) (sources []*merge4Source) {
	for _, dependency := range info.Deps {
		if !slices.Contains([]string{merge4QuicGo, merge4Asm, merge4Protobuf}, dependency.Path) {
			continue
		}
		source := dependency.Version
		if dependency.Replace != nil {
			source = path.Join(module, dependency.Replace.Path)
		}
		sources = append(sources, &merge4Source{place: place, module: dependency.Path, source: source})
	}
	return sources
}

// The operator's configuration of a release: its program and each of its files at a seal.
func merge4Configuration(t testing.TB, graph model.CompetitionSourceGraphPolicy, policy model.CompetitionG2VolumePolicy, coverage *model.CompetitionWorkCoveragePolicy,
	program string, seals map[string]string) []byte {
	t.Helper()
	const directory = "/opt/release.example/"
	pins := []map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(seals)) {
		pins = append(pins, map[string]string{"path": directory + name, "sha256": seals[name]})
	}
	configuration := map[string]any{
		"schema": 1, "kind": "sim-latency-round-baseline-preparation-config",
		"program": map[string]string{"path": directory + program, "sha256": strings.Repeat("ab", 32)}, "dependencies": pins,
	}
	if policy != model.CompetitionG2VolumePolicyLegacy {
		configuration["g2_volume_policy"] = policy
	}
	if coverage != nil {
		configuration["work_coverage_policy"] = coverage
	}
	if graph != model.CompetitionSourceGraphPolicyLegacy {
		configuration["source_graph_policy"] = graph
	}
	content, err := json.Marshal(configuration)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// Asks for each scoring policy's release of the ten repositories and of the twelve, as sealed and with one producer's
// seal replaced.
func merge4Releases(t testing.TB) {
	t.Helper()
	coverage := model.DefaultCompetitionWorkCoveragePolicy()
	for _, scoring := range []struct {
		name     string
		producer string
		policy   model.CompetitionG2VolumePolicy
		coverage *model.CompetitionWorkCoveragePolicy
	}{
		{name: "legacy", producer: "evaluator.sh", policy: model.CompetitionG2VolumePolicyLegacy},
		{name: "minimum work", producer: "evaluator-minimum-work.sh", policy: model.CompetitionG2VolumePolicyMinimumWork},
		{name: "work coverage", producer: "evaluator-work-coverage.sh", policy: model.CompetitionG2VolumePolicyMinimumWork, coverage: &coverage},
	} {
		program, seals, sidecarProgram, sidecarSeals, err := controller.Testing_RoundBaselinePreparationSeals(scoring.policy, scoring.coverage)
		if err != nil {
			t.Fatalf("%s: %v", scoring.name, err)
		}
		choose := func(graph model.CompetitionSourceGraphPolicy, program string, seals map[string]string) error {
			return controller.Testing_CheckRoundBaselinePreparationRelease(merge4Configuration(t, graph, scoring.policy, scoring.coverage, program, seals))
		}
		if err := choose(model.CompetitionSourceGraphPolicyLegacy, program, seals); err != nil {
			t.Errorf("%s: the historical release was refused: %v", scoring.name, err)
		}
		if seals[scoring.producer] == "" {
			t.Fatalf("%s: the historical release holds no %s", scoring.name, scoring.producer)
		}
		// another producer's bytes under the historical name
		replaced := maps.Clone(seals)
		replaced[scoring.producer] = strings.Repeat("cd", 32)
		if err := choose(model.CompetitionSourceGraphPolicyLegacy, program, replaced); err == nil || !strings.Contains(err.Error(), "sealed") {
			t.Errorf("%s: a replaced producer's seal was answered %v", scoring.name, err)
		}
		// the twelve's release waits for its qualification whatever the operator names: what the tree records, seals
		// made up for what it does not, or the replaced historical ones
		completed := maps.Clone(sidecarSeals)
		pendingCount := 0
		for name, seal := range completed {
			if seal == "" {
				completed[name] = strings.Repeat("ef", 32)
				pendingCount += 1
			}
		}
		if pendingCount == 0 {
			t.Errorf("%s: the release of the twelve records every seal, so it no longer waits for its qualification", scoring.name)
		}
		for _, chosen := range []struct {
			name    string
			program string
			seals   map[string]string
		}{
			{name: "as the tree records it", program: sidecarProgram, seals: sidecarSeals},
			{name: "with made-up seals", program: sidecarProgram, seals: completed},
			{name: "with the replaced historical seals", program: program, seals: replaced},
		} {
			if err := choose(model.CompetitionSourceGraphPolicySidecar, chosen.program, chosen.seals); err == nil || !strings.Contains(err.Error(), "not qualified") {
				t.Errorf("%s: the release of the twelve %s was answered %v", scoring.name, chosen.name, err)
			}
		}
	}
}
