// These guards add provenance custody without selecting the unresolved numeric
// tolerance or rewriting a historical scorer's eligibility interpretation.
package server

import (
	"strings"
	"testing"
)

// Every body has a single exact monitor owner; this migration creates only new
// functions and triggers and never updates previously stored evidence.
func TestCompetitionWorkCoverageMigrationIsAdditive(t *testing.T) {
	for _, forbidden := range []string{"CREATE OR REPLACE", "UPDATE competition_", "DELETE FROM", "ALTER TABLE", "minimum_page_coverage_ratio", "minimum_byte_coverage_ratio"} {
		if strings.Contains(competitionWorkCoverageMigration, forbidden) {
			t.Errorf("coverage migration mutates history or selects provisional policy: %s", forbidden)
		}
	}
	bodies := CompetitionWorkCoverageBodiesSql()
	if len(bodies) != 9 || strings.Count(competitionWorkCoverageMigration, "CREATE TRIGGER ") != 6 {
		t.Fatal("coverage function/trigger census differs from custody contract")
	}
	for name, body := range bodies {
		if strings.TrimSpace(body) == "" {
			t.Fatalf("empty coverage %s body", name)
		}
	}
}
