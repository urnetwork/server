package session

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// Each kind of credential counts under its own label, and only on a request
// the router marked.
func TestAccountCallsCountEachKindOfCredential(t *testing.T) {
	const route = "POST ^/synthetic/account-call$"
	PrepareAccountCallRoute(route)
	networkJwt := &ByJwt{NetworkId: server.NewId(), UserId: server.NewId()}
	clientId := server.NewId()
	deviceJwt := &ByJwt{NetworkId: networkJwt.NetworkId, UserId: networkJwt.UserId, ClientId: &clientId}

	marked := WithAccountCallRoute(context.Background(), route)
	for credential, clientSession := range map[string]*ClientSession{
		RequestCredentialSignIn: {ByJwt: networkJwt},
		RequestCredentialDevice: {ByJwt: deviceJwt},
		RequestCredentialApiKey: {ByJwt: networkJwt, ApiKeyAuthenticated: true},
		RequestCredentialOAuth:  {ByJwt: networkJwt, UnsignedIdentity: true},
	} {
		recordAccountCall(context.Background(), clientSession)
		if got := testutil.ToFloat64(Testing_AccountCalls(route, credential)); got != 0 {
			t.Fatalf("%s: an unmarked request counted %v times", credential, got)
		}
		recordAccountCall(marked, clientSession)
		if got := testutil.ToFloat64(Testing_AccountCalls(route, credential)); got != 1 {
			t.Fatalf("%s: a marked request counted %v times, want 1", credential, got)
		}
	}
	recordAccountCall(marked, &ClientSession{})
}
