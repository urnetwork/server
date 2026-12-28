package api

// End to end through the router the API serves, against the database: a real
// client token, minted with POST /network/auth-client by the network's root
// token or an API key exactly as an embed customer's backend mints one, is
// refused on every admin route and changes nothing, while the network
// credential administers the network as before (AUTHZ1.md). An Embed network's
// client token is refused on its own client's payout routes too, and stays
// refused after Embed is disabled.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

type routeAccessDbFixture struct {
	ctx         context.Context
	router      *router.Router
	networkId   server.Id
	userId      server.Id
	networkName string
	// the admin's email login
	userAuth  string
	rootToken string
	apiKey    string
	apiKeyId  server.Id
}

func newRouteAccessDbFixture(t testing.TB, ctx context.Context) *routeAccessDbFixture {
	t.Helper()
	networkId := server.NewId()
	userId := server.NewId()
	networkName := fmt.Sprintf("authz%s", strings.ReplaceAll(networkId.String(), "-", "")[:12])
	userAuth := model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
	self := &routeAccessDbFixture{
		ctx:         ctx,
		router:      router.NewRouter(ctx, Routes()),
		networkId:   networkId,
		userId:      userId,
		networkName: networkName,
		userAuth:    userAuth,
		rootToken:   session.NewByJwt(networkId, userId, networkName, false, false).Testing_Sign(),
	}

	// the root token creates the backend's API key
	var created model.CreateApiKeyResult
	self.call(t, http.MethodPost, "/account/api-key", self.root(), map[string]any{"name": "backend"}, http.StatusOK, &created)
	if created.Error != nil || !strings.HasPrefix(created.ApiKey, "urn_") {
		t.Fatalf("api key = %+v", created)
	}
	self.apiKey = created.ApiKey
	self.apiKeyId = created.Id
	return self
}

// enableEmbed enables Embed for the network with a client allowance, as
// `bringyourctl network embed --enable --client-limit` does. An Embed network
// hands its client tokens to a third party's users
// (model.NetworkRefusesClientAdmin).
func (self *routeAccessDbFixture) enableEmbed(t testing.TB) {
	t.Helper()
	clientLimit := 1000
	if err := model.EnableNetworkEmbed(self.ctx, self.networkId, &clientLimit); err != nil {
		t.Fatal(err)
	}
	if !model.NetworkRefusesClientAdmin(self.ctx, self.networkId) {
		t.Fatal("the Embed network serves its client tokens on the app admin routes")
	}
}

// disableEmbed disables Embed for the network, as `bringyourctl network embed
// --disable` does. The client tokens it handed out stay valid, and the network
// stays known as one that was Embed-enabled.
func (self *routeAccessDbFixture) disableEmbed(t testing.TB) {
	t.Helper()
	if err := model.DisableNetworkEmbed(self.ctx, self.networkId); err != nil {
		t.Fatal(err)
	}
}

func (self *routeAccessDbFixture) root() string {
	return "Bearer " + self.rootToken
}

func (self *routeAccessDbFixture) key() string {
	return "Bearer " + self.apiKey
}

func (self *routeAccessDbFixture) serve(method string, path string, authorization string, body any) *httptest.ResponseRecorder {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		server.Raise(err)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	r.RemoteAddr = "198.51.100.42:4000"
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	self.router.ServeHTTP(w, r)
	return w
}

// call serves the request and requires the status, decoding the body into
// result when one is given.
func (self *routeAccessDbFixture) call(t testing.TB, method string, path string, authorization string, body any, status int, result any) {
	t.Helper()
	w := self.serve(method, path, authorization, body)
	if w.Code != status {
		t.Fatalf("%s %s: status = %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	if result != nil {
		if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
			t.Fatalf("%s %s: %s: %s", method, path, err, w.Body.String())
		}
	}
}

// mintClient creates a top-level client with POST /network/auth-client, as a
// backend mints one for each installation, and returns its client token.
func (self *routeAccessDbFixture) mintClient(t testing.TB, authorization string, sourceClientId *server.Id) (server.Id, string) {
	t.Helper()
	body := map[string]any{"description": "embedded app", "device_spec": "embed"}
	if sourceClientId != nil {
		body["source_client_id"] = *sourceClientId
	}
	var result model.AuthNetworkClientResult
	self.call(t, http.MethodPost, "/network/auth-client", authorization, body, http.StatusOK, &result)
	if result.Error != nil || result.ClientId == nil || result.ByClientJwt == nil {
		t.Fatalf("auth-client = %+v", result)
	}
	return *result.ClientId, *result.ByClientJwt
}

// Mints a client with the marks, requiring that the reply confirms them.
func (self *routeAccessDbFixture) mintMarked(t testing.TB, authorization string, body map[string]any, extra func(r *http.Request)) *model.AuthNetworkClientResult {
	t.Helper()
	body["description"] = "sidecar"
	body["device_spec"] = "sidecar"
	w := self.serveEdited(http.MethodPost, "/network/auth-client", authorization, body, extra)
	if w.Code != http.StatusOK {
		t.Fatalf("auth-client status = %d: %s", w.Code, w.Body.String())
	}
	result := &model.AuthNetworkClientResult{}
	server.Raise(json.Unmarshal(w.Body.Bytes(), result))
	if result.Error != nil || result.ClientId == nil || result.ByClientJwt == nil {
		t.Fatalf("auth-client = %+v, error = %+v", result, result.Error)
	}
	if !result.AdminRefused {
		t.Fatalf("the reply does not confirm admin_refused: %s", w.Body.String())
	}
	return result
}

// Serves the request after edit changes it. A json.RawMessage is the body as it
// is, one that is no whole JSON too; any other body is marshaled.
func (self *routeAccessDbFixture) serveEdited(method string, path string, authorization string, body any, edit func(r *http.Request)) *httptest.ResponseRecorder {
	bodyBytes, raw := body.(json.RawMessage)
	if body != nil && !raw {
		var err error
		bodyBytes, err = json.Marshal(body)
		server.Raise(err)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	r.RemoteAddr = "198.51.100.44:4000"
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if edit != nil {
		edit(r)
	}
	w := httptest.NewRecorder()
	self.router.ServeHTTP(w, r)
	return w
}

// The tables an admin route writes, by network and by user.
var routeAccessNetworkTables = []string{
	"network",
	"embed_request",
	"embed_terms_acceptance",
	"embed_request_history",
	"network_client",
	"device",
	"account_api_key",
	"auth_code",
	"account_preferences",
	"account_wallet",
	"payout_wallet",
	"exclude_network_client_location",
	"network_referral",
	"network_points_leaderboard",
	"network_client_acl_group",
	"network_client_data_cap",
	"network_top_level_client_limit",
	"device_add_history",
	"device_association_name",
	"oauth_authorization_code",
	"oauth_consent",
	"st_wallet",
	"st_fleet_binding_signature",
	"test_balance_drain",
	"stripe_customer",
	"gamma_account",
	"gamma_payment_intent",
	// sign-in session revocation (session/REVOKE.md): a served revoke
	// prepares an operation row and queues the network's index review
	"network_session_operation",
	"network_session_index_outbox",
	// a served drift test allocation (lag.dev/DRIFTTEST.md P2)
	"lag_drift_test",
}

var routeAccessUserTables = []string{
	"network_user",
	"network_user_auth_password",
	"network_user_auth_seedphrase",
	"network_user_auth_sso",
	"network_user_auth_wallet",
}

// The tables an own client payout route writes, by the network's clients.
var routeAccessClientTables = []string{
	"wallet_mapping_challenge",
	"wallet_mapping_consent",
}

// snapshot fingerprints every row of the network, its admin user and its
// clients in the tables an admin or own client payout route writes.
func (self *routeAccessDbFixture) snapshot(t testing.TB) map[string]string {
	t.Helper()
	fingerprints := map[string]string{}
	server.Db(self.ctx, func(conn server.PgConn) {
		fingerprint := func(table string, where string, id server.Id) {
			var exists bool
			server.Raise(conn.QueryRow(self.ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+table).Scan(&exists))
			if !exists {
				t.Fatalf("snapshot table %s does not exist", table)
			}
			var value string
			server.Raise(conn.QueryRow(
				self.ctx,
				fmt.Sprintf(
					`SELECT coalesce(md5(string_agg(t::text, '|' ORDER BY t::text)), '') FROM %s t WHERE %s`,
					table,
					where,
				),
				id,
			).Scan(&value))
			fingerprints[table] = value
		}
		for _, table := range routeAccessNetworkTables {
			fingerprint(table, "t.network_id = $1", self.networkId)
		}
		for _, table := range routeAccessUserTables {
			fingerprint(table, "t.user_id = $1", self.userId)
		}
		for _, table := range routeAccessClientTables {
			fingerprint(table, "t.client_id IN (SELECT client_id FROM network_client WHERE network_id = $1)", self.networkId)
		}
		// the opt-outs of the admin's email login, kept by the address's digest
		// (the earnings email setting writes them)
		var unsubscribes string
		server.Raise(conn.QueryRow(
			self.ctx,
			`SELECT coalesce(md5(string_agg(t::text, '|' ORDER BY t::text)), '') FROM email_unsubscribe t WHERE t.user_auth_hash = $1`,
			model.EmailUnsubscribeUserAuthHash(self.userAuth),
		).Scan(&unsubscribes))
		fingerprints["email_unsubscribe"] = unsubscribes
	})
	return fingerprints
}

func requireRouteAccessSnapshot(t testing.TB, before map[string]string, after map[string]string, what string) {
	t.Helper()
	changed := []string{}
	for table, value := range before {
		if after[table] != value {
			changed = append(changed, table)
		}
	}
	slices.Sort(changed)
	if 0 < len(changed) {
		t.Fatalf("%s changed %v", what, changed)
	}
}

type routeAccessDbRequest struct {
	path string
	body any
}

// routeAccessAdminRequests is a request for every gated route, aimed at the
// victim client and the network, that would change state if the route served
// it. A route classified admin or own client payout with no request here fails
// the test.
func routeAccessAdminRequests(self *routeAccessDbFixture, victimClientId server.Id) map[string]routeAccessDbRequest {
	walletId := server.NewId()
	locationId := server.NewId()
	oauthRequest := map[string]any{
		"client_id":             "attacker",
		"redirect_uri":          "https://attacker.example/callback",
		"response_type":         "code",
		"scope":                 "openid",
		"code_challenge":        strings.Repeat("a", 43),
		"code_challenge_method": "S256",
	}
	return map[string]routeAccessDbRequest{
		// network only
		"POST /subscription/stripe/plan-change/preview": {path: "/subscription/stripe/plan-change/preview", body: map[string]any{"plan": "yearly"}},
		"POST /subscription/stripe/plan-change":         {path: "/subscription/stripe/plan-change", body: map[string]any{"plan": "yearly"}},
		"POST /account/api-key/revoke":                  {path: "/account/api-key/revoke", body: map[string]any{"id": self.apiKeyId}},
		"POST /account/api-key/policy":                  {path: "/account/api-key/policy", body: map[string]any{"id": self.apiKeyId, "policy": map[string]any{"payment_cap_usd": 1}}},
		"GET /account/usage":                            {path: "/account/usage"},
		"GET /network/sessions":                         {path: "/network/sessions"},
		"POST /network/revoke-session":                  {path: "/network/revoke-session", body: map[string]any{"session_id": server.NewId(), "operation_id": server.NewId()}},
		"POST /network/revoke-other-sessions":           {path: "/network/revoke-other-sessions", body: map[string]any{"operation_id": server.NewId()}},
		"GET /network/session-operations/([^/]+)":       {path: "/network/session-operations/" + server.NewId().String()},
		"GET /stats/providers":                          {path: "/stats/providers"},
		"POST /stats/providers-last-n":                  {path: "/stats/providers-last-n", body: map[string]any{"last_n": 7}},
		"POST /stats/provider-last-n":                   {path: "/stats/provider-last-n", body: map[string]any{"client_id": victimClientId, "last_n": 7}},
		"POST /stats/providers-overview-last-n":         {path: "/stats/providers-overview-last-n", body: map[string]any{"last_n": 7}},
		"GET /stats/providers-overview-last-90":         {path: "/stats/providers-overview-last-90"},
		"POST /stats/provider-last-90":                  {path: "/stats/provider-last-90", body: map[string]any{"client_id": victimClientId}},
		"POST /network/register-client-v1":              {path: "/network/register-client-v1", body: map[string]any{"description": "attacker", "device_spec": "attacker"}},
		"POST /network/remove-clients":                  {path: "/network/remove-clients", body: map[string]any{"client_ids": []server.Id{victimClientId}}},
		"GET /network/proxies":                          {path: "/network/proxies"},
		"POST /network/proxy/rotate-exit":               {path: "/network/proxy/rotate-exit", body: map[string]any{"client_id": victimClientId}},
		"POST /network/proxy/wg-config":                 {path: "/network/proxy/wg-config", body: map[string]any{"client_id": victimClientId}},
		"POST /network/user/update":                     {path: "/network/user/update", body: map[string]any{"network_name": "attacker" + self.networkName}},
		"POST /network/client-data-cap":                 {path: "/network/client-data-cap", body: map[string]any{"client_id": victimClientId, "monthly_byte_limit": 0}},
		"GET /network/client-data-caps":                 {path: "/network/client-data-caps?limit=100"},
		"GET /network/embed":                            {path: "/network/embed"},
		"POST /network/embed/request":                   {path: "/network/embed/request", body: map[string]any{"app_name": "attacker", "website": "attacker.example", "use_case": "attacker", "expected_monthly_users": 1, "expected_monthly_bytes": 0}},
		"POST /network/embed/accept":                    {path: "/network/embed/accept", body: map[string]any{"terms_version": "v1"}},
		"POST /network/client-acl-group":                {path: "/network/client-acl-group", body: map[string]any{"client_id": victimClientId, "acl_group": "default"}},
		"POST /lag/drift-test":                          {path: "/lag/drift-test", body: map[string]any{"client_ip": "198.51.100.42"}},
		"GET /lag/drift-test":                           {path: "/lag/drift-test?drift_test_id=" + server.NewId().String()},
		"GET /pay/gamma/settings":                       {path: "/pay/gamma/settings"},
		"POST /pay/gamma/settings":                      {path: "/pay/gamma/settings", body: map[string]any{"auto_renew": false, "auto_topup": false}},
		"GET /wallet/balance":                           {path: "/wallet/balance"},
		"POST /wallet/circle-init":                      {path: "/wallet/circle-init"},
		"POST /wallet/circle-transfer-out":              {path: "/wallet/circle-transfer-out", body: map[string]any{"to_address": "attacker", "amount_usdc_nano_cents": 1, "terms": true}},
		"POST /test/balance-drain":                      {path: "/test/balance-drain", body: map[string]any{"duration_seconds": 60}},
		"POST /test/balance-restore":                    {path: "/test/balance-restore", body: map[string]any{}},
		"GET /subscription/details":                     {path: "/subscription/details"},
		"POST /subscription/cancel":                     {path: "/subscription/cancel", body: map[string]any{"store": "stripe"}},
		"POST /subscription/resume":                     {path: "/subscription/resume", body: map[string]any{"store": "stripe"}},
		"POST /device/add":                              {path: "/device/add", body: map[string]any{"code": "attacker"}},
		"POST /device/create-share-code":                {path: "/device/create-share-code", body: map[string]any{"client_id": victimClientId}},
		"GET /device/share-code/([^/]+)/qr.png":         {path: "/device/share-code/attacker/qr.png"},
		"POST /device/share-status":                     {path: "/device/share-status", body: map[string]any{"share_code": "attacker"}},
		"POST /device/confirm-share":                    {path: "/device/confirm-share", body: map[string]any{"share_code": "attacker"}},
		"GET /device/associations":                      {path: "/device/associations"},
		"POST /device/remove-association":               {path: "/device/remove-association", body: map[string]any{"code": "attacker"}},
		"POST /device/set-association-name":             {path: "/device/set-association-name", body: map[string]any{"code": "attacker", "device_name": "attacker"}},
		"POST /sn/wallet/network-consent":               {path: "/sn/wallet/network-consent", body: map[string]any{"coldkey_ss58": "attacker"}},
		"POST /sn/wallet/hotkey-consent":                {path: "/sn/wallet/hotkey-consent", body: map[string]any{"coldkey_ss58": "attacker"}},
		"POST /sn/wallet/hotkey-delegation":             {path: "/sn/wallet/hotkey-delegation", body: map[string]any{"coldkey_ss58": "attacker"}},
		"POST /sn/wallet/disconnect-code":               {path: "/sn/wallet/disconnect-code", body: map[string]any{}},
		"POST /sn/wallet/disconnect":                    {path: "/sn/wallet/disconnect", body: map[string]any{"code": "000000"}},
		"GET /sn/fleet/claim":                           {path: "/sn/fleet/claim"},
		"POST /sn/fleet/authorization":                  {path: "/sn/fleet/authorization", body: map[string]any{"message": "attacker", "signature": "00"}},
		"POST /sn/fleet/hotkey-signatures":              {path: "/sn/fleet/hotkey-signatures", body: map[string]any{"signatures": []any{}}},
		"POST /sn/fleet/top-up":                         {path: "/sn/fleet/top-up"},
		"POST /account/api-key":                         {path: "/account/api-key", body: map[string]any{"name": "attacker"}},
		"POST /account/api-key/remove":                  {path: "/account/api-key/remove", body: map[string]any{"id": self.apiKeyId}},
		"GET /account/api-keys":                         {path: "/account/api-keys"},
		"GET /network/auth-keys":                        {path: "/network/auth-keys"},
		"POST /network/auth-keys":                       {path: "/network/auth-keys", body: map[string]any{"duration_seconds": 300, "max_uses": 1}},
		"POST /network/auth-key-revoke":                 {path: "/network/auth-key-revoke", body: map[string]any{"auth_key_id": server.NewId()}},
		"POST /network/auth-key-name":                   {path: "/network/auth-key-name", body: map[string]any{"auth_key_id": server.NewId(), "sealed_name": []byte("sealed")}},
		"POST /oauth/authorize":                         {path: "/oauth/authorize", body: oauthRequest},
		"POST /oauth/consent":                           {path: "/oauth/consent", body: oauthRequest},
		"GET /oauth/charge-grants":                      {path: "/oauth/charge-grants"},
		"POST /oauth/charge-grant-revoke":               {path: "/oauth/charge-grant-revoke", body: map[string]any{"grant_id": server.NewId()}},
		"GET /oauth/applications":                       {path: "/oauth/applications"},
		"POST /oauth/application-revoke":                {path: "/oauth/application-revoke", body: map[string]any{"client_id": "urn_client_attacker"}},
		"POST /oauth/endpoint-charges-end":              {path: "/oauth/endpoint-charges-end", body: map[string]any{"host": "example.com", "port": 443}},
		"POST /auth/network-refresh":                    {path: "/auth/network-refresh"},
		// the consent page's read and answer of a device authorization (§7.8), as POST /oauth/consent and /oauth/authorize
		"POST /oauth/device_consent": {path: "/oauth/device_consent", body: map[string]any{"user_code": "ATTACKER"}},
		"POST /oauth/device_approve": {path: "/oauth/device_approve", body: map[string]any{"user_code": "ATTACKER", "approve": true}},
		// a team's CI credentials (§7.8): a new one would mint keys
		"GET /network/oauth-clients":        {path: "/network/oauth-clients"},
		"POST /network/oauth-clients":       {path: "/network/oauth-clients", body: map[string]any{"scopes": []string{model.ApiKeyScopeAll}}},
		"POST /network/oauth-client-revoke": {path: "/network/oauth-client-revoke", body: map[string]any{"oauth_client_id": server.NewId()}},
		// the team routes (§7.5, §7.6)
		"POST /network/member-remove":        {path: "/network/member-remove", body: map[string]any{"member_id": server.NewId()}},
		"POST /network/member-suspend":       {path: "/network/member-suspend", body: map[string]any{"member_id": server.NewId()}},
		"POST /network/member-restore":       {path: "/network/member-restore", body: map[string]any{"member_id": server.NewId()}},
		"POST /network/member-leave":         {path: "/network/member-leave", body: map[string]any{"network_id": self.networkId, "network_name": self.networkName, "member_id": server.NewId()}},
		"GET /network/scim-changes":          {path: "/network/scim-changes"},
		"POST /network/member-invite":        {path: "/network/member-invite", body: map[string]any{"email": "attacker@example.com", "role": model.NetworkMemberRoleOwner, "expire_days": 7}},
		"POST /network/member-invite-accept": {path: "/network/member-invite-accept", body: map[string]any{"invite_bearer": "attacker"}},
		"GET /network/member-invites":        {path: "/network/member-invites"},
		"POST /network/member-invite-revoke": {path: "/network/member-invite-revoke", body: map[string]any{"invite_id": server.NewId()}},
		"GET /network/member-invite-joins":   {path: "/network/member-invite-joins"},
		"POST /auth/network-switch":          {path: "/auth/network-switch", body: map[string]any{"network_id": self.networkId}},
		"POST /auth/terminal-sign-in":        {path: "/auth/terminal-sign-in", body: map[string]any{"minutes": 15}},
		"POST /network/team-create":          {path: "/network/team-create", body: map[string]any{"network_name": "attacker" + self.networkName}},
		"POST /network/team-delete":          {path: "/network/team-delete", body: map[string]any{"network_id": self.networkId, "network_name": self.networkName, "member_id": server.NewId()}},
		"GET /network/members":               {path: "/network/members"},
		"POST /network/team-checkout":        {path: "/network/team-checkout", body: map[string]any{}},
		// what bills the team and who waits for a seat; a change would charge its card
		"GET /network/team-billing":      {path: "/network/team-billing"},
		"POST /network/team-seats-quote": {path: "/network/team-seats-quote", body: map[string]any{"seats": 9}},
		"POST /network/team-seats":       {path: "/network/team-seats", body: map[string]any{"seats": 9, "from_seats": 3, "from_next_seats": 3, "amount_now": 6000, "currency": "usd"}},
		// AN-12's reads: the person's networks, a team's IdP, SCIM, domains and seats
		"GET /account/networks":      {path: "/account/networks"},
		"GET /account/removal-teams": {path: "/account/removal-teams"},
		"GET /network/team-settings": {path: "/network/team-settings"},
		"GET /network/team-charges":  {path: "/network/team-charges"},
		"POST /network/team-charges": {path: "/network/team-charges", body: map[string]any{"allowed": false}},
		// an issue, which would retire the team's SCIM bearer (QD-828)
		"POST /network/scim-token":     {path: "/network/scim-token", body: map[string]any{}},
		"POST /network/idp":            {path: "/network/idp", body: map[string]any{"issuer": "https://attacker.example", "client_id": "attacker", "client_auth": "client_secret", "client_secret": "attacker"}},
		"POST /network/idp-secret":     {path: "/network/idp-secret", body: map[string]any{"idp_id": server.NewId(), "client_secret": "attacker"}},
		"POST /network/idp-key":        {path: "/network/idp-key", body: map[string]any{"next": false}},
		"POST /network/idp-key-use":    {path: "/network/idp-key-use", body: map[string]any{"key_id": server.NewId()}},
		"POST /network/idp-remove":     {path: "/network/idp-remove", body: map[string]any{"idp_id": server.NewId()}},
		"POST /network/sso-required":   {path: "/network/sso-required", body: map[string]any{"required": false}},
		"POST /network/member-readmit": {path: "/network/member-readmit", body: map[string]any{"member_ids": []server.Id{server.NewId()}}},
		"GET /network/domains":         {path: "/network/domains"},
		"POST /network/domain-add":     {path: "/network/domain-add", body: map[string]any{"domain": "attacker.example"}},
		"POST /network/domain-verify":  {path: "/network/domain-verify", body: map[string]any{"domain": "attacker.example"}},
		"POST /network/domain-remove":  {path: "/network/domain-remove", body: map[string]any{"domain": "attacker.example"}},
		"GET /network/admin-events":    {path: "/network/admin-events"},
		"GET /network/usage":           {path: "/network/usage"},
		"POST /network/audit-webhook":  {path: "/network/audit-webhook", body: map[string]any{"url": "https://attacker.example/hook"}},
		// §21.16's routes for the network's own credential (ABUSE-M5-11): an appeal, which would file one
		"GET /abuse/cases":   {path: "/abuse/cases"},
		"POST /abuse/appeal": {path: "/abuse/appeal", body: map[string]any{"case_id": server.NewId(), "reason": "attacker"}},
		// the network's zone routes (§12.8): each write would change what the network's names answer
		"GET /network/dns":                     {path: "/network/dns"},
		"POST /network/dns/connect":            {path: "/network/dns/connect", body: map[string]any{"domain": "other.example"}},
		"POST /network/dns/dmarc-manage":       {path: "/network/dns/dmarc-manage", body: map[string]any{"domain": "other.example"}},
		"POST /network/dns/records":            {path: "/network/dns/records", body: map[string]any{"upserts": []any{map[string]any{"name": "attacker", "type": "TXT", "values": []string{"attacker"}}}}},
		"POST /network/dns/label-reclaim":      {path: "/network/dns/label-reclaim", body: map[string]any{"name": "attacker", "network_id": self.networkId, "incident_id": server.NewId()}},
		"POST /network/dns/alias-claim":        {path: "/network/dns/alias-claim", body: map[string]any{"name": self.networkName}},
		"POST /network/dns/alias-release":      {path: "/network/dns/alias-release", body: map[string]any{"name": self.networkName}},
		"POST /network/dns/custom-host-add":    {path: "/network/dns/custom-host-add", body: map[string]any{"host": "www.attacker.example", "owner": "www"}},
		"POST /network/dns/custom-host-remove": {path: "/network/dns/custom-host-remove", body: map[string]any{"host": "www.attacker.example"}},
		// the network's name (DESIGN-NAMES.md): each act would move it, or speak for the network about it
		"GET /network/name":               {path: "/network/name"},
		"POST /network/name/x-start":      {path: "/network/name/x-start", body: map[string]any{"platform": "web", "secret_sha256": strings.Repeat("ab", 32), "consent": true, "disclosure_version": 1}},
		"POST /network/name/x-finish":     {path: "/network/name/x-finish", body: map[string]any{"flow_id": server.NewId(), "secret": "attacker", "code": "attacker"}},
		"POST /network/name/claim":        {path: "/network/name/claim", body: map[string]any{"proof_id": server.NewId(), "name": "attacker", "outcome": "free"}},
		"POST /network/name/claim-cancel": {path: "/network/name/claim-cancel", body: map[string]any{"claim_id": server.NewId()}},
		"POST /network/name/hand-over":    {path: "/network/name/hand-over", body: map[string]any{"claim_id": server.NewId(), "name": self.networkName, "new_name": "attackerpick"}},
		"POST /network/name/object":       {path: "/network/name/object", body: map[string]any{"claim_id": server.NewId(), "text": "attacker", "disclosure_version": 1}},
		"POST /network/name/show-handle":  {path: "/network/name/show-handle", body: map[string]any{"show": true}},
		// the network's direct MX (§15.15) and a recheck of its send halts (§14.8)
		"POST /mail/direct-mx":            {path: "/mail/direct-mx", body: map[string]any{"receivers": []any{map[string]any{"receiver_sidecar_id": server.NewId(), "address": "192.0.2.1"}}}},
		"DELETE /mail/direct-mx":          {path: "/mail/direct-mx"},
		"POST /mail/disable":              {path: "/mail/disable"},
		"POST /mail/enable-again":         {path: "/mail/enable-again"},
		"POST /smtp/appeal":               {path: "/smtp/appeal", body: map[string]any{"halt_id": server.NewId()}},
		"POST /compute/paygo":             {path: "/compute/paygo", body: map[string]any{"on": true}},
		"GET /auth/email-change":          {path: "/auth/email-change"},
		"POST /auth/email-change":         {path: "/auth/email-change", body: map[string]any{"new_email": "attacker@example.com"}},
		"POST /auth/email-change/confirm": {path: "/auth/email-change/confirm", body: map[string]any{"current_code": "000000", "new_code": "000000"}},
		"POST /auth/email-change/cancel":  {path: "/auth/email-change/cancel", body: map[string]any{}},
		// app admin
		"POST /auth/network-delete":               {path: "/auth/network-delete"},
		"POST /auth/code-create":                  {path: "/auth/code-create", body: map[string]any{"uses": 1, "duration_minutes": 60}},
		"POST /auth/add-auth":                     {path: "/auth/add-auth", body: map[string]any{"user_auth": "attacker@example.com", "password": "attacker-password-1"}},
		"POST /auth/remove-auth":                  {path: "/auth/remove-auth", body: map[string]any{"auth_type": "password"}},
		"POST /auth/regenerate-seedphrase":        {path: "/auth/regenerate-seedphrase", body: map[string]any{}},
		"POST /auth/generate-seedphrase":          {path: "/auth/generate-seedphrase", body: map[string]any{}},
		"GET /network/clients":                    {path: "/network/clients"},
		"GET /network/user":                       {path: "/network/user"},
		"POST /network/ranking-visibility":        {path: "/network/ranking-visibility", body: map[string]any{"is_public": true}},
		"POST /network/points-ranking-visibility": {path: "/network/points-ranking-visibility", body: map[string]any{"is_public": true}},
		"POST /network/emoji":                     {path: "/network/emoji", body: map[string]any{"emoji_tag": "attacker"}},
		"POST /network/block-location":            {path: "/network/block-location", body: map[string]any{"location_id": locationId}},
		"POST /network/unblock-location":          {path: "/network/unblock-location", body: map[string]any{"location_id": locationId}},
		"POST /preferences/set-preferences":       {path: "/preferences/set-preferences", body: map[string]any{"product_updates": true}},
		"POST /team-launch/notice":                {path: "/team-launch/notice", body: map[string]any{"notify": true}},
		"POST /stripe/customer-portal":            {path: "/stripe/customer-portal", body: map[string]any{}},
		"POST /account/payout-wallet":             {path: "/account/payout-wallet", body: map[string]any{"wallet_id": walletId}},
		"GET /account/payout-wallet":              {path: "/account/payout-wallet"},
		"POST /account/wallet":                    {path: "/account/wallet", body: map[string]any{"network_id": self.networkId, "blockchain": "SOL", "wallet_address": "attacker", "default_token_type": "USDC"}},
		"GET /account/wallets":                    {path: "/account/wallets"},
		"POST /account/wallets/remove":            {path: "/account/wallets/remove", body: map[string]any{"wallet_id": walletId.String()}},
		"POST /account/wallets/verify-seeker":     {path: "/account/wallets/verify-seeker", body: map[string]any{}},
		"GET /account/payments":                   {path: "/account/payments"},
		"GET /account/unlink-referral-network":    {path: "/account/unlink-referral-network"},
		"POST /account/set-referral":              {path: "/account/set-referral", body: map[string]any{"referral_code": "attacker"}},
		"POST /account/change-name":               {path: "/account/change-name", body: map[string]any{"network_name": self.networkName, "new_name": "attacker"}},
		"POST /account/claim-name":                {path: "/account/claim-name", body: map[string]any{"network_name": self.networkName, "new_name": "attacker"}},
		"GET /account/balance-codes":              {path: "/account/balance-codes"},
		// the network's Gamma deposit: a code to the attacker's address
		"POST /pay/gamma/intent":      {path: "/pay/gamma/intent", body: map[string]any{"item_id": "data_1tib", "delivery": "code", "email": "attacker@example.com"}},
		"POST /pay/gift/gamma-intent": {path: "/pay/gift/gamma-intent", body: map[string]any{"quantity": 1, "delivery": "me", "email": "attacker@example.com"}},
		// the gift orders that deposit pays, and their purchases' mint commands
		"GET /pay/gift/gamma-orders": {path: "/pay/gift/gamma-orders"},
		// the network's Stripe customer: an ephemeral key, and its subscriptions
		"POST /stripe/payment-intent":             {path: "/stripe/payment-intent", body: map[string]any{}},
		"POST /subscription/stripe/payment-sheet": {path: "/subscription/stripe/payment-sheet", body: map[string]any{"plan": "monthly"}},
		"POST /subscription/stripe/trial-answer":  {path: "/subscription/stripe/trial-answer", body: map[string]any{"subscription_id": "sub_synthetic", "subscribe": false}},
		// network only: a new OpenVPN profile would show its keys, a revoke
		// would end the victim's tunnel
		"POST /network/proxy/openvpn-profile":        {path: "/network/proxy/openvpn-profile", body: map[string]any{"client_id": victimClientId}},
		"POST /network/proxy/openvpn-profile/revoke": {path: "/network/proxy/openvpn-profile/revoke", body: map[string]any{"client_id": victimClientId}},
		// the earnings email setting: this one would record the admin's opt-out
		"POST /preferences/set-epoch-earnings-email": {path: "/preferences/set-epoch-earnings-email", body: map[string]any{"epoch_earnings_email": false}},
		// own client payout
		"POST /sn/wallet":         {path: "/sn/wallet", body: map[string]any{"client_id": victimClientId, "coldkey_ss58": "attacker"}},
		"POST /sn/wallet/consent": {path: "/sn/wallet/consent", body: map[string]any{"client_id": victimClientId, "coldkey_ss58": "attacker"}},
		"GET /sn/wallet":          {path: "/sn/wallet"},
		"POST /sn/head/binding":   {path: "/sn/head/binding", body: map[string]any{"binding": map[string]any{"client_id": victimClientId}, "client_signature": "00"}},
		// a device's own part of a Top 200 claim, and the claim relay
		"GET /sn/fleet/device":            {path: "/sn/fleet/device?need_consent=1"},
		"POST /sn/fleet/device/signature": {path: "/sn/fleet/device/signature", body: map[string]any{"digest": "attacker", "refusal": "attacker"}},
		"GET /sn/fleet/device/binding":    {path: "/sn/fleet/device/binding"},
		"POST /sn/fleet/device/leave":     {path: "/sn/fleet/device/leave", body: map[string]any{"generation": 1, "effective_epoch": 1}},
		"GET /sn/claim-relay":             {path: "/sn/claim-relay"},
		"POST /sn/claim-relay/claim-now":  {path: "/sn/claim-relay/claim-now", body: map[string]any{"coldkey_ss58": "attacker"}},
		// own device
		"GET /sidecar/availability": {path: "/sidecar/availability"},
	}
}

// requireClientTokenRefused calls every route of the access classes with the
// client token and requires 403 before the handler and no change to the
// network.
func requireClientTokenRefused(t testing.TB, self *routeAccessDbFixture, clientToken string, victimClientId server.Id, classes ...routeAccess) int {
	t.Helper()
	requests := routeAccessAdminRequests(self, victimClientId)
	before := self.snapshot(t)
	refusedCount := 0
	for _, route := range Routes() {
		if !slices.Contains(classes, routeAccessFor(route)) {
			continue
		}
		key := routeAccessKey(route)
		request, ok := requests[key]
		if !ok {
			t.Fatalf("%s has no request in routeAccessAdminRequests", key)
		}
		w := self.serve(route.Method(), request.path, "Bearer "+clientToken, request.body)
		if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage {
			t.Fatalf("%s: client token status = %d body = %q, want 403 refused", key, w.Code, w.Body.String())
		}
		refusedCount += 1
	}
	requireRouteAccessSnapshot(t, before, self.snapshot(t), "a refused client token")
	return refusedCount
}

// The client token an embed backend mints for an installation is refused on
// every network-only route of an ordinary network, and changes nothing. The
// URnetwork apps still call the app admin routes with theirs (AUTHZ1.md,
// decision 1).
func TestRealClientTokenIsRefusedOnEveryNetworkRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)

		_, clientToken := self.mintClient(t, self.root(), nil)
		victimClientId, _ := self.mintClient(t, self.root(), nil)

		if refusedCount := requireClientTokenRefused(t, self, clientToken, victimClientId, routeAccessNetwork); refusedCount == 0 {
			t.Fatal("no network-only routes")
		}

		// an app admin route still serves an ordinary network's client token
		w := self.serve(http.MethodGet, "/network/clients", "Bearer "+clientToken, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /network/clients with the client token of an ordinary network = %d: %s", w.Code, w.Body.String())
		}
	})
}

func TestSidecarAvailabilityRouteAuthenticatesAndReadsWithoutMinting(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer model.Testing_SetSidecarStage2Live(false)()
		preview := newRouteAccessDbFixture(t, t.Context())
		other := newRouteAccessDbFixture(t, t.Context())
		defer server.Testing_PushSidecarConfig(fmt.Sprintf(`sidecar:
  availability: {enabled: true}
  preview_networks: [%q]
  evs: {enabled: true, networks: [%q]}
  gkm: {enabled: true, networks: [%q]}
`, preview.networkId, preview.networkId, other.networkId))()
		clientId, clientJwt := preview.mintClient(t, preview.root(), nil)
		_, childJwt := preview.mintClient(t, "Bearer "+clientJwt, &clientId)
		// Windows' and Linux's apps mint theirs so, where the network has its marks
		desktopJwt := clientJwt
		if server.SidecarMg0Linked() {
			desktopJwt = *preview.mintMarked(t, preview.root(), map[string]any{"admin_refused": true}, nil).ByClientJwt
		}
		_, otherClientJwt := other.mintClient(t, other.root(), nil)
		strictJwt := session.NewByJwt(preview.networkId, preview.userId, preview.networkName, false, false).
			Client(server.NewId(), server.NewId())
		strictJwt.SetStrictExp(true)
		var keyLogin model.AuthCodeLoginResult
		if server.SidecarMg0Linked() {
			var code model.AuthCodeCreateResult
			preview.call(t, http.MethodPost, "/auth/code-create", preview.key(), map[string]any{"duration_minutes": 5}, http.StatusOK, &code)
			if code.Error != nil || code.AuthCode == "" {
				t.Fatal("could not create the test auth code")
			}
			preview.call(t, http.MethodPost, "/auth/code-login", "", map[string]any{"auth_code": code.AuthCode}, http.StatusOK, &keyLogin)
			if keyLogin.Error != nil || keyLogin.ByJwt == "" {
				t.Fatal("could not redeem the test auth code")
			}
		}
		previewBefore, otherBefore := preview.snapshot(t), other.snapshot(t)

		const path = "/sidecar/availability"
		const gateClosedBody = `{"v":1,"available":false,"reason":"gate_closed","components":[]}`
		enrollmentLinked := server.SidecarMg0Linked() && server.SidecarMg1Linked()
		for _, test := range []struct {
			name          string
			authorization string
			status        int
			body          string
		}{
			{
				name:          "listed network JWT",
				authorization: preview.root(),
				status:        http.StatusOK,
				body:          `{"v":1,"available":true,"reason":"","components":["evs"]}`,
			},
			{
				name:          "unlisted network JWT",
				authorization: other.root(),
				status:        http.StatusOK,
				body:          `{"v":1,"available":false,"reason":"not_preview","components":[]}`,
			},
			{name: "listed network's device", authorization: "Bearer " + clientJwt, status: http.StatusOK, body: `{"v":1,"available":true,"reason":"","components":["evs"]}`},
			{name: "listed network's desktop app", authorization: "Bearer " + desktopJwt, status: http.StatusOK, body: `{"v":1,"available":true,"reason":"","components":["evs"]}`},
			{name: "child client", authorization: "Bearer " + childJwt, status: http.StatusForbidden, body: router.ClientCredentialRefusedMessage},
			{name: "unlisted network's device", authorization: "Bearer " + otherClientJwt, status: http.StatusOK, body: `{"v":1,"available":false,"reason":"not_preview","components":[]}`},
			{name: "sidecar JWT", authorization: "Bearer " + strictJwt.Testing_Sign(), status: http.StatusForbidden, body: router.StrictExpCredentialRefusedMessage},
			{name: "API key", authorization: preview.key(), status: http.StatusForbidden, body: "A network sign-in token is required."},
			{name: "unsigned", status: http.StatusUnauthorized, body: "Not authorized."},
		} {
			// The query cannot choose the response's network. The intended network
			// header, when present, can only cause a mismatch refusal.
			w := preview.serve(http.MethodGet, path+"?network_id="+other.networkId.String(), test.authorization, nil)
			want := test.body
			if test.status == http.StatusOK && !enrollmentLinked {
				want = gateClosedBody
			}
			if w.Code != test.status || strings.TrimSpace(w.Body.String()) != want {
				t.Errorf("%s: status %d, body %q", test.name, w.Code, w.Body.String())
			}
			if w.Code == http.StatusOK && w.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s: Cache-Control = %q", test.name, w.Header().Get("Cache-Control"))
			}
		}
		w := preview.serveIntended(http.MethodGet, path, preview.root(), &other.networkId, nil)
		requireIntendedNetworkMismatch(t, path, w)
		if keyLogin.ByJwt != "" {
			w = preview.serve(http.MethodGet, path, "Bearer "+keyLogin.ByJwt, nil)
			if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != "A network sign-in token is required." {
				t.Errorf("API-key auth-code login: status %d, body %q", w.Code, w.Body.String())
			}
		}

		defer model.Testing_SetSidecarStage2Live(true)()
		w = preview.serve(http.MethodGet, path+"?network_id="+preview.networkId.String(), other.root(), nil)
		want := `{"v":1,"available":true,"reason":"","components":["gkm"]}`
		if !enrollmentLinked {
			want = gateClosedBody
		}
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Errorf("unlisted in stage 2: status %d, body %q", w.Code, w.Body.String())
		}
		requireRouteAccessSnapshot(t, previewBefore, preview.snapshot(t), "availability for the preview network")
		requireRouteAccessSnapshot(t, otherBefore, other.snapshot(t), "availability for the other network")
	})
}

// routeAccessGatedClasses are the classes whose routes refuse an Embed
// network's client tokens.
var routeAccessGatedClasses = []routeAccess{routeAccessNetwork, routeAccessAppAdmin, routeAccessOwnClientPayout, routeAccessOwnDevice}

// requireEmbedClientTokenRefused requires the client token refused on every
// gated route, and counts them.
func requireEmbedClientTokenRefused(t testing.TB, self *routeAccessDbFixture, clientToken string, victimClientId server.Id) {
	t.Helper()
	refusedCount := requireClientTokenRefused(t, self, clientToken, victimClientId, routeAccessGatedClasses...)
	gatedCount := 0
	for _, access := range routeAccessByRoute {
		if slices.Contains(routeAccessGatedClasses, access) {
			gatedCount += 1
		}
	}
	if refusedCount != gatedCount {
		t.Fatalf("refused %d gated routes, want all %d", refusedCount, gatedCount)
	}
}

// On a network that hands its client tokens to a third party (the Embed plan),
// a client token minted with the backend's API key is refused on every admin
// route, the ones the URnetwork apps call included, and on its own client's
// payout routes, and changes nothing.
func TestRealClientTokenOfAnEmbedNetworkIsRefusedOnEveryAdminRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		self.enableEmbed(t)

		_, clientToken := self.mintClient(t, self.key(), nil)
		victimClientId, _ := self.mintClient(t, self.key(), nil)

		requireEmbedClientTokenRefused(t, self, clientToken, victimClientId)
	})
}

// A disable does not re-open the admin routes: the client tokens the network
// handed out while Embed was on are still valid, and stay refused on every
// gated route, changing nothing, while the Embed APIs follow the disable.
// Enabling again keeps them refused and re-opens the APIs to the network
// credential.
func TestRealClientTokenOfADisabledEmbedNetworkIsStillRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_ClearNetworkEmbedCache()
		defer model.Testing_ClearNetworkClientLimitCache()
		self := newRouteAccessDbFixture(t, ctx)
		self.enableEmbed(t)

		clientId, clientToken := self.mintClient(t, self.key(), nil)
		victimClientId, _ := self.mintClient(t, self.key(), nil)

		self.disableEmbed(t)
		requireEmbedClientTokenRefused(t, self, clientToken, victimClientId)
		// another api process, reading the database rather than this process's
		// cache, refuses them too
		model.Testing_ClearNetworkEmbedCache()
		model.Testing_ClearNetworkClientLimitCache()
		requireEmbedClientTokenRefused(t, self, clientToken, victimClientId)

		// the network credential sees Embed disabled, and the Embed APIs refuse
		var embed model.NetworkEmbedResult
		self.call(t, http.MethodGet, "/network/embed", self.root(), nil, http.StatusOK, &embed)
		if embed.Error != nil || embed.NetworkEmbed == nil || embed.Enabled {
			t.Fatalf("GET /network/embed after a disable = %+v", embed)
		}
		var capResult model.ClientDataCapResult
		self.call(t, http.MethodPost, "/network/client-data-cap", self.key(), map[string]any{"client_id": clientId, "monthly_byte_limit": 1024}, http.StatusOK, &capResult)
		if capResult.Error == nil || capResult.Error.Message != model.NetworkEmbedNotEnabledMessage {
			t.Fatalf("data cap after a disable = %+v", capResult)
		}

		// enabled again: the APIs open to the network credential, and the
		// client token stays refused
		self.enableEmbed(t)
		self.call(t, http.MethodGet, "/network/embed", self.root(), nil, http.StatusOK, &embed)
		if embed.Error != nil || embed.NetworkEmbed == nil || !embed.Enabled {
			t.Fatalf("GET /network/embed after enabling again = %+v", embed)
		}
		capResult = model.ClientDataCapResult{}
		self.call(t, http.MethodPost, "/network/client-data-cap", self.key(), map[string]any{"client_id": clientId, "monthly_byte_limit": 1024}, http.StatusOK, &capResult)
		if capResult.Error != nil {
			t.Fatalf("data cap after enabling again = %+v", capResult.Error)
		}
		requireEmbedClientTokenRefused(t, self, clientToken, victimClientId)
	})
}

// A provider app's client token on an ordinary network keeps its own client's
// payout routes: the gate passes it to the handler, and the model limits its
// writes to its own client. Only the network-only routes refuse it.
func TestRealClientTokenOfAnOrdinaryNetworkKeepsItsOwnPayoutRoutes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)

		_, clientToken := self.mintClient(t, self.root(), nil)
		victimClientId, _ := self.mintClient(t, self.root(), nil)
		client := "Bearer " + clientToken
		if model.NetworkRefusesClientAdmin(ctx, self.networkId) {
			t.Fatal("an ordinary network refuses its client tokens")
		}

		requests := routeAccessAdminRequests(self, victimClientId)
		servedCount := 0
		for _, route := range Routes() {
			if routeAccessFor(route) != routeAccessOwnClientPayout {
				continue
			}
			key := routeAccessKey(route)
			request, ok := requests[key]
			if !ok {
				t.Fatalf("%s has no request in routeAccessAdminRequests", key)
			}
			w := self.serve(route.Method(), request.path, client, request.body)
			if w.Code == http.StatusForbidden && strings.TrimSpace(w.Body.String()) == router.ClientCredentialRefusedMessage {
				t.Fatalf("%s: the client token of an ordinary network was refused", key)
			}
			servedCount += 1
		}
		// the four of AUTHZ1.md decision 3, a device's four Top 200 claim
		// routes and the claim relay's two
		if servedCount != 10 {
			t.Fatalf("served %d own client payout routes, want 10", servedCount)
		}

		// the wallet read serves it, and a mapping for another client is the
		// model's refusal
		self.call(t, http.MethodGet, "/sn/wallet", client, nil, http.StatusOK, nil)
		var setWallet struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		self.call(t, http.MethodPost, "/sn/wallet", client, map[string]any{"client_id": victimClientId, "coldkey_ss58": "attacker"}, http.StatusOK, &setWallet)
		if setWallet.Error == nil || setWallet.Error.Message != "Client does not match the authenticated provider." {
			t.Fatalf("POST /sn/wallet for another client = %+v", setWallet.Error)
		}
	})
}

// The routes a client token keeps act only for its own client and the clients
// it created: through the router it cannot mint a top-level client, create a
// child of another client, reissue another client's token, remove another
// client or rename another device, and each refusal changes nothing. Its own
// child it creates, reissues and removes, and its token refreshes.
func TestRealClientTokenActsOnlyForItsOwnClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		self.enableEmbed(t)

		clientId, clientToken := self.mintClient(t, self.key(), nil)
		victimClientId, _ := self.mintClient(t, self.key(), nil)
		var victimDeviceId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT device_id FROM network_client WHERE client_id = $1`, victimClientId).Scan(&victimDeviceId))
		})
		client := "Bearer " + clientToken

		before := self.snapshot(t)
		for _, c := range []struct {
			name    string
			path    string
			body    map[string]any
			message string
		}{
			{"a top-level client", "/network/auth-client", map[string]any{"description": "attacker", "device_spec": "attacker"}, "A client token cannot create a top-level client."},
			{"a child of another client", "/network/auth-client", map[string]any{"source_client_id": victimClientId, "description": "attacker", "device_spec": "attacker"}, "Client does not exist."},
			{"another client's token", "/network/auth-client", map[string]any{"client_id": victimClientId, "description": "attacker", "device_spec": "attacker"}, "Client does not exist."},
			{"removing another client", "/network/remove-client", map[string]any{"client_id": victimClientId}, "Client does not exist."},
			{"renaming another device", "/device/set-name", map[string]any{"device_id": victimDeviceId, "device_name": "attacker"}, "Device does not exist."},
		} {
			var result struct {
				ByClientJwt *string `json:"by_client_jwt"`
				Error       *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			self.call(t, http.MethodPost, c.path, client, c.body, http.StatusOK, &result)
			if result.Error == nil || result.Error.Message != c.message || result.ByClientJwt != nil {
				t.Fatalf("%s: answered %+v, want the refusal %q", c.name, result, c.message)
			}
		}
		requireRouteAccessSnapshot(t, before, self.snapshot(t), "a client token acting for another client")

		// its own child: create, reissue, remove
		childClientId, _ := self.mintClient(t, client, &clientId)
		var reissued model.AuthNetworkClientResult
		self.call(t, http.MethodPost, "/network/auth-client", client, map[string]any{"client_id": childClientId, "description": "window", "device_spec": "window"}, http.StatusOK, &reissued)
		if reissued.Error != nil || reissued.ByClientJwt == nil {
			t.Fatalf("reissue of its own child = %+v", reissued)
		}
		var removed model.RemoveNetworkClientResult
		self.call(t, http.MethodPost, "/network/remove-client", client, map[string]any{"client_id": childClientId}, http.StatusOK, &removed)
		if removed.Error != nil {
			t.Fatalf("removing its own child = %+v", removed.Error)
		}

		// and its token refreshes
		var refreshed struct {
			ByJwt string `json:"by_jwt"`
		}
		self.call(t, http.MethodGet, "/auth/refresh", client, nil, http.StatusOK, &refreshed)
		if refreshedJwt, err := session.ParseByJwtUnverified(ctx, refreshed.ByJwt); err != nil || refreshedJwt.ClientId == nil || *refreshedJwt.ClientId != clientId {
			t.Fatalf("refresh = %v %v", refreshedJwt, err)
		}
	})
}

// The network credential, the root token and an API key, still administers
// the network through the same routes: what a client token was refused, the
// network credential does.
func TestNetworkCredentialAdministersTheNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		self.enableEmbed(t)

		clientId, _ := self.mintClient(t, self.key(), nil)
		otherClientId, _ := self.mintClient(t, self.root(), nil)

		for _, credential := range []string{self.root(), self.key()} {
			// another client's token
			var reissued model.AuthNetworkClientResult
			self.call(t, http.MethodPost, "/network/auth-client", credential, map[string]any{"client_id": clientId, "description": "device", "device_spec": "device"}, http.StatusOK, &reissued)
			if reissued.Error != nil || reissued.ByClientJwt == nil {
				t.Fatalf("reissue = %+v", reissued)
			}

			// ACL group and data cap
			var acl model.NetworkClientAclGroupResult
			self.call(t, http.MethodPost, "/network/client-acl-group", credential, map[string]any{"client_id": clientId, "acl_group": "isolated"}, http.StatusOK, &acl)
			if acl.Error != nil {
				t.Fatalf("acl group = %+v", acl.Error)
			}
			var capResult model.ClientDataCapResult
			self.call(t, http.MethodPost, "/network/client-data-cap", credential, map[string]any{"client_id": clientId, "monthly_byte_limit": 1024 * 1024}, http.StatusOK, &capResult)
			if capResult.Error != nil {
				t.Fatalf("data cap = %+v", capResult.Error)
			}

			// an auth code and the account's preferences
			var code model.AuthCodeCreateResult
			self.call(t, http.MethodPost, "/auth/code-create", credential, map[string]any{"uses": 1, "duration_minutes": 5}, http.StatusOK, &code)
			if code.Error != nil || code.AuthCode == "" {
				t.Fatalf("auth code = %+v", code)
			}
			self.call(t, http.MethodPost, "/preferences/set-preferences", credential, map[string]any{"product_updates": true}, http.StatusOK, nil)
			var earnings controller.EpochEarningsEmailSetResult
			self.call(t, http.MethodPost, "/preferences/set-epoch-earnings-email", credential, map[string]any{"epoch_earnings_email": true}, http.StatusOK, &earnings)
			if earnings.Error != nil || !earnings.EmailLogin || !earnings.EpochEarningsEmail {
				t.Fatalf("earnings email setting = %+v", earnings)
			}

			// the clients list and the API keys
			self.call(t, http.MethodGet, "/network/clients", credential, nil, http.StatusOK, nil)
			self.call(t, http.MethodGet, "/account/api-keys", credential, nil, http.StatusOK, nil)

			// the payout wallets, which the network's client tokens may not read
			self.call(t, http.MethodGet, "/sn/wallet", credential, nil, http.StatusOK, nil)
		}

		var aclGroup string
		var monthlyByteLimit int64
		var authCodeCount int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT acl_group FROM network_client_acl_group WHERE client_id = $1`, clientId).Scan(&aclGroup))
			server.Raise(conn.QueryRow(ctx, `SELECT monthly_byte_limit FROM network_client_data_cap WHERE client_id = $1`, clientId).Scan(&monthlyByteLimit))
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM auth_code WHERE network_id = $1`, self.networkId).Scan(&authCodeCount))
		})
		if aclGroup != "isolated" || monthlyByteLimit != 1024*1024 || authCodeCount != 2 {
			t.Fatalf("acl group = %q, monthly limit = %d, auth codes = %d", aclGroup, monthlyByteLimit, authCodeCount)
		}

		// the bulk removal, then a new API key and the old one's removal
		var removed model.RemoveNetworkClientsResult
		self.call(t, http.MethodPost, "/network/remove-clients", self.root(), map[string]any{"client_ids": []server.Id{otherClientId}}, http.StatusOK, &removed)
		if !removed.Scheduled {
			var active bool
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT active FROM network_client WHERE client_id = $1`, otherClientId).Scan(&active))
			})
			if active {
				t.Fatal("the bulk removal left the client active")
			}
		}
		var created model.CreateApiKeyResult
		self.call(t, http.MethodPost, "/account/api-key", self.key(), map[string]any{"name": "rotated"}, http.StatusOK, &created)
		if created.Error != nil || created.ApiKey == "" {
			t.Fatalf("api key = %+v", created)
		}
		self.call(t, http.MethodPost, "/account/api-key/remove", "Bearer "+created.ApiKey, map[string]any{"id": self.apiKeyId}, http.StatusOK, nil)
		if w := self.serve(http.MethodGet, "/account/api-keys", self.key(), nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("the removed API key = %d, want 401", w.Code)
		}
	})
}
