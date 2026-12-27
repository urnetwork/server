package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A signed device starts a compute invoice only. The rail's bearer token
// and account details never become part of the device's reply.
func TestComputeInvoiceDoesNotGrantGeneralPayments(t *testing.T) {
	network, member, device := server.NewId(), server.NewId(), server.NewId()
	jwt := session.NewByJwt(network, member, "invoice", false, false).Client(server.NewId(), server.NewId())
	jwt.SetStrictExp(true)
	client := &session.ClientSession{ByJwt: jwt}
	caller := &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialSidecar, SidecarId: &device, NetworkId: network, MemberId: &member, Role: bridge.MemberRole_MEMBER_ROLE_OWNER}
	expires := time.Date(2027, time.January, 15, 1, 0, 0, 0, time.UTC)
	calls := 0
	var adjust func(*controller.CryptoPaymentIntentResult)
	setComputeApiRead(t, &computeApiInvoice, func(args *controller.CreateCryptoPaymentIntentArgs, session *session.ClientSession) (*controller.CryptoPaymentIntentResult, error) {
		calls++
		if args.ShowsRefundCode || args.Plan != "" || args.ItemId != "compute_credits" || args.Asset != "btc" || args.Quantity != 2 || session != client {
			t.Fatal("invoice arguments changed")
		}
		result := &controller.CryptoPaymentIntentResult{IntentId: "synthetic", StatusToken: "test-secret", RefundCode: "test-refund", Status: &controller.CryptoPaymentStatusResult{Status: "test-status"}, Network: "Bitcoin", NetworkWarning: "Bitcoin only", Memo: "memo", Uri: "bitcoin:example", NetworkName: "test-private", ItemId: args.ItemId, Asset: args.Asset, Quantity: 2, Address: "example", Amount: "0.01", ExpiresAt: &expires}
		if adjust != nil {
			adjust(result)
		}
		return result, nil
	})
	computeApiBindInvoice(client, caller)
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	route := mount.route("POST", "/compute/credits/crypto")
	valid := []byte(`{"asset":"btc","quantity":2}`)
	answer := route.Serve(t.Context(), caller, nil, valid)
	if answer.Status != 200 || strings.Contains(string(answer.Body), "test-") || strings.Contains(string(answer.Body), "status_token") || !json.Valid(answer.Body) {
		t.Fatalf("unsafe invoice reply %d", answer.Status)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(answer.Body, &fields) != nil || len(fields) != 10 {
		t.Fatal("the device needs only the ten approved display fields")
	}
	for _, name := range []string{"intent_id", "asset", "quantity", "network", "network_warning", "amount", "address", "memo", "uri", "expires_at"} {
		if fields[name] == nil {
			t.Errorf("missing display field %s", name)
		}
	}
	if string(fields["quantity"]) != "2" || string(fields["network"]) != `"Bitcoin"` || string(fields["network_warning"]) != `"Bitcoin only"` {
		t.Fatal("lost the issuer's exact quote context")
	}
	for _, bad := range []string{`{"quantity":2,"asset":"btc","shows_refund_code":true}`, `{"quantity":2,"asset":"btc","plan":"yearly"}`, `{"quantity":2,"asset":"btc","item_id":"data_1tib"}`, `{"quantity":2,"asset":"btc","quantity":3}`, `{"quantity":21,"asset":"btc"}`, `{"quantity":0,"asset":"btc"}`} {
		if route.Serve(t.Context(), caller, nil, []byte(bad)).Status != 400 {
			t.Error("accepted a non-compute invoice")
		}
	}
	if calls != 1 {
		t.Fatal("bad input reached the issuer")
	}
	invalid := []func(*controller.CryptoPaymentIntentResult){
		func(r *controller.CryptoPaymentIntentResult) { r.Quantity++ },
		func(r *controller.CryptoPaymentIntentResult) { r.Asset = "eth" },
		func(r *controller.CryptoPaymentIntentResult) { r.Network = "" },
		func(r *controller.CryptoPaymentIntentResult) { r.NetworkWarning = "" },
	}
	for _, adjust = range invalid {
		answer := route.Serve(t.Context(), caller, nil, valid)
		if answer.Status != 503 || strings.Contains(string(answer.Body), "test-") {
			t.Fatal("returned an incomplete or unmatched quote")
		}
	}
	adjust = nil
	caller.Role = bridge.MemberRole_MEMBER_ROLE_MEMBER
	if route.Serve(t.Context(), caller, nil, valid).Status != 403 {
		t.Fatal("retained a lost role")
	}
	caller.CryptoInvoice = nil
	caller.Role = bridge.MemberRole_MEMBER_ROLE_OWNER
	caller.NetworkId = server.NewId()
	computeApiBindInvoice(client, caller)
	if caller.CryptoInvoice != nil || calls != 1+len(invalid) || strictExpRoutes["POST /pay/crypto/intent"] {
		t.Fatal("a signed caller delegated another purchase")
	}
}

// Where the network keeps its own storage the owner's own sign-in starts the invoice, in the same reply and with the
// same checks, and nothing else does: no device, key, guest or member without the right.
func TestComputeInvoiceTakesThePersonsSignInWhereTheNetworkKeepsItsStorage(t *testing.T) {
	network, member, key := server.NewId(), server.NewId(), server.NewId()
	expires := time.Date(2027, time.January, 15, 1, 0, 0, 0, time.UTC)
	calls := 0
	setComputeApiRead(t, &computeApiInvoice, func(args *controller.CreateCryptoPaymentIntentArgs, session *session.ClientSession) (*controller.CryptoPaymentIntentResult, error) {
		calls++
		return &controller.CryptoPaymentIntentResult{IntentId: "synthetic", StatusToken: "test-secret", RefundCode: "test-refund", Network: "Bitcoin", NetworkWarning: "Bitcoin only", ItemId: args.ItemId, Asset: args.Asset, Quantity: args.Quantity, Address: "example", Amount: "0.01", ExpiresAt: &expires}, nil
	})
	route := (&computeApiMount{settings: DefaultComputeApiMountSettings()}).route("POST", "/compute/credits/crypto")
	for _, test := range []struct {
		name   string
		client func(client *session.ClientSession)
		caller func(caller *handler.ComputeApiCaller)
		status int
	}{
		{name: "the owner", status: 200},
		{name: "an API key", client: func(client *session.ClientSession) { client.ApiKeyAuthenticated = true }, caller: func(caller *handler.ComputeApiCaller) { caller.ApiKey = true }, status: 403},
		{name: "a key that the caller doesn't tell", client: func(client *session.ClientSession) { client.ApiKeyAuthenticated = true }, status: 503},
		{name: "a sign-in that a key made", client: func(client *session.ClientSession) { client.ByJwt.ApiKeyId = &key }, caller: func(caller *handler.ComputeApiCaller) { caller.ApiKey = true }, status: 403},
		{name: "a guest", client: func(client *session.ClientSession) { client.ByJwt.GuestMode = true }, status: 503},
		{name: "an identity nobody signed", client: func(client *session.ClientSession) { client.UnsignedIdentity = true }, status: 503},
		{name: "a member", caller: func(caller *handler.ComputeApiCaller) { caller.Role = bridge.MemberRole_MEMBER_ROLE_MEMBER }, status: 403},
		{name: "another network's", caller: func(caller *handler.ComputeApiCaller) { caller.NetworkId = server.NewId() }, status: 503},
		{name: "a device's token", client: func(client *session.ClientSession) {
			client.ByJwt = client.ByJwt.Client(server.NewId(), server.NewId())
		}, caller: func(caller *handler.ComputeApiCaller) {
			device := server.NewId()
			caller.Credential, caller.SidecarId, caller.MemberId = handler.ComputeApiCredentialSidecar, &device, nil
		}, status: 403},
		{name: "a device's token behind the owner's caller", client: func(client *session.ClientSession) {
			client.ByJwt = client.ByJwt.Client(server.NewId(), server.NewId())
		}, status: 503},
		{name: "a network whose storage is with us", caller: func(caller *handler.ComputeApiCaller) { caller.Community = false }, status: 403},
	} {
		client := &session.ClientSession{ByJwt: session.NewByJwt(network, member, "invoice", false, false)}
		caller := &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialNetwork, NetworkId: network, MemberId: &member, Role: bridge.MemberRole_MEMBER_ROLE_OWNER, Community: true, CommunityOwnerSignedIn: true}
		if test.client != nil {
			test.client(client)
		}
		if test.caller != nil {
			test.caller(caller)
		}
		calls = 0
		computeApiBindInvoice(client, caller)
		answer := route.Serve(t.Context(), caller, nil, []byte(`{"asset":"btc","quantity":2}`))
		if answer.Status != test.status || (calls == 1) != (test.status == 200) || strings.Contains(string(answer.Body), "test-") {
			t.Errorf("%s: %d %s after %d calls", test.name, answer.Status, answer.Body, calls)
		}
	}
}
