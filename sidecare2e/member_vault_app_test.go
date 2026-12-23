//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"errors"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// Waits until app shows its member's vault. The app that decides a member's requests makes the vault by itself soon after
// it is admitted where none stands (RecordApprovals.AskVault), so a case that waits here knows where in the network's log
// the vault is.
func awaitMemberVaultOfApp(ctx context.Context, t testing.TB, name string, app *sdk.Sidecar) sidecar.Id {
	t.Helper()
	core, vaultId := app.Core(), sidecar.Id{}
	if err := s5Wait(ctx, func() error {
		auth := sidecar.NewRecordAuthView(core.ConfigFollower().Client().State())
		memberId, ok := auth.Member(core.Identity().SidecarId)
		if !ok {
			return errors.New("it has no member yet")
		}
		if vaultId, ok = auth.Vault(memberId); !ok {
			return errors.New("its member has no vault yet")
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: its member's vault: %v", name, err)
	}
	return vaultId
}
