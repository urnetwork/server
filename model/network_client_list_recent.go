package model

// The devices list as people read it, a page at a time (GET /network/clients
// with order=recent): the devices that are connected now, then the others, each
// the last signed in first; with a search, a filter for the connected ones, and
// counts on the first page.
//
// A page is a keyset read. A row's place is its part, the connected or the
// others, then auth_time and client_id, the newest first, which is the index
// network_client_top_level_auth_time read backwards. A walk reads no device
// twice that stays where it is. One that connects or signs in during a walk
// moves to the front, where the next read of the first page or a search finds
// it.
//
// A request looks at ScanLimit devices of a part at most, however many a network
// has and however few match. A page that ends there holds fewer devices than
// were asked for, none even, and a cursor that goes on: every device is reached.
// The counts look at the ScanLimit devices that signed in last.

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A list request's `order` and `show`.
const (
	NetworkClientsOrderRecent   = "recent"
	NetworkClientsShowAll       = "all"
	NetworkClientsShowConnected = "connected"
)

type NetworkClientListRecentSettings struct {
	// The most devices one page looks at in each part, and the most that are
	// counted.
	ScanLimit int
	// The longest search, in characters.
	SearchMaxLength int
}

func DefaultNetworkClientListRecentSettings() *NetworkClientListRecentSettings {
	return &NetworkClientListRecentSettings{
		ScanLimit:       10000,
		SearchMaxLength: 100,
	}
}

// How many devices a network has, on the first page of a list by order.
type NetworkClientCounts struct {
	Total     int64 `json:"total"`
	Connected int64 `json:"connected"`
	// the devices that the request's search and filter list
	Matching int64 `json:"matching"`
	// the network has more devices than are counted: each count is at least this
	More bool `json:"more,omitempty"`
}

// The two parts of the list, in its order.
type networkClientListPart byte

const (
	networkClientListPartConnected networkClientListPart = 1
	networkClientListPartOther     networkClientListPart = 2
)

// A row's place in the list.
type networkClientListPlace struct {
	part networkClientListPart
	// false for the start of the part
	inside   bool
	authTime time.Time
	clientId server.Id
}

// The place as a cursor: the part (1), the auth time in unix microseconds (8, big
// endian; the column's precision), then the id (16).
func (self *networkClientListPlace) cursor() string {
	cursorBytes := make([]byte, 0, 25)
	cursorBytes = append(cursorBytes, byte(self.part))
	cursorBytes = binary.BigEndian.AppendUint64(cursorBytes, uint64(self.authTime.UnixMicro()))
	cursorBytes = append(cursorBytes, self.clientId.Bytes()...)
	return base64.RawURLEncoding.EncodeToString(cursorBytes)
}

// Reads a cursor; the empty one is the start of the list.
func decodeNetworkClientListPlace(cursor string) (*networkClientListPlace, error) {
	if cursor == "" {
		return &networkClientListPlace{part: networkClientListPartConnected}, nil
	}
	cursorBytes, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(cursorBytes) != 25 {
		return nil, errInvalidListPageCursor
	}
	part := networkClientListPart(cursorBytes[0])
	if part != networkClientListPartConnected && part != networkClientListPartOther {
		return nil, errInvalidListPageCursor
	}
	clientId, err := server.IdFromBytes(cursorBytes[9:])
	if err != nil {
		return nil, errInvalidListPageCursor
	}
	return &networkClientListPlace{
		part:   part,
		inside: true,
		// the column is a timestamp without time zone, which reads as UTC
		authTime: time.UnixMicro(int64(binary.BigEndian.Uint64(cursorBytes[1:9]))).UTC(),
		clientId: clientId,
	}, nil
}

// What a list looks for: a text within a device's name, description or system
// and model, whatever its case, or a device's whole id.
type networkClientListSearch struct {
	text     string
	clientId *server.Id
}

func newNetworkClientListSearch(raw string, maxLength int) (*networkClientListSearch, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil, nil
	}
	if !utf8.ValidString(text) || maxLength < utf8.RuneCountInString(text) || strings.ContainsFunc(text, unicode.IsControl) {
		return nil, fmt.Errorf("%d search takes up to %d characters.", http.StatusBadRequest, maxLength)
	}
	search := &networkClientListSearch{text: text}
	if clientId, err := server.ParseId(text); err == nil {
		search.clientId = &clientId
	}
	return search, nil
}

// The search as an ILIKE pattern whose wildcards stand for themselves.
func (self *networkClientListSearch) pattern() string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(self.text) + "%"
}

// Arguments of a query, numbered as they are added.
type networkClientListQueryArgs []any

func (self *networkClientListQueryArgs) add(arg any) string {
	*self = append(*self, arg)
	return fmt.Sprintf("$%d", len(*self))
}

// The network's devices after a place, the last signed in first, at most limit
// of them, hosted proxies among them. It is a table expression, candidate.
func networkClientListCandidates(args *networkClientListQueryArgs, networkId server.Id, after *networkClientListPlace, limit int) string {
	place := ""
	if after != nil && after.inside {
		place = ` AND
						(auth_time, client_id) < (` + args.add(after.authTime) + `::timestamp, ` + args.add(after.clientId) + `::uuid)`
	}
	return `
				(
					SELECT client_id, device_id, description, auth_time
					FROM network_client
					WHERE
						network_id = ` + args.add(networkId) + ` AND
						active = true AND
						source_client_id IS NULL` + place + `
					ORDER BY auth_time DESC, client_id DESC
					LIMIT ` + args.add(limit) + `
				) candidate`
}

// What is asked of a candidate are single-row reads, not EXISTS, which
// PostgreSQL may answer from a hash of every network's proxies and open
// connections (retiredHostedNetworkClientPageSql).
const (
	networkClientListIsProxy = `(
						(
							SELECT true FROM proxy_device_config
							WHERE proxy_device_config.client_id = candidate.client_id
							LIMIT 1
						) IS TRUE
					)`
	networkClientListIsConnected = `(
						(
							SELECT true FROM network_client_connection
							WHERE network_client_connection.client_id = candidate.client_id AND network_client_connection.connected
							LIMIT 1
						) IS TRUE
					)`
)

// Whether the search lists a candidate. A device's row is read for one that its
// own columns don't match.
func (self *networkClientListSearch) matches(args *networkClientListQueryArgs) string {
	if self == nil {
		return `true`
	}
	pattern := args.add(self.pattern())
	matches := `(
						candidate.description ILIKE ` + pattern + ` OR
						(
							SELECT device.device_name ILIKE ` + pattern + ` OR device.device_spec ILIKE ` + pattern + `
							FROM device
							WHERE device.device_id = candidate.device_id
							LIMIT 1
						) IS TRUE`
	if self.clientId != nil {
		matches += ` OR
						candidate.client_id = ` + args.add(*self.clientId)
	}
	return matches + `
					)`
}

type networkClientListRecent struct {
	ctx       context.Context
	networkId server.Id
	search    *networkClientListSearch
	connected bool
	limit     int
	settings  *NetworkClientListRecentSettings
}

// One page's ids after a place, in the list's order, and the place that the next
// page goes on from, nil at the list's end.
func (self *networkClientListRecent) pageInTx(tx server.PgTx, place *networkClientListPlace) (clientIds []server.Id, next *networkClientListPlace) {
	for {
		args := networkClientListQueryArgs{}
		candidates := networkClientListCandidates(&args, self.networkId, place, self.settings.ScanLimit)
		inPart := networkClientListIsConnected
		if place.part == networkClientListPartOther {
			inPart = `NOT ` + inPart
		}
		// one row past the page says that the list goes on
		statement := `
				SELECT candidate.client_id, candidate.auth_time
				FROM ` + candidates + `
				WHERE
					` + inPart + ` AND
					NOT ` + networkClientListIsProxy + ` AND
					` + self.search.matches(&args) + `
				ORDER BY candidate.auth_time DESC, candidate.client_id DESC
				LIMIT ` + args.add(self.limit-len(clientIds)+1)
		result, err := tx.Query(self.ctx, statement, args...)
		full := false
		server.WithPgResult(result, err, func() {
			for result.Next() {
				row := &networkClientListPlace{part: place.part, inside: true}
				server.Raise(result.Scan(&row.clientId, &row.authTime))
				if self.limit <= len(clientIds) {
					full = true
					continue
				}
				clientIds = append(clientIds, row.clientId)
				next = row
			}
		})
		if full {
			return
		}
		if end := self.scanEndInTx(tx, place); end != nil {
			return clientIds, end
		}
		if place.part == networkClientListPartOther || self.connected {
			return clientIds, nil
		}
		place = &networkClientListPlace{part: networkClientListPartOther}
	}
}

// The last device that a scan of ScanLimit from the place looked at, nil where
// the network has fewer.
func (self *networkClientListRecent) scanEndInTx(tx server.PgTx, place *networkClientListPlace) (end *networkClientListPlace) {
	args := networkClientListQueryArgs{}
	candidates := networkClientListCandidates(&args, self.networkId, place, self.settings.ScanLimit)
	statement := `
				SELECT candidate.client_id, candidate.auth_time
				FROM ` + candidates + `
				ORDER BY candidate.auth_time DESC, candidate.client_id DESC
				OFFSET ` + args.add(self.settings.ScanLimit-1) + `
				LIMIT 1`
	result, err := tx.Query(self.ctx, statement, args...)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			end = &networkClientListPlace{part: place.part, inside: true}
			server.Raise(result.Scan(&end.clientId, &end.authTime))
		}
	})
	return
}

func (self *networkClientListRecent) countsInTx(tx server.PgTx) *NetworkClientCounts {
	args := networkClientListQueryArgs{}
	candidates := networkClientListCandidates(&args, self.networkId, nil, self.settings.ScanLimit+1)
	statement := `
				SELECT
					COUNT(*),
					COUNT(*) FILTER (WHERE NOT proxy),
					COUNT(*) FILTER (WHERE NOT proxy AND connected),
					COUNT(*) FILTER (WHERE NOT proxy AND matches AND (connected OR NOT ` + args.add(self.connected) + `::boolean))
				FROM (
					SELECT
						` + networkClientListIsProxy + ` AS proxy,
						` + networkClientListIsConnected + ` AS connected,
						` + self.search.matches(&args) + ` AS matches
					FROM ` + candidates + `
				) counted`
	counts := &NetworkClientCounts{}
	var scanned int64
	server.Raise(tx.QueryRow(self.ctx, statement, args...).Scan(&scanned, &counts.Total, &counts.Connected, &counts.Matching))
	bound := int64(self.settings.ScanLimit)
	counts.More = bound < scanned
	counts.Total, counts.Connected, counts.Matching = min(counts.Total, bound), min(counts.Connected, bound), min(counts.Matching, bound)
	return counts
}

// ListNetworkClients by order (the file header).
func listRecentNetworkClients(listNetworkClients *ListNetworkClientsArgs, clientSession *session.ClientSession, settings *NetworkClientListRecentSettings) (*NetworkClientsResult, error) {
	limit, err := ParseListPageLimit(listNetworkClients.Limit, MaxNetworkClientsPageLimit)
	if err != nil {
		return nil, err
	}
	place, err := decodeNetworkClientListPlace(listNetworkClients.Cursor)
	if err != nil {
		return nil, err
	}
	search, err := newNetworkClientListSearch(listNetworkClients.Search, settings.SearchMaxLength)
	if err != nil {
		return nil, err
	}
	switch listNetworkClients.Show {
	case "", NetworkClientsShowAll, NetworkClientsShowConnected:
	default:
		return nil, fmt.Errorf("%d show must be all or connected.", http.StatusBadRequest)
	}
	if listNetworkClients.Show == NetworkClientsShowConnected && place.part != networkClientListPartConnected {
		// another list's cursor
		return nil, errInvalidListPageCursor
	}
	self := &networkClientListRecent{
		ctx:       clientSession.Ctx,
		networkId: clientSession.ByJwt.NetworkId,
		search:    search,
		connected: listNetworkClients.Show == NetworkClientsShowConnected,
		limit:     limit,
		settings:  settings,
	}
	var clientIds []server.Id
	var next *networkClientListPlace
	var counts *NetworkClientCounts
	server.Tx(self.ctx, func(tx server.PgTx) {
		for _, setting := range networkClientListSessionSettings {
			server.RaisePgResult(tx.Exec(self.ctx, setting))
		}
		clientIds, next = self.pageInTx(tx, place)
		if !place.inside {
			counts = self.countsInTx(tx)
		}
	}, pgx.ReadOnly)

	result := newNetworkClientsResult(nil)
	if 0 < len(clientIds) {
		listed, err := getNetworkClientList(clientSession, networkClientListDevices, &networkClientListFilter{clientIds: clientIds})
		if err != nil {
			return nil, err
		}
		clientInfos := map[server.Id]*NetworkClientInfo{}
		for _, clientInfo := range listed.Clients {
			clientInfos[clientInfo.ClientId] = clientInfo
		}
		for _, clientId := range clientIds {
			// one removed since the page was read is left out
			if clientInfo := clientInfos[clientId]; clientInfo != nil {
				result.Clients = append(result.Clients, clientInfo)
			}
		}
	}
	if next != nil {
		cursor := next.cursor()
		result.NextCursor = &cursor
	}
	if counts != nil {
		result.Counts = counts
		result.PeersOff = !NetworkPeersEnabled(self.ctx, self.networkId)
	}
	return result, nil
}
