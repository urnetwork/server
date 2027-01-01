package model

// Agent keys (sidecar DESIGN-MCP.md §51.5; AGENTS-HANDOFF.md item 3; D-AG-3;
// CO-148; Q-AG-2, Q-AG-14).
//
// An agent key is today's `urn_` API key (account_api_key) with a policy row
// (account_api_key_policy): its spend caps in dollars and its transfer caps in
// GiB, a day and a month; the locations its proxies may use; its expiry; its
// one-switch revoke; and its own x402 payment cap, which replaces the x402
// clients' $1 default up to x402's $100 a payment. A key with no policy row is
// an API key as before: no caps, never expiring until it is deleted.
//
// The same key signs in everywhere: the api by `Authorization: Bearer urn_...`
// (apikey.GetNetworkByApiKey refuses a revoked or expired key there), the
// hosted MCP by an OAuth client_credentials token for the confidential client
// bound to the key (oauth/agent_client_credentials.go, whose tokens the MCP
// checks against ApiKeyUsable within a minute), and the egress packages, which
// use the api. So its caps, its revoke and its usage cover both modes.
//
// What its revoke ends, within a minute: every api request at once (the key's
// row is read on each one), every MCP token minted for it at the MCP's next
// check (ApiKeyUsable's cache holds a verdict 30 s), and every client and proxy
// it opened (account_api_key_client), removed in the revoke itself. Its deletion
// and its expiry end the same, the clients by a task (agent_key_end.go).
//
// No key locks to a caller's address: that stays the existing per-proxy option
// the Owner turns on. Nothing here keeps an address.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sdk"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// x402's largest payment (DESIGN-MCP.md §51.5: "up to x402's $100 a payment").
const AgentKeyPaymentCapMaxUsd = 100.0

// The most locations a key may list.
const AgentKeyLocationsMax = 64

// How long a verdict of ApiKeyUsable is kept in this process: revoke reaches
// an MCP token within this, well inside the minute §51.5 allows.
const ApiKeyUsableCacheTtl = 30 * time.Second

// The policy a key is created or updated with. Every field is optional: an
// absent cap is no cap. Dollars and GiB, as an Owner writes them.
type AgentKeyPolicyArgs struct {
	SpendCapDayUsd   *float64 `json:"spend_cap_day_usd,omitempty"`
	SpendCapMonthUsd *float64 `json:"spend_cap_month_usd,omitempty"`
	ByteCapDayGib    *float64 `json:"byte_cap_day_gib,omitempty"`
	ByteCapMonthGib  *float64 `json:"byte_cap_month_gib,omitempty"`
	// lowercase two-letter country codes, or location ids, that the key's
	// proxies may use; empty is any location
	Locations  []string   `json:"locations,omitempty"`
	ExpireTime *time.Time `json:"expire_time,omitempty"`
	// the most one x402 payment made with the key may be, at most $100
	PaymentCapUsd *float64 `json:"payment_cap_usd,omitempty"`
}

// A key's policy as stored, and as the listing shows it.
type AgentKeyPolicy struct {
	ApiKeyId  server.Id `json:"api_key_id"`
	NetworkId server.Id `json:"-"`

	SpendCapDayNanoUsd   *int64     `json:"spend_cap_day_nano_usd,omitempty"`
	SpendCapMonthNanoUsd *int64     `json:"spend_cap_month_nano_usd,omitempty"`
	ByteCapDay           *ByteCount `json:"byte_cap_day,omitempty"`
	ByteCapMonth         *ByteCount `json:"byte_cap_month,omitempty"`
	Locations            []string   `json:"locations,omitempty"`
	ExpireTime           *time.Time `json:"expire_time,omitempty"`
	RevokeTime           *time.Time `json:"revoke_time,omitempty"`
	PaymentCapNanoUsd    *int64     `json:"payment_cap_nano_usd,omitempty"`
	UpdateTime           time.Time  `json:"update_time"`
}

// Whether the key signs in at now: not revoked and not expired.
func (self *AgentKeyPolicy) UsableAt(now time.Time) bool {
	if self == nil {
		return true
	}
	if self.RevokeTime != nil {
		return false
	}
	return self.ExpireTime == nil || now.Before(*self.ExpireTime)
}

// The key's x402 payment cap in USD, ok false when it sets none (the client's
// own default then holds).
func (self *AgentKeyPolicy) PaymentCapUsd() (float64, bool) {
	if self == nil || self.PaymentCapNanoUsd == nil {
		return 0, false
	}
	return NanoCentsToUsd(*self.PaymentCapNanoUsd), true
}

// A policy argument the key cannot hold, said to the Owner or agent who set it.
type AgentKeyPolicyError struct {
	Message string `json:"message"`
}

func (self *AgentKeyPolicyError) Error() string {
	return self.Message
}

func agentKeyUsdCap(name string, usd *float64) (*int64, *AgentKeyPolicyError) {
	if usd == nil {
		return nil, nil
	}
	if !(0 <= *usd) || 1_000_000 < *usd {
		return nil, &AgentKeyPolicyError{Message: fmt.Sprintf("%s must be between $0 and $1,000,000.", name)}
	}
	nanoUsd := UsdToNanoCents(*usd)
	return &nanoUsd, nil
}

func agentKeyGibCap(name string, gib *float64) (*ByteCount, *AgentKeyPolicyError) {
	if gib == nil {
		return nil, nil
	}
	// a cap of a pebibyte a day is no cap anyone needs, and bounds the product
	if !(0 <= *gib) || 1024*1024 < *gib {
		return nil, &AgentKeyPolicyError{Message: fmt.Sprintf("%s must be between 0 and 1048576 GiB.", name)}
	}
	byteCount := ByteCount(*gib * float64(Gib))
	return &byteCount, nil
}

// A location token: a lowercase two-letter country code, or a location id.
func normalizeAgentKeyLocation(location string) (string, bool) {
	location = strings.ToLower(strings.TrimSpace(location))
	if len(location) == 2 && 'a' <= location[0] && location[0] <= 'z' && 'a' <= location[1] && location[1] <= 'z' {
		return location, true
	}
	if id, err := server.ParseId(location); err == nil {
		return id.String(), true
	}
	return "", false
}

// The policy args checked and converted, at now. An expiry in the past and a
// payment cap above $100 are refused.
func (self *AgentKeyPolicyArgs) policy(apiKeyId server.Id, networkId server.Id, now time.Time) (*AgentKeyPolicy, *AgentKeyPolicyError) {
	policy := &AgentKeyPolicy{
		ApiKeyId:   apiKeyId,
		NetworkId:  networkId,
		UpdateTime: now,
	}
	var policyErr *AgentKeyPolicyError
	if policy.SpendCapDayNanoUsd, policyErr = agentKeyUsdCap("spend_cap_day_usd", self.SpendCapDayUsd); policyErr != nil {
		return nil, policyErr
	}
	if policy.SpendCapMonthNanoUsd, policyErr = agentKeyUsdCap("spend_cap_month_usd", self.SpendCapMonthUsd); policyErr != nil {
		return nil, policyErr
	}
	if policy.ByteCapDay, policyErr = agentKeyGibCap("byte_cap_day_gib", self.ByteCapDayGib); policyErr != nil {
		return nil, policyErr
	}
	if policy.ByteCapMonth, policyErr = agentKeyGibCap("byte_cap_month_gib", self.ByteCapMonthGib); policyErr != nil {
		return nil, policyErr
	}
	if AgentKeyLocationsMax < len(self.Locations) {
		return nil, &AgentKeyPolicyError{Message: fmt.Sprintf("A key lists at most %d locations.", AgentKeyLocationsMax)}
	}
	for _, location := range self.Locations {
		normal, ok := normalizeAgentKeyLocation(location)
		if !ok {
			return nil, &AgentKeyPolicyError{Message: "Each location is a two-letter country code or a location id."}
		}
		if !slices.Contains(policy.Locations, normal) {
			policy.Locations = append(policy.Locations, normal)
		}
	}
	if self.ExpireTime != nil {
		expireTime := self.ExpireTime.UTC()
		if !now.Before(expireTime) {
			return nil, &AgentKeyPolicyError{Message: "The expiry must be in the future."}
		}
		policy.ExpireTime = &expireTime
	}
	if self.PaymentCapUsd != nil {
		// D-AG-3: "an x402 payment cap up to $100 a payment"
		if !(0 < *self.PaymentCapUsd) || AgentKeyPaymentCapMaxUsd < *self.PaymentCapUsd {
			return nil, &AgentKeyPolicyError{Message: fmt.Sprintf("payment_cap_usd must be more than $0 and at most $%.0f, x402's largest payment.", AgentKeyPaymentCapMaxUsd)}
		}
		paymentCap := UsdToNanoCents(*self.PaymentCapUsd)
		policy.PaymentCapNanoUsd = &paymentCap
	}
	return policy, nil
}

const agentKeyPolicyColumns = `
	api_key_id,
	network_id,
	spend_day_nano_usd,
	spend_month_nano_usd,
	byte_day,
	byte_month,
	locations,
	expire_time,
	revoke_time,
	payment_cap_nano_usd,
	update_time
`

func scanAgentKeyPolicy(row interface{ Scan(dest ...any) error }) *AgentKeyPolicy {
	policy := &AgentKeyPolicy{}
	var spendDay, spendMonth, byteDay, byteMonth, paymentCap *int64
	server.Raise(row.Scan(
		&policy.ApiKeyId,
		&policy.NetworkId,
		&spendDay,
		&spendMonth,
		&byteDay,
		&byteMonth,
		&policy.Locations,
		&policy.ExpireTime,
		&policy.RevokeTime,
		&paymentCap,
		&policy.UpdateTime,
	))
	policy.SpendCapDayNanoUsd = spendDay
	policy.SpendCapMonthNanoUsd = spendMonth
	if byteDay != nil {
		byteCount := ByteCount(*byteDay)
		policy.ByteCapDay = &byteCount
	}
	if byteMonth != nil {
		byteCount := ByteCount(*byteMonth)
		policy.ByteCapMonth = &byteCount
	}
	policy.PaymentCapNanoUsd = paymentCap
	if policy.ExpireTime != nil {
		utc := policy.ExpireTime.UTC()
		policy.ExpireTime = &utc
	}
	if policy.RevokeTime != nil {
		utc := policy.RevokeTime.UTC()
		policy.RevokeTime = &utc
	}
	policy.UpdateTime = policy.UpdateTime.UTC()
	return policy
}

func optionalByteCount(byteCount *ByteCount) *int64 {
	if byteCount == nil {
		return nil
	}
	value := int64(*byteCount)
	return &value
}

// Writes the key's policy in tx, replacing its caps, locations, expiry and
// payment cap; a revoke already set stays set.
func setAgentKeyPolicyInTx(ctx context.Context, tx server.PgTx, policy *AgentKeyPolicy) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO account_api_key_policy (`+agentKeyPolicyColumns+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULL, $9, $10)
			ON CONFLICT (api_key_id) DO UPDATE
			SET
				spend_day_nano_usd = EXCLUDED.spend_day_nano_usd,
				spend_month_nano_usd = EXCLUDED.spend_month_nano_usd,
				byte_day = EXCLUDED.byte_day,
				byte_month = EXCLUDED.byte_month,
				locations = EXCLUDED.locations,
				expire_time = EXCLUDED.expire_time,
				payment_cap_nano_usd = EXCLUDED.payment_cap_nano_usd,
				update_time = EXCLUDED.update_time
		`,
		policy.ApiKeyId,
		policy.NetworkId,
		policy.SpendCapDayNanoUsd,
		policy.SpendCapMonthNanoUsd,
		optionalByteCount(policy.ByteCapDay),
		optionalByteCount(policy.ByteCapMonth),
		policy.Locations,
		policy.ExpireTime,
		policy.PaymentCapNanoUsd,
		policy.UpdateTime,
	))
	if policy.ExpireTime != nil {
		scheduleAgentKeyEndInTx(ctx, tx, policy.NetworkId, policy.ApiKeyId, *policy.ExpireTime)
	}
}

// The key's policy, or nil when it has none.
func GetAgentKeyPolicy(ctx context.Context, apiKeyId server.Id) (policy *AgentKeyPolicy) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+agentKeyPolicyColumns+` FROM account_api_key_policy WHERE api_key_id = $1`,
			apiKeyId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				policy = scanAgentKeyPolicy(result)
			}
		})
	})
	return
}

// Every policy of the network's keys, by key.
func getAgentKeyPoliciesInTx(ctx context.Context, tx server.PgTx, networkId server.Id) map[server.Id]*AgentKeyPolicy {
	policies := map[server.Id]*AgentKeyPolicy{}
	result, err := tx.Query(
		ctx,
		`SELECT `+agentKeyPolicyColumns+` FROM account_api_key_policy WHERE network_id = $1`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			policy := scanAgentKeyPolicy(result)
			policies[policy.ApiKeyId] = policy
		}
	})
	return policies
}

// ----- the usable cache: revoke and expiry for MCP tokens -----

type apiKeyUsableEntry struct {
	usable bool
	expiry time.Time
}

var apiKeyUsableCache = struct {
	sync.Mutex
	entries map[server.Id]apiKeyUsableEntry
}{entries: map[server.Id]apiKeyUsableEntry{}}

// Whether the key still exists and is neither revoked nor expired, through a
// cache of ApiKeyUsableCacheTtl, for the readers that hold a token minted for
// the key rather than the key (the MCP). A read that fails answers false: a
// key whose state cannot be read signs in nowhere.
func ApiKeyUsable(ctx context.Context, apiKeyId server.Id) (usable bool) {
	now := server.NowUtc()
	apiKeyUsableCache.Lock()
	entry, ok := apiKeyUsableCache.entries[apiKeyId]
	apiKeyUsableCache.Unlock()
	if ok && now.Before(entry.expiry) {
		return entry.usable
	}

	server.HandleError(func() {
		usable = apiKeyUsableNow(ctx, apiKeyId, now)
	}, func(err error) {
		glog.Infof("[api key]usable read of %s failed: %s\n", apiKeyId, err)
		usable = false
	})

	apiKeyUsableCache.Lock()
	defer apiKeyUsableCache.Unlock()
	// a cache, not a registry
	if 100_000 <= len(apiKeyUsableCache.entries) {
		apiKeyUsableCache.entries = map[server.Id]apiKeyUsableEntry{}
	}
	apiKeyUsableCache.entries[apiKeyId] = apiKeyUsableEntry{usable: usable, expiry: now.Add(ApiKeyUsableCacheTtl)}
	return
}

func apiKeyUsableNow(ctx context.Context, apiKeyId server.Id, now time.Time) (usable bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1 FROM account_api_key
					LEFT JOIN account_api_key_policy ON
						account_api_key_policy.api_key_id = account_api_key.api_key_id
					WHERE
						account_api_key.api_key_id = $1 AND
						account_api_key_policy.revoke_time IS NULL AND
						(account_api_key_policy.expire_time IS NULL OR $2 < account_api_key_policy.expire_time)
				)
			`,
			apiKeyId,
			now,
		).Scan(&usable))
	})
	return
}

// Drops this process's cached verdict for the key, after its revoke.
func forgetApiKeyUsable(apiKeyId server.Id) {
	apiKeyUsableCache.Lock()
	defer apiKeyUsableCache.Unlock()
	delete(apiKeyUsableCache.entries, apiKeyId)
}

// ----- revoke and policy updates -----

type SetApiKeyPolicyArgs struct {
	ApiKeyId server.Id          `json:"id"`
	Policy   AgentKeyPolicyArgs `json:"policy"`
}

type SetApiKeyPolicyResult struct {
	Policy *AgentKeyPolicy      `json:"policy,omitempty"`
	Error  *AgentKeyPolicyError `json:"error,omitempty"`
}

var errApiKeySessionManagesKeys = errors.New("403 An API key cannot manage keys; sign in as the network.")

// Whether err is the refusal of a key managing keys it may not, answered 403.
func ApiKeyManagementRefused(err error) bool {
	return errors.Is(err, errApiKeySessionManagesKeys)
}

// The refusal of an agent key asking for a sign-in code (AuthCodeCreate): the
// code signs in as the network, past every cap of the key.
var errAgentKeyCreatesNoAuthCode = errors.New("403 An agent key cannot create a sign-in code; sign in as the network.")

// Whether the session signed in with an agent key, an API key with a policy:
// the key itself, or a token minted for it. A key without a policy, and every
// other credential, is not one.
func agentKeySession(clientSession *session.ClientSession) bool {
	return clientSession != nil && clientSession.ApiKeyId != nil &&
		GetAgentKeyPolicy(clientSession.Ctx, *clientSession.ApiKeyId) != nil
}

// A key's caps, locations, expiry and payment cap, set by the network's
// Owner, or in an agent-only network by the agent signed in as its account.
// Never by an API key: a key cannot widen its own caps.
func SetApiKeyPolicy(args *SetApiKeyPolicyArgs, clientSession *session.ClientSession) (*SetApiKeyPolicyResult, error) {
	if clientSession.ApiKeyAuthenticated || clientSession.ApiKeyId != nil {
		return nil, errApiKeySessionManagesKeys
	}
	networkId := clientSession.ByJwt.NetworkId
	now := server.NowUtc()
	policy, policyErr := args.Policy.policy(args.ApiKeyId, networkId, now)
	if policyErr != nil {
		return &SetApiKeyPolicyResult{Error: policyErr}, nil
	}
	found := false
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		found = apiKeyOfNetworkInTx(clientSession.Ctx, tx, networkId, args.ApiKeyId)
		if !found {
			return
		}
		setAgentKeyPolicyInTx(clientSession.Ctx, tx, policy)
		recordAccountChangeInTx(clientSession.Ctx, tx, networkId, AccountChangeTrail{
			Change:    AccountChangeApiKeyPolicy,
			SubjectId: args.ApiKeyId.String(),
		})
	})
	if !found {
		return &SetApiKeyPolicyResult{Error: &AgentKeyPolicyError{Message: "No such key."}}, nil
	}
	forgetApiKeyUsable(args.ApiKeyId)
	return &SetApiKeyPolicyResult{Policy: GetAgentKeyPolicy(clientSession.Ctx, args.ApiKeyId)}, nil
}

func apiKeyOfNetworkInTx(ctx context.Context, tx server.PgTx, networkId server.Id, apiKeyId server.Id) (found bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM account_api_key WHERE api_key_id = $1 AND network_id = $2)`,
		apiKeyId,
		networkId,
	).Scan(&found))
	return
}

type RevokeApiKeyArgs struct {
	ApiKeyId server.Id `json:"id"`
}

type RevokeApiKeyResult struct {
	RevokeTime *time.Time `json:"revoke_time,omitempty"`
	// the clients and proxies the key opened that the revoke removed
	RemovedClientCount int                  `json:"removed_client_count"`
	Error              *AgentKeyPolicyError `json:"error,omitempty"`
}

// One-switch revoke (D-AG-3): the key signs in nowhere from now on, and every
// client and proxy it opened is removed now. The key's row stays, revoked, so
// its usage keeps its name; deleting it is the separate remove. A revoked key
// stays revoked: a second revoke keeps the first time. A key may revoke itself;
// it may revoke no other.
func RevokeApiKey(args *RevokeApiKeyArgs, clientSession *session.ClientSession) (*RevokeApiKeyResult, error) {
	if (clientSession.ApiKeyAuthenticated || clientSession.ApiKeyId != nil) &&
		(clientSession.ApiKeyId == nil || *clientSession.ApiKeyId != args.ApiKeyId) {
		return nil, errApiKeySessionManagesKeys
	}
	networkId := clientSession.ByJwt.NetworkId
	now := server.NowUtc()
	var revokeTime *time.Time
	var clientIds []server.Id
	found := false
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		revokeTime = nil
		clientIds = nil
		found = apiKeyOfNetworkInTx(clientSession.Ctx, tx, networkId, args.ApiKeyId)
		if !found {
			return
		}
		revoked := false
		server.Raise(tx.QueryRow(
			clientSession.Ctx,
			`SELECT EXISTS (SELECT 1 FROM account_api_key_policy WHERE api_key_id = $1 AND revoke_time IS NOT NULL)`,
			args.ApiKeyId,
		).Scan(&revoked))
		if !revoked {
			recordAccountChangeInTx(clientSession.Ctx, tx, networkId, AccountChangeTrail{
				Change:    AccountChangeApiKeyRevoked,
				SubjectId: args.ApiKeyId.String(),
			})
		}
		server.Raise(tx.QueryRow(
			clientSession.Ctx,
			`
				INSERT INTO account_api_key_policy (api_key_id, network_id, revoke_time, update_time)
				VALUES ($1, $2, $3, $3)
				ON CONFLICT (api_key_id) DO UPDATE
				SET
					revoke_time = COALESCE(account_api_key_policy.revoke_time, EXCLUDED.revoke_time),
					update_time = EXCLUDED.update_time
				RETURNING revoke_time
			`,
			args.ApiKeyId,
			networkId,
			now,
		).Scan(&revokeTime))
		clientIds = apiKeyClientIdsInTx(clientSession.Ctx, tx, networkId, args.ApiKeyId)
		scheduleAgentKeyEndInTx(clientSession.Ctx, tx, networkId, args.ApiKeyId, now.Add(agentKeyRevokeTaskDelay))
	})
	if !found {
		return &RevokeApiKeyResult{Error: &AgentKeyPolicyError{Message: "No such key."}}, nil
	}
	forgetApiKeyUsable(args.ApiKeyId)
	if revokeTime != nil {
		utc := revokeTime.UTC()
		revokeTime = &utc
	}

	removed := 0
	if 0 < len(clientIds) {
		// the removal acts as the network: a key's own session would remove
		// only clients it is the parent of
		ownerSession := clientSession
		if clientSession.ApiKeyAuthenticated || clientSession.ApiKeyId != nil {
			ownerSession = session.NewLocalClientSession(clientSession.Ctx, "", clientSession.ByJwt)
		}
		for chunk := range slices.Chunk(clientIds, MaxRemoveNetworkClientsCount) {
			if _, err := RemoveNetworkClients(&RemoveNetworkClientsArgs{ClientIds: chunk}, ownerSession); err != nil {
				glog.Errorf("[api key]revoke of %s: removing its clients failed: %s\n", args.ApiKeyId, err)
				return nil, fmt.Errorf("503 The key is revoked, and removing its proxies failed; revoke it again to retry.")
			}
			removed += len(chunk)
		}
	}
	return &RevokeApiKeyResult{RevokeTime: revokeTime, RemovedClientCount: removed}, nil
}

// ----- the clients a key opened -----

func apiKeyClientIdsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, apiKeyId server.Id) (clientIds []server.Id) {
	result, err := tx.Query(
		ctx,
		`
			SELECT account_api_key_client.client_id
			FROM account_api_key_client
			INNER JOIN network_client ON
				network_client.client_id = account_api_key_client.client_id AND
				network_client.active
			WHERE account_api_key_client.api_key_id = $1 AND account_api_key_client.network_id = $2
		`,
		apiKeyId,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var clientId server.Id
			server.Raise(result.Scan(&clientId))
			clientIds = append(clientIds, clientId)
		}
	})
	return
}

// Whether the key opened the client, of the network.
func apiKeyOpenedClientInTx(ctx context.Context, tx server.PgTx, apiKeyId server.Id, networkId server.Id, clientId server.Id) (opened bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1 FROM account_api_key_client
				WHERE client_id = $1 AND api_key_id = $2 AND network_id = $3
			)
		`,
		clientId,
		apiKeyId,
		networkId,
	).Scan(&opened))
	return
}

// Records that the key opened the client, in the transaction that creates it,
// so no client of the key exists unrecorded: its revoke removes the client,
// the usage drain counts its bytes to the key, and its token is held to the
// key's limits (agentKeyOfClient). A key that ended since its admission is
// refused here, which rolls the client back (agent_key_end.go).
func recordApiKeyClientInTx(ctx context.Context, tx server.PgTx, apiKeyId server.Id, networkId server.Id, clientId server.Id) {
	if ended, _ := lockAgentKeyEndInTx(ctx, tx, apiKeyId, false); ended {
		server.Raise(&proxyClientLimitRefusalError{
			refusal: &AuthNetworkClientError{
				AgentKeyRefused: AgentKeyRefusalRevoked,
				Message:         AgentKeyRefusalMessage(ctx, apiKeyId, AgentKeyRefusalRevoked),
			},
		})
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO account_api_key_client (client_id, api_key_id, network_id, create_time)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (client_id) DO NOTHING
		`,
		clientId,
		apiKeyId,
		networkId,
		server.NowUtc(),
	))
}

// ----- the checks a key's caps make -----

// Why a key may not do something, named for the agent; "" when it may.
type AgentKeyRefusal = string

const (
	AgentKeyRefusalNone       AgentKeyRefusal = ""
	AgentKeyRefusalRevoked    AgentKeyRefusal = "key_revoked"
	AgentKeyRefusalLocation   AgentKeyRefusal = "key_location"
	AgentKeyRefusalSpendCap   AgentKeyRefusal = "key_spend_cap"
	AgentKeyRefusalByteCap    AgentKeyRefusal = "key_byte_cap"
	AgentKeyRefusalPaymentCap AgentKeyRefusal = "key_payment_cap"
)

// Whether location is one the key's policy allows. A key with no locations
// allows any. With locations, only a location the server resolves by its id
// can be checked, so a location group, a device or the best available is
// refused, beside a location id too: the key could not tell where it would
// leave.
func agentKeyLocationAllowed(ctx context.Context, policy *AgentKeyPolicy, location *sdk.ConnectLocation) bool {
	if policy == nil || len(policy.Locations) == 0 {
		return true
	}
	locationId, ok := onlyLocationId(location)
	if !ok {
		return false
	}
	resolved := GetLocation(ctx, locationId)
	if resolved == nil {
		return false
	}
	return agentKeyLocationMatches(policy.Locations, resolved) ||
		agentKeyLocationMatches(getKeptAgentKeyLocations(ctx, policy.Locations), resolved)
}

// The places a key allows by an id whose row was merged away since, as the
// tokens of the rows they were merged into (location_merge_model.go).
func getKeptAgentKeyLocations(ctx context.Context, allowed []string) []string {
	locationIds := []server.Id{}
	for _, token := range allowed {
		if locationId, err := server.ParseId(token); err == nil {
			locationIds = append(locationIds, locationId)
		}
	}
	if len(locationIds) == 0 {
		return nil
	}
	kept := []string{}
	for _, keptLocationId := range getKeptLocationIds(ctx, locationIds) {
		kept = append(kept, keptLocationId.String())
	}
	return kept
}

// Pure: the location id of a location that names a location id and nothing
// else to connect to.
func onlyLocationId(location *sdk.ConnectLocation) (locationId server.Id, ok bool) {
	if location == nil || location.ConnectLocationId == nil || location.NetworkPeer {
		return server.Id{}, false
	}
	connectLocationId := location.ConnectLocationId
	if connectLocationId.LocationId == nil || connectLocationId.ClientId != nil ||
		connectLocationId.LocationGroupId != nil || connectLocationId.BestAvailable {
		return server.Id{}, false
	}
	locationId, err := server.IdFromBytes(connectLocationId.LocationId.Bytes())
	return locationId, err == nil
}

// Pure: whether the resolved location, or a place it is filed under, is one of
// the allowed tokens.
func agentKeyLocationMatches(allowed []string, location *Location) bool {
	var zero server.Id
	candidates := []string{strings.ToLower(location.CountryCode)}
	for _, id := range []server.Id{location.LocationId, location.CityLocationId, location.RegionLocationId, location.CountryLocationId} {
		if id != zero {
			candidates = append(candidates, id.String())
		}
	}
	for _, candidate := range candidates {
		if candidate != "" && slices.Contains(allowed, candidate) {
			return true
		}
	}
	return false
}

// What the key has spent or reserved today and this month, including its
// x402 purchases and its compute charges (account_api_key_usage_day), with the
// day and month in UTC.
type agentKeySpent struct {
	dayNanoUsd   int64
	monthNanoUsd int64
	dayBytes     ByteCount
	monthBytes   ByteCount
}

func getAgentKeySpent(ctx context.Context, networkId server.Id, apiKeyId server.Id, now time.Time) (spent agentKeySpent) {
	server.Db(ctx, func(conn server.PgConn) {
		spent = agentKeySpentInConn(ctx, conn, networkId, apiKeyId, now)
	})
	return
}

// A single snapshot counts a hold or its posted usage exactly once. Bound
// both ends of the month so a delayed record stays in its original period.
func agentKeySpentInConn(ctx context.Context, db server.PgQuerier, networkId server.Id, apiKeyId server.Id, now time.Time) (spent agentKeySpent) {
	day := apiKeyUsageDay(now)
	monthStart := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
	server.Raise(db.QueryRow(ctx, `
        SELECT
            COALESCE(SUM(amount) FILTER (WHERE day=$3::date),0),
            COALESCE(SUM(amount),0),
            COALESCE(SUM(byte_count) FILTER (WHERE day=$3::date),0),
            COALESCE(SUM(byte_count),0)
        FROM (
            SELECT day,purchase_nano_usd+charge_nano_usd AS amount,byte_count
            FROM account_api_key_usage_day
            WHERE network_id=$1 AND api_key_id=$2 AND $4::date<=day AND day<$5::date
            UNION ALL
            SELECT admitted_at::date,amount_nano_usd,0
            FROM agent_spend
            WHERE network_id=$1 AND api_key_id=$2 AND $4::timestamp<=admitted_at AND admitted_at<$5::timestamp
                AND state NOT IN ('posted','refused')
        ) spend
    `, networkId, apiKeyId, day, monthStart, monthStart.AddDate(0, 1, 0)).Scan(&spent.dayNanoUsd, &spent.monthNanoUsd, &spent.dayBytes, &spent.monthBytes))
	return
}

// Pure: whether spending amountNanoUsd more keeps the key within its spend caps.
func agentKeySpendWithin(policy *AgentKeyPolicy, spent agentKeySpent, amountNanoUsd int64) bool {
	if policy == nil {
		return true
	}
	if policy.SpendCapDayNanoUsd != nil && *policy.SpendCapDayNanoUsd-spent.dayNanoUsd < amountNanoUsd {
		return false
	}
	if policy.SpendCapMonthNanoUsd != nil && *policy.SpendCapMonthNanoUsd-spent.monthNanoUsd < amountNanoUsd {
		return false
	}
	return true
}

// Pure: whether the key has transfer left under its caps.
func agentKeyBytesWithin(policy *AgentKeyPolicy, spent agentKeySpent) bool {
	if policy == nil {
		return true
	}
	if policy.ByteCapDay != nil && *policy.ByteCapDay <= spent.dayBytes {
		return false
	}
	if policy.ByteCapMonth != nil && *policy.ByteCapMonth <= spent.monthBytes {
		return false
	}
	return true
}

// Whether the key may spend amountNanoUsd now: a purchase by x402, or a
// compute charge (an enclave's start, a model call, a search) the caller is
// about to make for it (track C's enclave and the compute service ask this
// before they run). A key with no policy may. A revoked or expired key may not.
func CheckAgentKeySpend(ctx context.Context, networkId server.Id, apiKeyId server.Id, amountNanoUsd int64) AgentKeyRefusal {
	policy := GetAgentKeyPolicy(ctx, apiKeyId)
	now := server.NowUtc()
	if !policy.UsableAt(now) {
		return AgentKeyRefusalRevoked
	}
	if policy == nil || (policy.SpendCapDayNanoUsd == nil && policy.SpendCapMonthNanoUsd == nil) {
		return AgentKeyRefusalNone
	}
	if !agentKeySpendWithin(policy, getAgentKeySpent(ctx, networkId, apiKeyId, now), amountNanoUsd) {
		return AgentKeyRefusalSpendCap
	}
	return AgentKeyRefusalNone
}

// Whether one x402 payment of priceUsd made with the key is within its payment
// cap and its spend caps.
func CheckAgentKeyPayment(ctx context.Context, networkId server.Id, apiKeyId server.Id, priceUsd float64) AgentKeyRefusal {
	policy := GetAgentKeyPolicy(ctx, apiKeyId)
	if capUsd, ok := policy.PaymentCapUsd(); ok && capUsd < priceUsd {
		return AgentKeyRefusalPaymentCap
	}
	return CheckAgentKeySpend(ctx, networkId, apiKeyId, UsdToNanoCents(priceUsd))
}

// Whether the key may open a client, at location for a proxy: usable, within
// its transfer caps, and at one of its locations.
func CheckAgentKeyClientCreate(ctx context.Context, networkId server.Id, apiKeyId server.Id, location *sdk.ConnectLocation) AgentKeyRefusal {
	policy := GetAgentKeyPolicy(ctx, apiKeyId)
	now := server.NowUtc()
	if !policy.UsableAt(now) {
		return AgentKeyRefusalRevoked
	}
	if policy == nil {
		return AgentKeyRefusalNone
	}
	if !agentKeyLocationAllowed(ctx, policy, location) {
		return AgentKeyRefusalLocation
	}
	if policy.ByteCapDay != nil || policy.ByteCapMonth != nil {
		if !agentKeyBytesWithin(policy, getAgentKeySpent(ctx, networkId, apiKeyId, now)) {
			return AgentKeyRefusalByteCap
		}
	}
	return AgentKeyRefusalNone
}

// The message for a refusal, naming what the key allows.
func AgentKeyRefusalMessage(ctx context.Context, apiKeyId server.Id, refusal AgentKeyRefusal) string {
	switch refusal {
	case AgentKeyRefusalRevoked:
		return "This agent key is revoked or expired."
	case AgentKeyRefusalLocation:
		policy := GetAgentKeyPolicy(ctx, apiKeyId)
		if policy != nil {
			return fmt.Sprintf("This agent key allows only these locations: %s.", strings.Join(policy.Locations, ", "))
		}
		return "This agent key does not allow that location."
	case AgentKeyRefusalSpendCap:
		return "This agent key is at its spend cap."
	case AgentKeyRefusalByteCap:
		return "This agent key is at its transfer cap."
	case AgentKeyRefusalPaymentCap:
		policy := GetAgentKeyPolicy(ctx, apiKeyId)
		if capUsd, ok := policy.PaymentCapUsd(); ok {
			return fmt.Sprintf("This agent key's x402 payment cap is $%.2f a payment.", capUsd)
		}
		return "This agent key's x402 payment cap refuses that payment."
	}
	return ""
}

// The name a key may be given, as CreateApiKey checks it.
func agentKeyNameProblem(name string) string {
	if MaxApiKeyNameLength < utf8.RuneCountInString(name) {
		return fmt.Sprintf("Name is too long (limit %d characters).", MaxApiKeyNameLength)
	}
	if strings.ContainsRune(name, 0) {
		return "Name contains a NUL character."
	}
	return ""
}
