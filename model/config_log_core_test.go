package model_test

// api's authorization log runs sidecar's shared sequencer core (storage-log-server, T31; D-TEAM-34, FI-34): a source
// scan refuses any create of a log position outside the core, and on T2 the shared store suite, the adopt suite
// (the signed-run and retry witnesses of FS-135 and FS-136) run on api's wrapper, model.ConfigLogSequencer, in the
// test environment, whose rows say whether a log is handed back; the admission rows run on it in ./api/
// (sidecart3.ConfigLogApi). config_log_model_localstack_test.go runs the store
// and adopt suites on T3's MinIO.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// T2's fake first cluster, one store a call.
func testConfigLogCoreCluster(t testing.TB) sidecar.BlobCluster {
	blobs := sidecartest.NewFakeBlobs(sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
	cluster, err := blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	return cluster
}

// The non-test sources under root that both call PutIfNoneMatch and build a key with ConfigEntryKey: in server none,
// since the core makes every create of a log position.
func testConfigLogEntryCreatesOutsideTheCore(t testing.TB, root string) []string {
	t.Helper()
	found := []string{}
	fileSet := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			name := entry.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "third_party") {
				return filepath.SkipDir
			}
			// a symlinked sibling repository is not server's
			if entry.Type()&fs.ModeSymlink != 0 {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			return err
		}
		// file-wide, since a create's key may come through a helper's argument
		puts, entryKeys := false, false
		ast.Inspect(file, func(node ast.Node) bool {
			if selector, ok := node.(*ast.SelectorExpr); ok {
				switch selector.Sel.Name {
				case "PutIfNoneMatch":
					puts = true
				case "ConfigEntryKey":
					entryKeys = true
				}
			}
			if identifier, ok := node.(*ast.Ident); ok && identifier.Name == "ConfigEntryKey" {
				entryKeys = true
			}
			return true
		})
		if puts && entryKeys {
			found = append(found, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestConfigLogSequencerRunsTheSidecarCore(t *testing.T) {
	// the scan finds the core's own creates, so it would find one here
	core := testConfigLogEntryCreatesOutsideTheCore(t, filepath.Join("..", "..", "sidecar"))
	if !slices.ContainsFunc(core, func(path string) bool { return filepath.Base(path) == "storage_log.go" }) {
		t.Fatalf("the scan misses the core's creates: %v", core)
	}
	if found := testConfigLogEntryCreatesOutsideTheCore(t, ".."); 0 < len(found) {
		t.Fatalf("log positions created outside the core: %v", found)
	}

	sequencer := model.NewConfigLogSequencer(testConfigLogCoreCluster(t), nil, nil)
	if sequencer.Core() == nil || sequencer.Core() != sequencer.Core() {
		t.Fatalf("the wrapper holds no single core")
	}

	t.Run("StoreSuite", func(t *testing.T) {
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			sidecartest.RunConfigLogStoreSuite(t, testConfigLogCoreCluster(t), func(clock sidecar.Clock, cluster sidecar.BlobCluster) sidecartest.ConfigLogSequencer {
				return sidecart3.ConfigLogApi()(clock, cluster)
			})
		})
	})
	t.Run("AdoptSuite", func(t *testing.T) {
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			sidecartest.RunConfigLogAdoptSuite(t, testConfigLogCoreCluster(t), testConfigLogCoreCluster(t), sidecart3.ConfigLogAdoptApi())
		})
	})
}
