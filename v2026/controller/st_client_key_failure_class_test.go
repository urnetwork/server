package controller

// A ClientKey control that fails is counted under the class of its cause in
// urnetwork_connect_control_frame_failures_total{message="client_key"}. The
// connect ingress failed about a third of its ClientKey controls on
// 2026-12-07, all of them counted as `other`, so nothing told the causes
// apart.

import (
	"bytes"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
)

// Every cause a ClientKey failure may be counted under, and `other`.
var clientKeyFailureCausesForTest = []string{
	"invalid_message", "domain_mismatch", "canceled", "authority_unavailable",
	"cohort_refused", "authority_read", "signer_mismatch", "client_inactive",
	"lock_timeout", "history_conflict", "boundary_rollback", "history_bound",
	"store", "publish", "panic", "other",
}

// Runs one ClientKey control through the actual dispatch and returns the cause
// its failure was counted under, or "" when nothing was counted.
func clientKeyControlFailureCauseForTest(tb testing.TB, clientId server.Id, clientKey *protocol.ClientKey) string {
	tb.Helper()
	before := map[string]float64{}
	for _, cause := range clientKeyFailureCausesForTest {
		before[cause] = controlFrameFailureCount("client_key", cause)
	}
	frame, err := connect.ToFrame(clientKey, connect.DefaultProtocolVersion)
	if err != nil {
		tb.Fatal(err)
	}
	frames := []*protocol.Frame{frame}
	defer returnConnectControlFrames(frames)
	outFrames, err := ConnectControlFrames(tb.Context(), clientId, frames, connect.DefaultContractManagerSettings())
	returnConnectControlFrames(outFrames)
	if err == nil {
		tb.Fatal("the ClientKey control did not fail")
	}
	counted := ""
	for _, cause := range clientKeyFailureCausesForTest {
		if after := controlFrameFailureCount("client_key", cause); after != before[cause] {
			if counted != "" || after != before[cause]+1 {
				tb.Fatalf("one failure moved more than one cause: %s and %s", counted, cause)
			}
			counted = cause
		}
	}
	return counted
}

// The actual causes on the connect ingress, each through the real controller,
// model and chain reader: a client removed before its registration runs (a
// window client is retired seconds after it is minted), a key of another
// domain, a malformed key, an operator read that fails and one that names
// another signer.
func TestClientKeyControlFailureIsCountedUnderItsCause(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		fixture, credential, _ := newStClientKeyHistoryControllerFixture(tb)
		clientId := *credential.ClientId
		key := bytes.Repeat([]byte{9}, 32)

		check := func(name string, clientKey *protocol.ClientKey, want string) {
			if got := clientKeyControlFailureCauseForTest(tb, clientId, clientKey); got != want {
				tb.Errorf("%s: counted as %q, want %q", name, got, want)
			}
		}

		check("a key of another length", &protocol.ClientKey{PublicKey: key[:31]}, "invalid_message")
		foreign := bytes.Repeat([]byte{8}, 32)
		check("a key of another domain", &protocol.ClientKey{PublicKey: key, HistoryDomainHash: foreign}, "domain_mismatch")

		fixture.fault = "chain"
		check("an operator read that fails", &protocol.ClientKey{PublicKey: key}, "authority_read")
		fixture.fault = "root"
		check("an operator that names another signer", &protocol.ClientKey{PublicKey: key}, "signer_mismatch")
		fixture.fault = ""

		// removal deactivates the client, as RemoveNetworkClient does
		server.Tx(tb.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(tb.Context(), `UPDATE network_client SET active = false WHERE client_id = $1`, clientId))
		})
		check("a client removed before its registration ran", &protocol.ClientKey{PublicKey: key}, "client_inactive")
	})
}
