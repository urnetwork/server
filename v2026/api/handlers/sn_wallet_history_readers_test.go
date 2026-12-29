package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/ss58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The wallet consent histories name an account's user and network and its
// payout wallet. Anyone who held a chain's head read them, with no sign-in.
// Now only the operator's monitor, with the operator secret, and an admitted
// validator, with its bearer and its validator class token, read them.
// Everyone else is answered 401, the network's own token included; a bearer
// that cannot be checked now is answered 503; and no answer may be cached
// (owner decision 53, 2026-12-12: "Sign-in like Q1 now").
func TestSnWalletHistoriesNeedSignIn(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer withStubOperatorIngestSecret("synthetic-operator-secret")()
		classKey := bytes.Repeat([]byte{0x5d}, 32)
		previousClass := verifyEvidenceValidatorClass
		verifyEvidenceValidatorClass = session.Testing_NewValidatorClassVerifier(classKey)
		defer func() { verifyEvidenceValidatorClass = previousClass }()

		// an admitted validator's client and bearer, and its network's own token
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "wallet-history-"+networkId.String(), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "validator", "wallet-history")
		byJwt := session.NewByJwt(networkId, userId, "wallet-history", false, false)
		bearer := byJwt.Client(deviceId, clientId).Testing_Sign()
		networkBearer := byJwt.Testing_Sign()
		now := server.NowUtc()
		classToken := func(clientId server.Id) string {
			token, err := session.Testing_SignValidatorClass(classKey, session.ValidatorClassClaims{
				ClientId: clientId, NetworkId: networkId, Hotkey: "aa", Activation: "bb",
				IssuedAt: now.Unix(), ExpiresAt: now.Add(4 * time.Minute).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			return token
		}

		type reader struct {
			name    string
			label   string
			headers map[string]string
		}
		refused := []reader{
			{name: "nobody"},
			{name: "a wrong operator secret", headers: map[string]string{"X-UR-Operator-Secret": "synthetic-guess"}},
			{name: "the network's own token", headers: map[string]string{"Authorization": "Bearer " + networkBearer}},
			{name: "a bearer without a class token", headers: map[string]string{"Authorization": "Bearer " + bearer}},
			{name: "a class token of another client", headers: map[string]string{"Authorization": "Bearer " + bearer, "X-UR-Validator-Class": classToken(server.NewId())}},
			{name: "a class token without its bearer", headers: map[string]string{"X-UR-Validator-Class": classToken(clientId)}},
		}
		monitor := reader{name: "the monitor", label: snWalletHistoryReaderOperator, headers: map[string]string{"X-UR-Operator-Secret": "synthetic-operator-secret"}}
		validator := reader{name: "an admitted validator", label: snWalletHistoryReaderValidator, headers: map[string]string{"Authorization": "Bearer " + bearer, "X-UR-Validator-Class": classToken(clientId)}}

		post := func(ctx context.Context, handler http.HandlerFunc, path string, args any, reader reader) *httptest.ResponseRecorder {
			body, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://operator.example"+path, bytes.NewReader(body))
			req.RemoteAddr = "192.0.2.61:4500"
			req.Header.Set("Content-Type", "application/json")
			for key, value := range reader.headers {
				req.Header.Set(key, value)
			}
			w := httptest.NewRecorder()
			handler(w, req)
			return w
		}
		counted := func(route string, label string) float64 {
			return testutil.ToFloat64(snWalletHistoryRequests.WithLabelValues(route, label))
		}

		// heads no stored chain ends at: an admitted reader is answered by the
		// controller, which keeps a missing history unavailable
		domain := protocol.ClientKeyHistoryDomain{ChainID: 945, GenesisHash: [32]byte{1}, Netuid: 521, Coordinator: common.Address{2}, SettlementVault: common.Address{3}, DeploymentIDHash: sha256.Sum256([]byte("wallet-history-test")), PolicyHash: [32]byte{4}, NoID: 1}
		head := [32]byte{0x77}
		hotkey, err := ss58.Encode([32]byte{0x31}, ss58.BittensorPrefix)
		if err != nil {
			t.Fatal(err)
		}
		for _, route := range []struct {
			route   string
			path    string
			handler http.HandlerFunc
			args    any
		}{
			{route: snWalletHistoryConsent, path: "/sn/wallet/consent/history", handler: SnWalletMappingHistory, args: controller.SnWalletMappingHistoryArgs{Domain: domain, ClientId: clientId, HeadHash: head, Generation: 1}},
			{route: snWalletHistoryNetworkConsent, path: "/sn/wallet/network-consent/history", handler: SnNetworkWalletMappingHistory, args: controller.SnNetworkWalletMappingHistoryArgs{Domain: domain, NetworkId: networkId, HeadHash: head, Generation: 1}},
			{route: snWalletHistoryHotkeyConsent, path: "/sn/wallet/hotkey-consent/history", handler: SnHotkeyWalletMappingHistory, args: controller.SnHotkeyWalletMappingHistoryArgs{HotkeySs58: hotkey, HeadHash: head, Generation: 1}},
			{route: snWalletHistoryHotkeyDelegation, path: "/sn/wallet/hotkey-delegation/history", handler: SnHotkeyNetworkDelegationHistory, args: controller.SnHotkeyNetworkDelegationHistoryArgs{Domain: domain, NetworkId: networkId, HeadHash: head, Generation: 1}},
		} {
			for _, refusedReader := range refused {
				before := counted(route.route, snWalletHistoryReaderNone)
				w := post(ctx, route.handler, route.path, route.args, refusedReader)
				if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "wallet mapping") {
					t.Fatalf("%s read %s: status %d, want 401; body=%q", refusedReader.name, route.path, w.Code, w.Body.String())
				}
				if cacheControl := w.Header().Get("Cache-Control"); cacheControl != "private, no-store" {
					t.Fatalf("%s was refused at %s with Cache-Control %q", refusedReader.name, route.path, cacheControl)
				}
				if got := counted(route.route, snWalletHistoryReaderNone) - before; got != 1 {
					t.Fatalf("%s at %s was counted %v times as none", refusedReader.name, route.path, got)
				}
			}
			for _, admitted := range []reader{monitor, validator} {
				before := counted(route.route, admitted.label)
				w := post(ctx, route.handler, route.path, route.args, admitted)
				if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), protocol.ErrWalletMappingUnavailable.Error()) {
					t.Fatalf("%s was not answered by the controller of %s: status %d; body=%q", admitted.name, route.path, w.Code, w.Body.String())
				}
				if cacheControl := w.Header().Get("Cache-Control"); cacheControl != "private, no-store" {
					t.Fatalf("%s read %s with Cache-Control %q", admitted.name, route.path, cacheControl)
				}
				if got := counted(route.route, admitted.label) - before; got != 1 {
					t.Fatalf("%s at %s was counted %v times as %s", admitted.name, route.path, got, admitted.label)
				}
			}

			// a validator's bearer that cannot be checked now is 503, never 401
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			before := counted(route.route, snWalletHistoryReaderUnchecked)
			if w := post(canceled, route.handler, route.path, route.args, validator); w.Code != http.StatusServiceUnavailable {
				t.Fatalf("an unchecked validator at %s: status %d, want 503; body=%q", route.path, w.Code, w.Body.String())
			}
			if got := counted(route.route, snWalletHistoryReaderUnchecked) - before; got != 1 {
				t.Fatalf("an unchecked validator at %s was counted %v times", route.path, got)
			}
		}
	})
}
