package oauth

// Without the database: what `oauth client-delete` refuses and what its digest
// binds (client_delete.go).

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

func testClientDeletePlan(allow []server.Id, clients ...*ClientDeleteClient) *ClientDeletePlan {
	ids := []string{}
	for _, client := range clients {
		ids = append(ids, client.ClientId)
	}
	ids, allow = normalizeClientDeleteIds(ids, allow)
	plan := &ClientDeletePlan{
		Time:            time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC),
		ClientIds:       ids,
		AllowNetworkIds: allow,
		Clients:         clients,
	}
	decideClientDelete(plan)
	return plan
}

func testClientDeleteClient(clientId string, clientType string, uses ...*ClientDeleteUse) *ClientDeleteClient {
	return &ClientDeleteClient{
		ClientId:   clientId,
		Registered: true,
		ClientType: clientType,
		ClientName: "<img src=x onerror=alert(1)>",
		CreateTime: time.Date(2026, 12, 15, 12, 29, 47, 386831000, time.UTC),
		Uses:       uses,
	}
}

// A client whose consents, codes or refresh tokens belong only to allowed
// networks can be deleted; one row of any other network refuses the whole
// plan, revoked and expired refresh tokens included, and no digest is given.
func TestClientDeleteRefusesARowOfANetworkNotAllowed(t *testing.T) {
	tester := server.NewId()
	other := server.NewId()

	unused := testClientDeleteClient("urn_client_unused", ClientTypeDynamic)
	testerOnly := testClientDeleteClient(
		"https://kvdb.example/tester/mxss",
		ClientTypeCimd,
		&ClientDeleteUse{NetworkId: tester, Consents: 1, RefreshTokens: 3, OpenRefreshTokens: 0},
	)
	plan := testClientDeletePlan([]server.Id{tester}, unused, testerOnly)
	if len(plan.Refusals) != 0 || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(plan.Digest) {
		t.Fatal("a plan of unused and allowed clients", plan.Refusals, plan.Digest)
	}
	if !testerOnly.Uses[0].Allowed {
		t.Fatal("the allowed network's rows are not marked allowed")
	}

	for name, use := range map[string]*ClientDeleteUse{
		"consent":               {NetworkId: other, Consents: 1},
		"code":                  {NetworkId: other, Codes: 1},
		"open refresh token":    {NetworkId: other, RefreshTokens: 1, OpenRefreshTokens: 1},
		"revoked refresh token": {NetworkId: other, RefreshTokens: 1},
	} {
		shared := testClientDeleteClient(
			"urn_client_shared",
			ClientTypeDynamic,
			&ClientDeleteUse{NetworkId: tester, RefreshTokens: 1},
			use,
		)
		plan := testClientDeletePlan([]server.Id{tester}, unused, shared)
		if len(plan.Refusals) != 1 || plan.Digest != "" ||
			!strings.Contains(plan.Refusals[0], `"urn_client_shared"`) || !strings.Contains(plan.Refusals[0], other.String()) {
			t.Fatal("a client with a "+name+" of a network not allowed", plan.Refusals, plan.Digest)
		}
		if use.Allowed {
			t.Fatal("the other network's rows are marked allowed", name)
		}
	}

	// with no allowed network, any row refuses
	plan = testClientDeletePlan(nil, testerOnly)
	if len(plan.Refusals) != 1 || plan.Digest != "" {
		t.Fatal("a used client with no network allowed", plan.Refusals, plan.Digest)
	}
}

// URnetwork's own (preregistered) clients and ids that are not registered are
// refused, as are an empty list and a list over the bound.
func TestClientDeleteRefusesPreregisteredUnknownAndUnboundedLists(t *testing.T) {
	own := testClientDeleteClient("urn_client_claude", ClientTypePreregistered)
	plan := testClientDeletePlan(nil, own)
	if len(plan.Refusals) != 1 || !strings.Contains(plan.Refusals[0], "preregistered") || plan.Digest != "" {
		t.Fatal("a preregistered client", plan.Refusals)
	}

	unknown := &ClientDeleteClient{ClientId: "urn_client_typo", Uses: []*ClientDeleteUse{}}
	plan = testClientDeletePlan(nil, unknown)
	if len(plan.Refusals) != 1 || !strings.Contains(plan.Refusals[0], "not registered") || plan.Digest != "" {
		t.Fatal("an unknown client", plan.Refusals)
	}

	plan = testClientDeletePlan(nil)
	if len(plan.Refusals) != 1 || plan.Digest != "" {
		t.Fatal("no client", plan.Refusals)
	}

	clients := []*ClientDeleteClient{}
	for i := 0; i <= ClientDeleteMaxClients; i += 1 {
		clients = append(clients, testClientDeleteClient(server.NewId().String(), ClientTypeDynamic))
	}
	plan = testClientDeletePlan(nil, clients...)
	if len(plan.Refusals) != 1 || !strings.Contains(plan.Refusals[0], "at most") || plan.Digest != "" {
		t.Fatal("too many clients", plan.Refusals)
	}
}

// The digest binds the named ids, the allowed networks, each client's identity
// and its row counts per network, and not the open refresh tokens, which
// expiry moves without a write. Repeated or reordered ids give the same digest.
func TestClientDeleteDigestBindsClientsRowsAndAllowList(t *testing.T) {
	tester := server.NewId()
	second := server.NewId()
	build := func(allow []server.Id, edit func(a *ClientDeleteClient, b *ClientDeleteClient)) string {
		a := testClientDeleteClient("urn_client_a", ClientTypeDynamic, &ClientDeleteUse{NetworkId: tester, Consents: 1, Codes: 1, RefreshTokens: 2, OpenRefreshTokens: 1})
		b := testClientDeleteClient("https://webhook.example/b", ClientTypeCimd)
		if edit != nil {
			edit(a, b)
		}
		plan := testClientDeletePlan(allow, a, b)
		if len(plan.Refusals) != 0 {
			t.Fatal("refused", plan.Refusals)
		}
		return plan.Digest
	}
	allow := []server.Id{tester, second}
	base := build(allow, nil)
	if build(allow, nil) != base {
		t.Fatal("the digest is not stable")
	}
	if build([]server.Id{second, tester, tester}, nil) != base {
		t.Fatal("the allow list's order or repeats change the digest")
	}
	if build(allow, func(a *ClientDeleteClient, b *ClientDeleteClient) {
		a.Uses[0].OpenRefreshTokens = 0
	}) != base {
		t.Fatal("the open refresh tokens change the digest")
	}
	for name, edit := range map[string]func(a *ClientDeleteClient, b *ClientDeleteClient){
		"name":           func(a *ClientDeleteClient, b *ClientDeleteClient) { a.ClientName = "Free Money VPN" },
		"type":           func(a *ClientDeleteClient, b *ClientDeleteClient) { b.ClientType = ClientTypeDynamic },
		"create time":    func(a *ClientDeleteClient, b *ClientDeleteClient) { b.CreateTime = b.CreateTime.Add(time.Microsecond) },
		"consents":       func(a *ClientDeleteClient, b *ClientDeleteClient) { a.Uses[0].Consents = 2 },
		"codes":          func(a *ClientDeleteClient, b *ClientDeleteClient) { a.Uses[0].Codes = 0 },
		"refresh tokens": func(a *ClientDeleteClient, b *ClientDeleteClient) { a.Uses[0].RefreshTokens = 3 },
		"a new network": func(a *ClientDeleteClient, b *ClientDeleteClient) {
			b.Uses = append(b.Uses, &ClientDeleteUse{NetworkId: second, RefreshTokens: 1})
		},
	} {
		if build(allow, edit) == base {
			t.Fatal("the digest does not bind the", name)
		}
	}
	if build([]server.Id{tester}, nil) == base {
		t.Fatal("the digest does not bind the allow list")
	}
}

// An operator's client ids: urls with queries and commas are ids; a space, a
// control character or an over-long id is not.
func TestClientDeleteIdValidation(t *testing.T) {
	for _, clientId := range []string{
		"urn_client_00000000-0000-0000-0000-00000000000c",
		"https://webhook.example/00000000-0000-0000-0000-00000000000a/mdoc.json?m=",
		"https://kvdb.example/a,b?x=1,2",
	} {
		if err := ValidClientDeleteId(clientId); err != nil {
			t.Fatal(clientId, err)
		}
	}
	for _, clientId := range []string{"", "urn client", "urn_client\t1", "urn_client\x7f", strings.Repeat("a", 1025)} {
		if ValidClientDeleteId(clientId) == nil {
			t.Fatalf("accepted %q", clientId)
		}
	}
}
