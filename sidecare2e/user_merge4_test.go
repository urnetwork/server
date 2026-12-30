//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-4 (QD-1522, QD-1530, QD-1583): a release reviewer compares the modules this checkout names with those its
// binaries hold. sidecar/check's TestTheReleaseResolvesTheSameSiblings carries the same module files through the
// release step itself, which needs the go command, and TestTheReleaseTakesSnBeforeServer reads the release's order. The
// case's baseline release by its seals (QD-1618) ended with the sim-latency competition (connect/sim-latency/README.md).

package sidecare2e

import (
	"debug/buildinfo"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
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
