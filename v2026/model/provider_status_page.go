package model

// The pages of a network's provider statuses (GET /network/provider-status
// with `limit` or `cursor`): a walk of every provider client of the network in
// client id order. A page is a keyset read of the client id order the index
// (network_id, active, client_id) has, so a walk reads each provider once
// however many the network gains or loses meanwhile, and a page costs the same
// wherever it starts. Without either parameter the answer stays the one from
// before the pages (GetNetworkProviderStatuses).

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"

	"github.com/urnetwork/server/v2026"
)

// The largest page a request may ask for, the default page of the lists too
// (DefaultListPageLimit). One page decides this many providers in a request.
const MaxProviderStatusPageLimit = 100

// One page of a network's provider statuses.
type ProviderStatusesPage struct {
	Providers []*ProviderStatus `json:"providers"`
	// where the next page starts, "" on the last page
	NextCursor string `json:"next_cursor,omitempty"`
}

const (
	providerStatusCursorIdByteCount    = 16
	providerStatusCursorCheckByteCount = 8
)

// What binds a cursor to the network it was cut for. It holds no secret and
// guards none: a page only ever lists the caller's own network, whatever the
// cursor says. It refuses a cursor carried over from another network, which
// would otherwise start that walk at a meaningless place without a word.
func providerStatusCursorCheck(networkId server.Id, clientId server.Id) []byte {
	digest := sha256.New()
	digest.Write([]byte("provider_status_cursor"))
	digest.Write(networkId.Bytes())
	digest.Write(clientId.Bytes())
	return digest.Sum(nil)[:providerStatusCursorCheckByteCount]
}

// The cursor of the page after clientId, the last client id of a page: the id
// and its check for the network.
func EncodeProviderStatusCursor(networkId server.Id, clientId server.Id) string {
	cursorBytes := make([]byte, 0, providerStatusCursorIdByteCount+providerStatusCursorCheckByteCount)
	cursorBytes = append(cursorBytes, clientId.Bytes()...)
	cursorBytes = append(cursorBytes, providerStatusCursorCheck(networkId, clientId)...)
	return base64.RawURLEncoding.EncodeToString(cursorBytes)
}

// Reads a cursor EncodeProviderStatusCursor made for networkId: the client id
// its page starts after. ok is false for any other text, another network's
// cursor included. The empty cursor is the start of the walk, the zero id,
// which no client has.
func DecodeProviderStatusCursor(networkId server.Id, cursor string) (afterClientId server.Id, ok bool) {
	if cursor == "" {
		return server.Id{}, true
	}
	cursorBytes, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(cursorBytes) != providerStatusCursorIdByteCount+providerStatusCursorCheckByteCount {
		return server.Id{}, false
	}
	// One place in a walk has one cursor, and the decoder skips line breaks: only
	// the text it was cut as reads.
	if base64.RawURLEncoding.EncodeToString(cursorBytes) != cursor {
		return server.Id{}, false
	}
	clientId, err := server.IdFromBytes(cursorBytes[:providerStatusCursorIdByteCount])
	if err != nil {
		return server.Id{}, false
	}
	if subtle.ConstantTimeCompare(cursorBytes[providerStatusCursorIdByteCount:], providerStatusCursorCheck(networkId, clientId)) != 1 {
		return server.Id{}, false
	}
	return clientId, true
}

// The admission and ranking of the network's provider clients after
// afterClientId in client id order, at most limit of them. The histograms are
// not part of it.
func GetNetworkProviderStatusesPage(ctx context.Context, networkId server.Id, afterClientId server.Id, limit int) *ProviderStatusesPage {
	var clientIds []server.Id
	var more bool
	server.Db(ctx, func(conn server.PgConn) {
		clientIds, more = listNetworkProviderClientIdsAfter(ctx, conn, networkId, afterClientId, limit)
	})
	page := &ProviderStatusesPage{
		// a client removed since the list was read is left out, and the walk
		// goes on after it
		Providers: GetProviderStatuses(ctx, networkId, clientIds),
	}
	if more {
		page.NextCursor = EncodeProviderStatusCursor(networkId, clientIds[len(clientIds)-1])
	}
	return page
}

// The provider clients of the network $1 (active, top level, any provide key,
// as listNetworkProviderClientIds lists them) after the client id $2 in client
// id order, at most $3 of them.
const networkProviderClientIdsAfterSql = `
	SELECT network_client.client_id
	FROM network_client
	WHERE
		network_client.network_id = $1 AND
		network_client.active = true AND
		$2 < network_client.client_id AND
		network_client.source_client_id IS NULL AND
		EXISTS (
			SELECT 1 FROM provide_key
			WHERE provide_key.client_id = network_client.client_id
		)
	ORDER BY network_client.client_id
	LIMIT $3
`

// Lists the network's provider clients after afterClientId in client id
// order: at most limit, and whether there are more.
func listNetworkProviderClientIdsAfter(ctx context.Context, conn server.PgCanQuery, networkId server.Id, afterClientId server.Id, limit int) (clientIds []server.Id, more bool) {
	clientIds = []server.Id{}
	result, err := conn.Query(
		ctx,
		networkProviderClientIdsAfterSql,
		networkId,
		afterClientId,
		limit+1,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var clientId server.Id
			server.Raise(result.Scan(&clientId))
			clientIds = append(clientIds, clientId)
		}
	})
	if limit < len(clientIds) {
		return clientIds[:limit], true
	}
	return clientIds, false
}
