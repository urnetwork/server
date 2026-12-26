package model

// The page bounds and cursors of the lists an app reads a page at a time
// (GET /network/clients and GET /account/points with `limit` or `cursor`). A
// page is a keyset read in the order of an index the list already has, and its
// cursor names the last row of the page, so a walk from the first page reads
// each row once however many rows the network gains or loses meanwhile: a row
// added behind the cursor is read by the next walk, never twice. A request
// with neither parameter reads the whole list in its legacy shape, for the app
// versions that page nothing.

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/urnetwork/server/v2026"
)

// the page size when a page request names no limit
const DefaultListPageLimit = 100

// The largest page a request may ask for. A page of the largest rows stays well
// below the 2 MiB answer an app's network extension reads
// (TestListLargestPagesFitTheExtensionBodyCap): a device carries four text
// fields of up to 256 characters and its connections, a point only ids.
const (
	MaxNetworkClientsPageLimit = 500
	MaxAccountPointsPageLimit  = 1000
)

// Reads a page request's `limit`, from 1 to `maxLimit`: none is the default.
func ParseListPageLimit(raw string, maxLimit int) (int, error) {
	if raw == "" {
		return DefaultListPageLimit, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || maxLimit < limit {
		return 0, fmt.Errorf("%d limit must be between 1 and %d.", http.StatusBadRequest, maxLimit)
	}
	return limit, nil
}

var errInvalidListPageCursor = fmt.Errorf("%d Invalid cursor.", http.StatusBadRequest)

// The cursor of a list in id order: the last id of the page.
func encodeIdListPageCursor(id server.Id) string {
	return base64.RawURLEncoding.EncodeToString(id.Bytes())
}

// Reads a cursor of encodeIdListPageCursor. The empty cursor is the start of
// the list (nil).
func decodeIdListPageCursor(cursor string) (*server.Id, error) {
	if cursor == "" {
		return nil, nil
	}
	idBytes, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(idBytes) != 16 {
		return nil, errInvalidListPageCursor
	}
	id, err := server.IdFromBytes(idBytes)
	if err != nil {
		return nil, errInvalidListPageCursor
	}
	return &id, nil
}

// The position of an account point in the order of its index
// account_point_network_id_event (network_id, event, create_time,
// account_point_id).
type accountPointsPageCursor struct {
	event          string
	createTime     time.Time
	accountPointId server.Id
}

// account_point.event is varchar(64)
const accountPointEventMaxLength = 64

// The cursor's bytes: the id (16), the create time in unix microseconds (8, big
// endian; the column's precision), then the event.
func encodeAccountPointsPageCursor(cursor *accountPointsPageCursor) string {
	cursorBytes := make([]byte, 0, 24+len(cursor.event))
	cursorBytes = append(cursorBytes, cursor.accountPointId.Bytes()...)
	cursorBytes = binary.BigEndian.AppendUint64(cursorBytes, uint64(cursor.createTime.UnixMicro()))
	cursorBytes = append(cursorBytes, cursor.event...)
	return base64.RawURLEncoding.EncodeToString(cursorBytes)
}

// Reads a cursor of encodeAccountPointsPageCursor. The empty cursor is the
// start of the list (nil).
func decodeAccountPointsPageCursor(cursor string) (*accountPointsPageCursor, error) {
	if cursor == "" {
		return nil, nil
	}
	cursorBytes, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(cursorBytes) < 24 || accountPointEventMaxLength < len(cursorBytes)-24 {
		return nil, errInvalidListPageCursor
	}
	accountPointId, err := server.IdFromBytes(cursorBytes[0:16])
	if err != nil {
		return nil, errInvalidListPageCursor
	}
	event := cursorBytes[24:]
	if !utf8.Valid(event) {
		return nil, errInvalidListPageCursor
	}
	return &accountPointsPageCursor{
		event: string(event),
		// the column is a timestamp without time zone, which reads as UTC
		createTime:     time.UnixMicro(int64(binary.BigEndian.Uint64(cursorBytes[16:24]))).UTC(),
		accountPointId: accountPointId,
	}, nil
}
