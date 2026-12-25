//go:build sidecar_localstack

// FS-98's and FS-124's CLI cases on T3 (CORE-M3-04): the builders sidecartest/fault/fs98.go registers and names, on
// T3's Nets, so every statement a host's Sidecar signs goes through server's real sequencer over the local stack's
// MinIO (config_log.go). The registered cases run under every rule their rows take; the named clauses run fixed.
//
// Each schedule adds real Sidecars, which on T3's Nets enroll through server's api and run on server's exchange by the
// Net's sidecar tier (sidecar_tier.go), and post what they sign through api's route to the network's log, server's
// sequencer (config_log.go). The log's half runs without the stack in server/api/fs98_db_test.go too. These need the
// log's tables, as the tier's world does: -tags 'sidecar_testhooks sidecar_pending sidecar_localstack'.

package sidecart3

import (
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/fault"
)

// FS-98's row by the CLI: a member's laptop revokes another of the member's devices.
func TestFs98CliOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-98", "cli", nil)
	})
}

// The Team case. Its named clauses run in server/api (fs98_team_db_test.go).
func TestFs98TeamOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-98", "team", nil)
	})
}

// The apps' two calls (sidecartest/fault/fs98_app.go). The part on the sdk's adapters is T4's.
func TestFs98AppHostOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-98", "app-host", nil)
	})
}

// FS-124's row by the apps' calls.
func TestFs124AppHostOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-124", "app-host", nil)
	})
}

func TestFs98CliMemberOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		Run(tb, fault.Fs98CliMember, nil)
	})
}

func TestFs98CliCompromiseOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		Run(tb, fault.Fs98CliCompromise, nil)
	})
}

func TestFs98CliProposalOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		Run(tb, fault.Fs98CliProposal, nil)
	})
}

func TestFs98CliProposalExpiresOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		Run(tb, fault.Fs98CliProposalExpires, nil)
	})
}

func TestFs124CliOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		RunRow(tb, "FS-124", "cli", nil)
	})
}

func TestFs124CliApprovalsOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		Run(tb, fault.Fs124CliApprovals, nil)
	})
}

func TestFs124CliCosignOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		Run(tb, fault.Fs124CliCosign, nil)
	})
}

func TestFs124CliRecoveryRotateOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		Run(tb, fault.Fs124CliRecoveryRotate, nil)
	})
}
