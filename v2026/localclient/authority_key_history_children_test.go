package localclient

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Through the local authority a child client's history read is refused as
// over HTTP, and the parent's own is answered as before.
func TestAuthorityKeyHistoryRefusesChildClients(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		owner, _ := authorityTestOwner(t, ctx)
		_, childClaims := authorityTestMint(t, ctx, owner)
		raw, err := owner.Get(ctx, owner.apiUrl+"/key/"+owner.clientId.String()+"/history", "")
		if err != nil {
			t.Fatal(err)
		}
		var history connect.GetClientKeyHistoryResult
		if json.Unmarshal(raw, &history) != nil {
			t.Fatal("local history schema changed")
		}
		if _, err := owner.Get(ctx, owner.apiUrl+"/key/"+childClaims.ClientId.String()+"/history", ""); err == nil || !strings.Contains(err.Error(), "404") {
			t.Fatalf("a child client's history was read through the local authority: %v", err)
		}
	})
}
