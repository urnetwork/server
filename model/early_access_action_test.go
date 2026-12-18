// The action budget, guest upgrade boundary and address-free event schema.
package model

import (
	"os"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A guest token can be reissued with its flag cleared. A missing sign-in still
// refuses the network, and repeated requests cannot spend the leave budget.
func TestEarlyAccessGuestAndNetworkBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program := earlyAccessTestProgram()
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeDryRun)
		args := &EarlyAccessArgs{Program: program}
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateLegacyGuestNetwork(ctx, networkId, userId)
		guest := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
		settings := DefaultEarlyAccessActionSettings()
		settings.AttemptLimit = 1
		check := func(client *session.ClientSession, leave bool, want string) {
			t.Helper()
			result, err := changeEarlyAccess(args, client, leave, settings)
			if err != nil || result == nil || (result.Error != nil) != (want != "") || (result.Error != nil && result.Error.Code != want) {
				t.Fatalf("leave %t, want %q, got %+v, %v", leave, want, result, err)
			}
		}
		check(guest, false, "guest")
		check(guest, true, "guest")
		if GetNetworkEarlyAccess(ctx, networkId, program) != nil {
			t.Fatal("guest joined")
		}
		networkId, userId = server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "member", userId)
		member := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
		check(member, false, "")
		check(member, false, "rate_limited")
		check(member, true, "")
		check(member, true, "rate_limited")
		args.Program = "unknown"
		check(member, true, "closed")
		check(member, false, "closed")
		args.Program = program
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeOff)
		check(member, false, "closed")
	})
}

// No caller address is read or logged anywhere in either action.
func TestEarlyAccessActionsUseNoAddress(t *testing.T) {
	for _, path := range []string{"early_access_action.go", "../api/handlers/early_access_handlers.go", "../controller/early_access_controller.go", "early_access_model.go"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, pattern := range []string{"ClientIp", "ClientIP", "ClientAddress", "RemoteAddr", "Forwarded-For", ".IpAddress", "IpRateLimit", "RequestAddress"} {
			if strings.Contains(string(data), pattern) {
				t.Errorf("%s reads %s", path, pattern)
			}
		}
	}
}

// Every field is a required enum. Identifiers and extra keys are rejected.
func TestEarlyAccessClientEvents(t *testing.T) {
	cases := []struct {
		name, key string
		values    []string
	}{
		{name: "card_shown", key: "surface", values: []string{"install", "products", "app", "build"}},
		{name: "requested", key: "surface", values: []string{"install", "products", "app", "build"}},
		{name: "left", key: "from", values: []string{"waitlist", "beta"}},
		{name: "link_tapped", key: "platform", values: []string{"ios", "android", "desktop"}},
	}
	for _, c := range cases {
		name := "early_access." + c.name
		for _, value := range c.values {
			props := map[string]any{"program": "sidecar", c.key: value}
			if _, err := ValidateClientEvent(name, props); err != nil {
				t.Error(err)
			}
			props["network_id"] = server.NewId().String()
			if _, err := ValidateClientEvent(name, props); err == nil {
				t.Errorf("%s accepted an identifier", name)
			}
		}
		for _, props := range []map[string]any{{"program": "sidecar"}, {"program": "sidecar", c.key: "free text"}, {"program": "unknown", c.key: c.values[0]}} {
			if _, err := ValidateClientEvent(name, props); err == nil {
				t.Errorf("%s accepted %v", name, props)
			}
		}
	}
	if _, err := ValidateClientEvent("early_access.other", nil); err == nil {
		t.Error("unknown event accepted")
	}
}
