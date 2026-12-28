package api

// §7.5's roles at the routes (TEAM-M6-03; D-TEAM-3).

import (
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// Every Network and AppAdmin route names its permission, and every entry names
// such a route: a new admin route fails here until it is mapped, and meanwhile
// asks the Owner's permission.
func TestEveryAdminRouteHasAPermission(t *testing.T) {
	served := map[string]bool{}
	for _, route := range Routes() {
		key := routeAccessKey(route)
		served[key] = true
		access, ok := routeAccessByRoute[key]
		if !ok || access != routeAccessNetwork && access != routeAccessAppAdmin {
			continue
		}
		if _, mapped := routePermissionByRoute[key]; !mapped {
			t.Errorf("%s administers the network and names no permission", key)
		}
	}
	for key, permission := range routePermissionByRoute {
		if !served[key] {
			t.Errorf("%s names permission %s and is no route", key, permission)
			continue
		}
		if access := routeAccessByRoute[key]; access != routeAccessNetwork && access != routeAccessAppAdmin {
			t.Errorf("%s names permission %s and is not an admin route (access %d)", key, permission, access)
		}
	}
	if routePermissionFor("POST /network/no-such-route") != model.RolePermissionOwner {
		t.Fatal("an unmapped route asks less than the Owner's permission")
	}
}

// An IT admin manages the proxies, a Billing admin handles payments and
// every member can set email preferences and read the network's name. Only the
// Owner can accept Embed terms.
func TestProxyEmbedPreferenceAndPaymentPermissions(t *testing.T) {
	want := map[model.RolePermission][]string{
		model.RolePermissionOwner: {
			"POST /network/embed/request",
			"POST /network/embed/accept",
		},
		model.RolePermissionDevices: {
			"POST /network/proxy/wg-config",
			"POST /network/proxy/openvpn-profile",
			"POST /network/proxy/openvpn-profile/revoke",
		},
		model.RolePermissionSelf: {
			"POST /preferences/set-epoch-earnings-email",
			"GET /network/name",
		},
		model.RolePermissionBilling: {
			"POST /compute/paygo",
			"POST /stripe/payment-intent",
			"POST /subscription/stripe/payment-sheet",
			"POST /subscription/stripe/trial-answer",
			"POST /pay/gamma/intent",
			"POST /pay/gift/gamma-intent",
			"GET /pay/gift/gamma-orders",
		},
	}
	for permission, routes := range want {
		for _, key := range routes {
			if got := routePermissionByRoute[key]; got != permission {
				t.Errorf("%s asks %q, want %q", key, got, permission)
			}
		}
	}
}

// What each right of a team's own role opens to a Member, beside what every Member has: whoever holds people lists,
// invites and removes, and reaches neither SCIM's queue nor the team's settings; policy, devices, keys and billing each
// open their own routes; and no right opens a route that asks for an Owner, for the members' roles or for the network's
// own settings.
func TestWhichRoutesEachRightOpens(t *testing.T) {
	rights := map[string]sidecar.MemberRights{
		"read": sidecar.MemberRightRead, "policy": sidecar.MemberRightPolicy, "devices": sidecar.MemberRightDevices,
		"people": sidecar.MemberRightPeople, "keys": sidecar.MemberRightKeys, "billing": sidecar.MemberRightBilling,
	}
	opens := func(rights sidecar.MemberRights, routeKey string) bool {
		access := model.NetworkMemberAccess{Role: model.NetworkMemberRoleMember, Rights: rights}
		return access.Permits(routePermissionFor(routeKey))
	}
	// every route here takes the one right beside read, and no other opens it
	for name, routeKeys := range map[string][]string{
		"people":  {"GET /network/members", "POST /network/member-invite", "GET /network/member-invites", "POST /network/member-invite-revoke", "POST /network/member-remove", "POST /network/member-suspend", "POST /network/member-restore"},
		"devices": {"POST /network/proxy/wg-config"},
		"keys":    {"POST /account/api-key", "GET /network/oauth-clients", "POST /network/oauth-clients"},
		"billing": {"POST /compute/paygo", "POST /stripe/payment-intent"},
	} {
		for _, routeKey := range routeKeys {
			for other, right := range rights {
				if opened := opens(right|sidecar.MemberRightRead, routeKey); opened != (other == name) {
					t.Errorf("%s opens %s: %t", other, routeKey, opened)
				}
			}
			if opens(0, routeKey) {
				t.Errorf("a Member without rights reaches %s", routeKey)
			}
		}
	}
	for routeKey, permission := range routePermissionByRoute {
		switch permission {
		case model.RolePermissionOwner, model.RolePermissionMembers, model.RolePermissionAdmin:
			if opens(sidecar.MemberRightsKnown, routeKey) {
				t.Errorf("rights alone open %s (%s)", routeKey, permission)
			}
		}
	}
	for _, routeKey := range []string{"GET /network/scim-changes", "GET /network/team-settings", "POST /network/scim-token"} {
		if opens(sidecar.MemberRightsKnown, routeKey) {
			t.Errorf("rights alone open %s", routeKey)
		}
	}
}

// Every admin route carries the role gate, and of the others only those that
// name what they ask of a team's member, each of them a route that is served.
func TestEveryAdminRouteHasTheRoleGate(t *testing.T) {
	members := 0
	for _, route := range applyRouteAccess(Routes()) {
		access := routeAccessFor(route)
		admin := access == routeAccessNetwork || access == routeAccessAppAdmin
		_, member := memberPermissionByRoute[routeAccessKey(route)]
		if admin && member {
			t.Errorf("%s is an admin route and names its permission twice", routeAccessKey(route))
		}
		if member {
			members += 1
		}
		if route.RequiresRolePermission() != (admin || member) {
			t.Errorf("%s (access %d): role gate %t", routeAccessKey(route), access, route.RequiresRolePermission())
		}
	}
	if members != len(memberPermissionByRoute) {
		t.Errorf("%d of the %d routes that ask a team's member are served", members, len(memberPermissionByRoute))
	}
}

// Each role against each permission, as §7.5's table gives them; every role
// holds the person's own account (QD-1716).
func TestEachRoleAgainstItsPermissions(t *testing.T) {
	want := map[model.NetworkMemberRole][]model.RolePermission{
		model.NetworkMemberRoleOwner: {
			model.RolePermissionOwner, model.RolePermissionMembers, model.RolePermissionPeople, model.RolePermissionAdmin, model.RolePermissionDevices,
			model.RolePermissionPolicy, model.RolePermissionKeys, model.RolePermissionOwnedTagKeys, model.RolePermissionOwnDevices,
			model.RolePermissionBilling, model.RolePermissionTeamCharges, model.RolePermissionRead, model.RolePermissionSelf,
			model.RolePermissionAccount,
		},
		model.NetworkMemberRoleAdmin: {
			model.RolePermissionMembers, model.RolePermissionPeople, model.RolePermissionAdmin, model.RolePermissionDevices, model.RolePermissionPolicy,
			model.RolePermissionKeys, model.RolePermissionOwnedTagKeys, model.RolePermissionOwnDevices, model.RolePermissionTeamCharges,
			model.RolePermissionRead, model.RolePermissionSelf, model.RolePermissionAccount,
		},
		model.NetworkMemberRoleNetworkAdmin: {
			model.RolePermissionPolicy, model.RolePermissionOwnedTagKeys, model.RolePermissionOwnDevices, model.RolePermissionRead,
			model.RolePermissionSelf, model.RolePermissionAccount,
		},
		model.NetworkMemberRoleItAdmin:      {model.RolePermissionDevices, model.RolePermissionOwnDevices, model.RolePermissionRead, model.RolePermissionSelf, model.RolePermissionAccount},
		model.NetworkMemberRoleBillingAdmin: {model.RolePermissionBilling, model.RolePermissionTeamCharges, model.RolePermissionOwnDevices, model.RolePermissionRead, model.RolePermissionSelf, model.RolePermissionAccount},
		model.NetworkMemberRoleAuditor:      {model.RolePermissionOwnDevices, model.RolePermissionRead, model.RolePermissionSelf, model.RolePermissionAccount},
		model.NetworkMemberRoleMember:       {model.RolePermissionOwnDevices, model.RolePermissionSelf, model.RolePermissionAccount},
	}
	for role, permissions := range want {
		held := map[model.RolePermission]bool{}
		for _, permission := range permissions {
			held[permission] = true
		}
		for _, permission := range model.RolePermissions {
			if (model.NetworkMemberAccess{Role: role}).Permits(permission) != held[permission] {
				t.Errorf("%s permits %s: %t, want %t", role, permission, (model.NetworkMemberAccess{Role: role}).Permits(permission), held[permission])
			}
		}
		// every person holds its own account in a team (QD-1716)
		if !(model.NetworkMemberAccess{Role: role}).Permits(model.RolePermissionAccount) {
			t.Errorf("%s does not hold the person's own account", role)
		}
	}
	if (model.NetworkMemberAccess{Role: "superuser"}).Permits(model.RolePermissionRead) {
		t.Fatal("a role this build does not know permits something")
	}
}

// §7.5's Member: own devices. Creating, listing and revoking auth keys ask own
// devices, which every role holds, so a Member's credential reaches the three
// routes and the auth key model narrows it to a key for its own devices and the
// keys it created; only an Owner and an Admin hold the keys permission any
// tagged or pre-approved key needs, and the network's every key to list and
// revoke; a Network admin holds keys for owned tags as well, for a tagged key
// of the tags it owns.
func TestEveryRoleReachesAnAuthKeyForItsOwnDevices(t *testing.T) {
	for _, routeKey := range []string{
		"POST /network/auth-keys", "GET /network/auth-keys", "POST /network/auth-key-revoke", "POST /network/auth-key-name",
	} {
		if permission := routePermissionFor(routeKey); permission != model.RolePermissionOwnDevices {
			t.Errorf("%s asks %s, not own devices", routeKey, permission)
		}
	}
	holds := map[model.NetworkMemberRole]struct {
		keys      bool
		ownedTags bool
	}{
		model.NetworkMemberRoleOwner:        {keys: true, ownedTags: true},
		model.NetworkMemberRoleAdmin:        {keys: true, ownedTags: true},
		model.NetworkMemberRoleNetworkAdmin: {keys: false, ownedTags: true},
		model.NetworkMemberRoleItAdmin:      {keys: false, ownedTags: false},
		model.NetworkMemberRoleBillingAdmin: {keys: false, ownedTags: false},
		model.NetworkMemberRoleAuditor:      {keys: false, ownedTags: false},
		model.NetworkMemberRoleMember:       {keys: false, ownedTags: false},
	}
	for role, want := range holds {
		if !(model.NetworkMemberAccess{Role: role}).Permits(model.RolePermissionOwnDevices) {
			t.Errorf("%s cannot make a key for its own devices", role)
		}
		if (model.NetworkMemberAccess{Role: role}).Permits(model.RolePermissionKeys) != want.keys {
			t.Errorf("%s holds keys: %t, want %t", role, (model.NetworkMemberAccess{Role: role}).Permits(model.RolePermissionKeys), want.keys)
		}
		if (model.NetworkMemberAccess{Role: role}).Permits(model.RolePermissionOwnedTagKeys) != want.ownedTags {
			t.Errorf("%s holds keys for owned tags: %t, want %t", role, (model.NetworkMemberAccess{Role: role}).Permits(model.RolePermissionOwnedTagKeys), want.ownedTags)
		}
	}
	for _, permission := range []model.RolePermission{model.RolePermissionOwnDevices, model.RolePermissionOwnedTagKeys} {
		if (model.NetworkMemberAccess{Role: "superuser"}).Permits(permission) {
			t.Fatalf("a role this build does not know holds %s", permission)
		}
	}
}

// A scope reaches own devices and keys for owned tags exactly where it reaches
// the keys, so moving the key routes from the keys to own devices changed no
// scoped credential's reach there, a personal network's API key and admin
// token among them: auth_keys and all reach all three, devices:core,
// policy:read and logs:read none.
func TestScopesReachOwnDevicesWhereTheyReachTheKeys(t *testing.T) {
	scopeSets := [][]string{
		nil,
		{},
		{model.ApiKeyScopeAll},
		{model.ApiKeyScopeDevicesCore},
		{model.ApiKeyScopeAuthKeys},
		{model.ApiKeyScopePolicyRead},
		{model.ApiKeyScopeLogsRead},
		{model.ApiKeyScopeDevicesCore, model.ApiKeyScopePolicyRead, model.ApiKeyScopeLogsRead},
		{model.ApiKeyScopeDevicesCore, model.ApiKeyScopeAuthKeys},
		{"not-a-scope"},
	}
	for _, scopes := range scopeSets {
		ownDevices := model.ScopesPermit(scopes, model.RolePermissionOwnDevices)
		ownedTags := model.ScopesPermit(scopes, model.RolePermissionOwnedTagKeys)
		keys := model.ScopesPermit(scopes, model.RolePermissionKeys)
		if ownDevices != keys || ownedTags != keys {
			t.Errorf("scopes %v reach own devices: %t, keys for owned tags: %t, the keys: %t", scopes, ownDevices, ownedTags, keys)
		}
	}
	if !model.ScopesPermit([]string{model.ApiKeyScopeAuthKeys}, model.RolePermissionOwnDevices) {
		t.Fatal("auth_keys does not reach own devices")
	}
	if model.ScopesPermit([]string{model.ApiKeyScopeDevicesCore}, model.RolePermissionOwnDevices) {
		t.Fatal("devices:core reaches own devices")
	}
	if !model.AccessAndScopesPermit(model.NetworkMemberAccess{Role: model.NetworkMemberRoleMember}, []string{model.ApiKeyScopeAuthKeys}, model.RolePermissionOwnDevices) {
		t.Fatal("a Member's auth_keys credential cannot make a key for its own devices")
	}
	if model.AccessAndScopesPermit(model.NetworkMemberAccess{Role: model.NetworkMemberRoleMember}, []string{model.ApiKeyScopeAll}, model.RolePermissionKeys) {
		t.Fatal("a Member's all credential reaches the keys")
	}
}

// An unmapped route asks the Owner's permission, which an Admin lacks.
func TestUnmappedRouteRefusedForAnAdmin(t *testing.T) {
	permission := routePermissionFor("POST /network/a-route-nobody-mapped")
	if (model.NetworkMemberAccess{Role: model.NetworkMemberRoleAdmin}).Permits(permission) {
		t.Fatalf("an Admin reaches an unmapped route (%s)", permission)
	}
	if !(model.NetworkMemberAccess{Role: model.NetworkMemberRoleOwner}).Permits(permission) {
		t.Fatalf("an Owner cannot reach an unmapped route (%s)", permission)
	}
}

// A scope never reaches past its creator's role: for every role, scope set and
// permission, the scoped credential permits only what the role does.
func TestScopeNeverExceedsTheCreatorsRole(t *testing.T) {
	roles := []model.NetworkMemberRole{
		model.NetworkMemberRoleOwner, model.NetworkMemberRoleAdmin, model.NetworkMemberRoleNetworkAdmin,
		model.NetworkMemberRoleItAdmin, model.NetworkMemberRoleBillingAdmin, model.NetworkMemberRoleAuditor, model.NetworkMemberRoleMember,
	}
	scopeSets := [][]string{
		nil,
		{},
		{model.ApiKeyScopeAll},
		{model.ApiKeyScopeDevicesCore},
		{model.ApiKeyScopeAuthKeys},
		{model.ApiKeyScopePolicyRead},
		{model.ApiKeyScopeLogsRead},
		{model.ApiKeyScopeAuthKeys, model.ApiKeyScopePolicyRead},
		{"not-a-scope"},
	}
	for _, role := range roles {
		for _, scopes := range scopeSets {
			for _, permission := range model.RolePermissions {
				if model.AccessAndScopesPermit(model.NetworkMemberAccess{Role: role}, scopes, permission) && !(model.NetworkMemberAccess{Role: role}).Permits(permission) {
					t.Errorf("%s with scopes %v reaches %s, past the role", role, scopes, permission)
				}
			}
		}
	}
	// a narrow scope cuts the role
	if model.AccessAndScopesPermit(model.NetworkMemberAccess{Role: model.NetworkMemberRoleOwner}, []string{model.ApiKeyScopePolicyRead}, model.RolePermissionKeys) {
		t.Fatal("policy:read reaches the keys")
	}
	if model.ScopesPermit([]string{}, model.RolePermissionRead) {
		t.Fatal("an empty scope list reaches something")
	}
	if model.ScopesPermit([]string{"not-a-scope"}, model.RolePermissionSelf) {
		t.Fatal("an unknown scope reaches something")
	}
}

// The spec lists the role gate's refusal, with the gate's own message.
func TestSpecListsRolePermissionRefused(t *testing.T) {
	spec := loadSpec(t)
	responses := asMap(asMap(spec.root["components"])["responses"])
	example, _ := asMap(asMap(asMap(responses["RolePermissionRefused"])["content"])["text/plain"])["example"].(string)
	if example != router.RolePermissionRefusedMessage {
		t.Fatalf("RolePermissionRefused example = %q, want the gate's message %q", example, router.RolePermissionRefusedMessage)
	}
	description, _ := asMap(spec.root["info"])["description"].(string)
	if !strings.Contains(description, "RolePermissionRefused") {
		t.Fatal("the spec's description does not say when RolePermissionRefused answers")
	}
}

// §21.16's two customer routes against every role, table-driven (ABUSE-M6-01): GET /abuse/cases to the read roles
// and POST /abuse/appeal to an Owner or an Admin alone.
func TestAbuseRoutesAgainstEachRole(t *testing.T) {
	routes := map[string]map[model.NetworkMemberRole]bool{
		"GET /abuse/cases": {
			model.NetworkMemberRoleOwner:        true,
			model.NetworkMemberRoleAdmin:        true,
			model.NetworkMemberRoleNetworkAdmin: true,
			model.NetworkMemberRoleItAdmin:      true,
			model.NetworkMemberRoleBillingAdmin: true,
			model.NetworkMemberRoleAuditor:      true,
			model.NetworkMemberRoleMember:       false,
		},
		"POST /abuse/appeal": {
			model.NetworkMemberRoleOwner:        true,
			model.NetworkMemberRoleAdmin:        true,
			model.NetworkMemberRoleNetworkAdmin: false,
			model.NetworkMemberRoleItAdmin:      false,
			model.NetworkMemberRoleBillingAdmin: false,
			model.NetworkMemberRoleAuditor:      false,
			model.NetworkMemberRoleMember:       false,
		},
	}
	for route, roleAllowed := range routes {
		permission, mapped := routePermissionByRoute[route]
		if !mapped {
			t.Fatalf("%s is not mapped", route)
		}
		for role, allowed := range roleAllowed {
			if (model.NetworkMemberAccess{Role: role}).Permits(permission) != allowed {
				t.Errorf("%s by %s: %t, want %t", route, role, (model.NetworkMemberAccess{Role: role}).Permits(permission), allowed)
			}
		}
	}
}
