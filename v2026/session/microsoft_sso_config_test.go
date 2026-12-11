package session

// The Microsoft audience is read from the vault on every sign-in
// (microsoft_jwt.go): a microsoft.yml delivered after the api started signs
// in at the next request instead of after a restart. All ids are synthetic.

import (
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Before the fix the first read's miss was kept for the life of the process,
// so every Microsoft identity token was refused as of the wrong audience.
func TestMicrosoftSsoClientIdsSeeVaultAddedAfterAMiss(t *testing.T) {
	t.Setenv("WARP_VAULT_HOME", t.TempDir())
	if clientIds := ssoClientIds(microsoftSsoClientIds); len(clientIds) != 0 {
		t.Fatalf("without microsoft.yml: audiences %v, want none", clientIds)
	}

	pop := server.Vault.PushSimpleResource("microsoft.yml", []byte("client_id: \"synthetic-microsoft-client\"\n"))
	defer pop()
	if clientIds := ssoClientIds(microsoftSsoClientIds); !slices.Equal(clientIds, []string{"synthetic-microsoft-client"}) {
		t.Fatalf("after microsoft.yml arrived: audiences %v, want [synthetic-microsoft-client]", clientIds)
	}
}
