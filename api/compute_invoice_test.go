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
	setComputeApiRead(t, &computeApiInvoice, func(args *controller.CreateCryptoPaymentIntentArgs, session *session.ClientSession) (*controller.CryptoPaymentIntentResult, error) {
		calls++
		if args.Plan != "" || args.ItemId != "compute_credits" || args.Asset != "btc" || args.Quantity != 2 || session != client {
			t.Fatal("invoice arguments changed")
		}
		return &controller.CryptoPaymentIntentResult{IntentId: "synthetic", StatusToken: "test-secret", NetworkName: "test-private", ItemId: args.ItemId, Asset: args.Asset, Quantity: 2, Address: "example", Amount: "0.01", ExpiresAt: &expires}, nil
	})
	computeApiBindInvoice(client, caller)
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	route := mount.route("POST", "/compute/credits/crypto")
	valid := []byte(`{"asset":"btc","quantity":2}`)
	answer := route.Serve(t.Context(), caller, nil, valid)
	if answer.Status != 200 || strings.Contains(string(answer.Body), "test-") || strings.Contains(string(answer.Body), "status_token") || !json.Valid(answer.Body) {
		t.Fatalf("unsafe invoice reply %d", answer.Status)
	}
	for _, bad := range []string{`{"quantity":2,"asset":"btc","plan":"yearly"}`, `{"quantity":2,"asset":"btc","item_id":"data_1tib"}`, `{"quantity":2,"asset":"btc","quantity":3}`, `{"quantity":21,"asset":"btc"}`, `{"quantity":0,"asset":"btc"}`} {
		if route.Serve(t.Context(), caller, nil, []byte(bad)).Status != 400 {
			t.Error("accepted a non-compute invoice")
		}
	}
	caller.Role = bridge.MemberRole_MEMBER_ROLE_MEMBER
	if route.Serve(t.Context(), caller, nil, valid).Status != 403 {
		t.Fatal("retained a lost role")
	}
	caller.CryptoInvoice = nil
	caller.Role = bridge.MemberRole_MEMBER_ROLE_OWNER
	caller.NetworkId = server.NewId()
	computeApiBindInvoice(client, caller)
	if caller.CryptoInvoice != nil || calls != 1 || strictExpRoutes["POST /pay/crypto/intent"] {
		t.Fatal("a signed caller delegated another purchase")
	}
}
