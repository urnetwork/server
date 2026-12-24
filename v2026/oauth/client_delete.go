package oauth

// Deleting registered clients by explicit id (`bringyourctl oauth
// client-delete`, owner 2026-12-15): an operator removes clients an outside
// tester registered under deceptive or markup names, and nothing else.
//
// The operator names every client id. A plan reads each named client and every
// row that refers to it, grouped by the network the row belongs to: remembered
// consents, authorization codes and refresh tokens. The plan refuses when
//   - a named client is not registered, so a typo or a stale list deletes
//     nothing;
//   - a named client is preregistered: URnetwork's own clients are never
//     deleted here;
//   - a consent, code or refresh token of a named client belongs to a network
//     the operator did not allow, so a client someone else uses is never
//     deleted. Every row counts, revoked and expired ones included: a revoked
//     token of another network still says another network used the client.
//
// A plan that refuses nothing has a digest. The digest binds the named ids,
// the allowed networks, each client's identity (type, name, creation) and the
// row counts per network; a commit reads the plan again under a lock on the
// client rows and deletes only when the digest is the one its dry run printed.
// A consent, code or token written between the dry run and the commit changes
// a count, so the commit refuses.
//
// A commit, in one transaction: the clients' consents and codes are deleted,
// their open refresh tokens revoked (the rows are kept until the reaper's
// expiry, as a rotation keeps them), and the client rows deleted. Every lookup
// reads oauth_client (loadClient), so a deleted client is unknown to the next
// authorization, token or revocation request. A cimd client is a cached copy
// of a document on its own host: an authorization that names its url again
// fetches the document again and caches a new row, as for any first use.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// The most clients one plan names.
const ClientDeleteMaxClients = 500

var ErrClientDeleteRefused = errors.New("oauth client-delete: refused; nothing was deleted")

var ErrClientDeleteDigestMismatch = errors.New("oauth client-delete: --expect is not the digest of these clients as they are now; nothing was deleted; run the dry run again")

// The rows of one network that refer to a named client.
type ClientDeleteUse struct {
	NetworkId server.Id `json:"network_id"`
	Consents  int64     `json:"consents"`
	Codes     int64     `json:"codes"`
	// every refresh token row, revoked and expired ones included
	RefreshTokens int64 `json:"refresh_tokens"`
	// the refresh tokens neither revoked nor expired at the plan's time:
	// printed, not digested, since expiry moves it without any write
	OpenRefreshTokens int64 `json:"-"`
	Allowed           bool  `json:"-"`
}

// One named client as the plan read it.
type ClientDeleteClient struct {
	ClientId   string    `json:"client_id"`
	Registered bool      `json:"registered"`
	ClientType string    `json:"client_type"`
	ClientName string    `json:"client_name"`
	CreateTime time.Time `json:"create_time"`
	// ordered by network id
	Uses []*ClientDeleteUse `json:"uses"`
}

type ClientDeletePlan struct {
	Time time.Time
	// sorted, without repeats
	ClientIds       []string
	AllowNetworkIds []server.Id
	// in the order of ClientIds
	Clients  []*ClientDeleteClient
	Refusals []string
	// set when nothing is refused
	Digest string
}

func (self *ClientDeletePlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

// What a commit did.
type ClientDeleteResult struct {
	Plan                     *ClientDeletePlan
	Time                     time.Time
	DeletedClientCount       int64
	DeletedConsentCount      int64
	DeletedCodeCount         int64
	RevokedRefreshTokenCount int64
}

// The ids sorted, without repeats.
func normalizeClientDeleteIds(clientIds []string, allowNetworkIds []server.Id) ([]string, []server.Id) {
	ids := slices.Clone(clientIds)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	allow := slices.Clone(allowNetworkIds)
	slices.SortFunc(allow, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})
	allow = slices.CompactFunc(allow, func(a server.Id, b server.Id) bool {
		return a == b
	})
	return ids, allow
}

// Decides the plan from what it read: the refusals, else the digest.
func decideClientDelete(plan *ClientDeletePlan) {
	plan.Refusals = nil
	plan.Digest = ""
	if len(plan.ClientIds) == 0 {
		plan.refuse("no client id is named")
	}
	if ClientDeleteMaxClients < len(plan.ClientIds) {
		plan.refuse("%d client ids are named; one run deletes at most %d", len(plan.ClientIds), ClientDeleteMaxClients)
	}
	allowed := map[server.Id]bool{}
	for _, networkId := range plan.AllowNetworkIds {
		allowed[networkId] = true
	}
	for _, client := range plan.Clients {
		if !client.Registered {
			plan.refuse("client %q is not registered", client.ClientId)
			continue
		}
		if client.ClientType == ClientTypePreregistered {
			plan.refuse("client %q is preregistered: URnetwork's own clients are never deleted here", client.ClientId)
		}
		for _, use := range client.Uses {
			use.Allowed = allowed[use.NetworkId]
			if !use.Allowed {
				plan.refuse(
					"client %q has %d consents, %d codes and %d refresh tokens of network %s, which --allow_network_ids does not name",
					client.ClientId,
					use.Consents,
					use.Codes,
					use.RefreshTokens,
					use.NetworkId,
				)
			}
		}
	}
	if len(plan.Refusals) == 0 {
		plan.Digest = clientDeleteDigest(plan)
	}
}

// The digest of the named ids, the allowed networks, each client's identity and
// its row counts per network.
func clientDeleteDigest(plan *ClientDeletePlan) string {
	type digestClient struct {
		ClientId   string             `json:"client_id"`
		Registered bool               `json:"registered"`
		ClientType string             `json:"client_type"`
		ClientName string             `json:"client_name"`
		CreateTime string             `json:"create_time"`
		Uses       []*ClientDeleteUse `json:"uses"`
	}
	allow := []string{}
	for _, networkId := range plan.AllowNetworkIds {
		allow = append(allow, networkId.String())
	}
	clients := []*digestClient{}
	for _, client := range plan.Clients {
		clients = append(clients, &digestClient{
			ClientId:   client.ClientId,
			Registered: client.Registered,
			ClientType: client.ClientType,
			ClientName: client.ClientName,
			CreateTime: client.CreateTime.UTC().Format(time.RFC3339Nano),
			Uses:       client.Uses,
		})
	}
	encoded, err := json.Marshal(map[string]any{
		"command":           "bringyourctl oauth client-delete",
		"client_ids":        plan.ClientIds,
		"allow_network_ids": allow,
		"clients":           clients,
	})
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// Reads the named clients and their rows at now, in the caller's transaction,
// and decides. With lock, the client rows are locked until the transaction
// ends.
func readClientDeletePlanInTx(
	ctx context.Context,
	tx server.PgTx,
	clientIds []string,
	allowNetworkIds []server.Id,
	now time.Time,
	lock bool,
) *ClientDeletePlan {
	ids, allow := normalizeClientDeleteIds(clientIds, allowNetworkIds)
	plan := &ClientDeletePlan{
		Time:            now,
		ClientIds:       ids,
		AllowNetworkIds: allow,
		Clients:         []*ClientDeleteClient{},
	}
	clients := map[string]*ClientDeleteClient{}
	for _, clientId := range ids {
		client := &ClientDeleteClient{
			ClientId: clientId,
			Uses:     []*ClientDeleteUse{},
		}
		clients[clientId] = client
		plan.Clients = append(plan.Clients, client)
	}
	if len(ids) == 0 || ClientDeleteMaxClients < len(ids) {
		decideClientDelete(plan)
		return plan
	}

	lockClause := ""
	if lock {
		lockClause = "ORDER BY client_id FOR UPDATE"
	}
	result, err := tx.Query(
		ctx,
		`
		SELECT client_id, client_type, client_name, create_time
		FROM oauth_client
		WHERE client_id = ANY($1::varchar[])
		`+lockClause,
		ids,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var (
				clientId   string
				clientType string
				clientName *string
				createTime time.Time
			)
			server.Raise(result.Scan(&clientId, &clientType, &clientName, &createTime))
			client := clients[clientId]
			if client == nil {
				continue
			}
			client.Registered = true
			client.ClientType = clientType
			if clientName != nil {
				client.ClientName = *clientName
			}
			client.CreateTime = createTime.UTC()
		}
	})

	uses := map[string]map[server.Id]*ClientDeleteUse{}
	use := func(clientId string, networkId server.Id) *ClientDeleteUse {
		byNetwork, ok := uses[clientId]
		if !ok {
			byNetwork = map[server.Id]*ClientDeleteUse{}
			uses[clientId] = byNetwork
		}
		u, ok := byNetwork[networkId]
		if !ok {
			u = &ClientDeleteUse{NetworkId: networkId}
			byNetwork[networkId] = u
		}
		return u
	}
	// each query reads (client_id, network_id, rows, open rows)
	countRows := func(apply func(u *ClientDeleteUse, count int64, open int64), sql string, args ...any) {
		result, err := tx.Query(ctx, sql, args...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var (
					clientId  string
					networkId server.Id
					count     int64
					open      int64
				)
				server.Raise(result.Scan(&clientId, &networkId, &count, &open))
				apply(use(clientId, networkId), count, open)
			}
		})
	}
	countRows(
		func(u *ClientDeleteUse, count int64, open int64) {
			u.Consents = count
		},
		`
		SELECT client_id, network_id, COUNT(*), 0::bigint
		FROM oauth_consent
		WHERE client_id = ANY($1::varchar[])
		GROUP BY client_id, network_id
		`,
		ids,
	)
	countRows(
		func(u *ClientDeleteUse, count int64, open int64) {
			u.Codes = count
		},
		`
		SELECT client_id, network_id, COUNT(*), 0::bigint
		FROM oauth_authorization_code
		WHERE client_id = ANY($1::varchar[])
		GROUP BY client_id, network_id
		`,
		ids,
	)
	countRows(
		func(u *ClientDeleteUse, count int64, open int64) {
			u.RefreshTokens = count
			u.OpenRefreshTokens = open
		},
		`
		SELECT
			client_id,
			network_id,
			COUNT(*),
			COUNT(*) FILTER (WHERE revoke_time IS NULL AND $2::timestamp < expire_time)
		FROM oauth_refresh_token
		WHERE client_id = ANY($1::varchar[])
		GROUP BY client_id, network_id
		`,
		ids,
		now,
	)

	for _, client := range plan.Clients {
		for _, u := range uses[client.ClientId] {
			client.Uses = append(client.Uses, u)
		}
		slices.SortFunc(client.Uses, func(a *ClientDeleteUse, b *ClientDeleteUse) int {
			return a.NetworkId.Cmp(b.NetworkId)
		})
	}
	decideClientDelete(plan)
	return plan
}

// The dry run: the plan in one read-only transaction.
func PlanClientDelete(ctx context.Context, clientIds []string, allowNetworkIds []server.Id) (plan *ClientDeletePlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readClientDeletePlanInTx(ctx, tx, clientIds, allowNetworkIds, server.NowUtc(), false)
		}, pgx.ReadOnly)
	}, func(err error) {
		plan = nil
		returnErr = err
	})
	return
}

// Deletes the clients when the plan read under the lock has the digest expect.
// Returns the plan it read, and an error when it refuses or fails, in which
// case nothing was deleted.
func CommitClientDelete(
	ctx context.Context,
	clientIds []string,
	allowNetworkIds []server.Id,
	expect string,
) (result *ClientDeleteResult, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			result, returnErr = commitClientDeleteInTx(ctx, tx, clientIds, allowNetworkIds, expect, server.NowUtc())
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if result != nil {
			// the transaction rolled back: nothing was deleted
			result = &ClientDeleteResult{Plan: result.Plan, Time: result.Time}
		}
		returnErr = err
	})
	return
}

// The body of a commit. Every refusal returns before the first write, so the
// transaction ends having written nothing; a failure after the first write
// raises, which rolls the whole commit back.
func commitClientDeleteInTx(
	ctx context.Context,
	tx server.PgTx,
	clientIds []string,
	allowNetworkIds []server.Id,
	expect string,
	now time.Time,
) (*ClientDeleteResult, error) {
	plan := readClientDeletePlanInTx(ctx, tx, clientIds, allowNetworkIds, now, true)
	result := &ClientDeleteResult{
		Plan: plan,
		Time: now,
	}
	if 0 < len(plan.Refusals) {
		return result, ErrClientDeleteRefused
	}
	if expect == "" || plan.Digest != expect {
		return result, ErrClientDeleteDigestMismatch
	}

	ids := plan.ClientIds
	result.DeletedConsentCount = server.RaisePgResult(tx.Exec(
		ctx,
		`
		DELETE FROM oauth_consent
		WHERE client_id = ANY($1::varchar[])
		`,
		ids,
	)).RowsAffected()
	result.DeletedCodeCount = server.RaisePgResult(tx.Exec(
		ctx,
		`
		DELETE FROM oauth_authorization_code
		WHERE client_id = ANY($1::varchar[])
		`,
		ids,
	)).RowsAffected()
	result.RevokedRefreshTokenCount = server.RaisePgResult(tx.Exec(
		ctx,
		`
		UPDATE oauth_refresh_token
		SET revoke_time = $2
		WHERE client_id = ANY($1::varchar[]) AND revoke_time IS NULL
		`,
		ids,
		now,
	)).RowsAffected()
	result.DeletedClientCount = server.RaisePgResult(tx.Exec(
		ctx,
		`
		DELETE FROM oauth_client
		WHERE client_id = ANY($1::varchar[])
		`,
		ids,
	)).RowsAffected()
	if result.DeletedClientCount != int64(len(ids)) {
		server.Raise(fmt.Errorf("oauth client-delete: %d of %d client rows deleted; nothing was deleted", result.DeletedClientCount, len(ids)))
	}
	return result, nil
}

// A client id as an operator may name it: no space or control character, at
// most the column's 1024 characters.
func ValidClientDeleteId(clientId string) error {
	if clientId == "" {
		return errors.New("empty client id")
	}
	if 1024 < len(clientId) {
		return fmt.Errorf("client id longer than 1024 characters")
	}
	if strings.IndexFunc(clientId, func(r rune) bool {
		return r <= ' ' || r == 0x7f
	}) != -1 {
		return fmt.Errorf("client id %q has a space or control character", clientId)
	}
	return nil
}
