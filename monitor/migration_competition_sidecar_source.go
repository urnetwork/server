package monitor

import (
	"strings"

	"github.com/urnetwork/server"
)

// MG0's permissive step (server.competitionSidecarSourceMigration) replaces the
// source graph and source authorization bodies, which the competition custody
// pins by exact text. At the step's position, after every published migration,
// that custody is the epoch-three source recovery's: it carries the
// intake-first custody on through each later successor, none of which replaces
// either body. So the step retires that contract and republishes its whole
// custody with the two widened bodies.
//
// The step is pending until M0's Gn-out and its version follows its position
// (server/db_migrations_sidecar.go). While this binary does not link MG0 the
// version is zero: the source recovery contract is never retired and no
// successor is registered.
func competitionSidecarSourceArtifactQuery() string {
	registeredGraph, _ := server.CompetitionSourceRetirementBodiesSql()
	_, _, registeredSource := server.CompetitionTrustedInstrumentBodiesSql()
	widenedGraph, widenedSource := server.CompetitionSidecarSourceBodiesSql()
	query := competitionEpochThreeSourceRecoveryMigrationContract().query
	for _, bodies := range [][2]string{
		{registeredGraph, widenedGraph},
		{registeredSource, widenedSource},
	} {
		registered := snMainnetMigrationLiteral(bodies[0])
		if !strings.Contains(query, registered) {
			panic("the source recovery custody does not pin the registered source guard body")
		}
		query = strings.ReplaceAll(query, registered, snMainnetMigrationLiteral(bodies[1]))
	}
	return query
}

// The successor contract at the step's version, or none while the step is not
// registered: no initializer registers a zero-version contract.
func competitionSidecarSourceMigrationContracts() []snMainnetMigrationContract {
	version := server.CompetitionSidecarSourceMigrationVersion()
	if version < 1 {
		return nil
	}
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(version, "source guards of the ten live repositories or those ten with sidecar and operator-core, with retained source recovery custody",
			competitionSidecarSourceArtifactQuery()),
	}
}
