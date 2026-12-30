// The UpdateReliabilities diagnosis judges the client windows by the server's
// own classification version and re-anchor interval, and never by the
// seven-day network window, which another task keeps.
package monitor

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A diagnosis of current client windows with a full re-anchor under way.
func taskReliabilityAnchorDiagnostic(reanchorDistance int) reliabilityTaskDiagnostic {
	windows := len(model.ClientLookbacks)
	return reliabilityTaskDiagnostic{
		phase:                     "full-anchor-insert",
		elapsedSeconds:            1500,
		activeQueries:             1,
		windowCount:               windows,
		currentVersionWindowCount: windows,
		tokenWindowCount:          windows,
		classificationGuard:       true,
		coveringIndexReady:        true,
		maxReanchorDistance:       reanchorDistance,
		maxReanchorLookbackIndex:  windows - 1,
	}
}

func TestTaskReliabilityDiagnosticFollowsTheServersReanchorInterval(t *testing.T) {
	interval := model.DefaultClientReliabilitySettings().ClientReanchorInterval
	blocks := int(interval / model.ReliabilityBlockDuration)
	if blocks <= 1 {
		t.Fatalf("client re-anchor interval = %s", interval)
	}
	scheduled := fmt.Sprintf("past the %d-block re-anchor interval of the client windows", blocks)

	due := finding{}
	applyReliabilityTaskDiagnostic(&due, taskReliabilityAnchorDiagnostic(blocks), nil)
	if !strings.Contains(due.mechanism, scheduled) || !strings.Contains(due.observed, "current_windows=false") {
		t.Fatalf("a client window at its interval: %s | %s", due.mechanism, due.observed)
	}

	early := finding{}
	applyReliabilityTaskDiagnostic(&early, taskReliabilityAnchorDiagnostic(blocks-1), nil)
	if strings.Contains(early.mechanism, "scheduled correction") || !strings.Contains(early.observed, "current_windows=true") {
		t.Fatalf("a client window short of its interval: %s | %s", early.mechanism, early.observed)
	}
	if strings.Contains(early.mechanism, "lacks the current classification version") {
		t.Fatalf("current markers read as outdated: %s", early.mechanism)
	}
}

func TestTaskReliabilityDiagnosticReadsTheServersClassificationVersion(t *testing.T) {
	version := strconv.Itoa(model.ReliabilityDegradedClassificationVersion)
	for name, query := range map[string]string{
		"client windows": reliabilityTaskDiagnosticQuery,
		"network window": networkReliabilityRebuildQuery,
	} {
		if !strings.Contains(query, "degraded_classification_version = "+version) {
			t.Errorf("%s: the query does not compare with classification version %s", name, version)
		}
	}
	if want := "WHERE lookback_index < " + strconv.Itoa(len(model.ClientLookbacks)); !strings.Contains(reliabilityTaskDiagnosticQuery, want) {
		t.Errorf("the diagnosis is not limited to the client windows: missing %q", want)
	}
}

// The query on the markers the server itself writes: every client window is
// current, and a network window past the client interval changes nothing.
func TestTaskReliabilityDiagnosticMarkersNative(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		model.UpdateClientReliabilityRunningCheckpointed(ctx, server.NowUtc())
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE client_reliability_running_window
				SET last_recompute_block = last_recompute_block - 1000,
					degraded_classification_write_token = gen_random_uuid()
				WHERE lookback_index = 1000
			`))
		})

		rows, err := (&egressSitePoolDatabaseSource{}).PostgreSQL(ctx, reliabilityTaskDiagnosticQuery)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("diagnostic rows = %v", rows)
		}
		diagnostic, err := parseReliabilityTaskDiagnostic(pgRow(rows[0]), &monitorConfig{})
		if err != nil {
			t.Fatal(err)
		}
		windows := len(model.ClientLookbacks)
		if diagnostic.windowCount != windows || diagnostic.currentVersionWindowCount != windows || diagnostic.tokenWindowCount != windows {
			t.Fatalf("client windows = %d, current = %d, with a token = %d, want %d each",
				diagnostic.windowCount, diagnostic.currentVersionWindowCount, diagnostic.tokenWindowCount, windows)
		}
		if windows <= diagnostic.maxReanchorLookbackIndex || reliabilityClientReanchorBlocks() <= diagnostic.maxReanchorDistance {
			t.Fatalf("the network window's age reached the diagnosis: lookback %d at %d blocks",
				diagnostic.maxReanchorLookbackIndex, diagnostic.maxReanchorDistance)
		}
	})
}
