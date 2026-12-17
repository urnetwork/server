package model

import (
	"fmt"

	"github.com/urnetwork/server"
)

// The removed flag's keyspace events, for the sidecar's sockets host alone
// (server/socketshost, its c_removed key-event family). Connect and the proxy
// read the removal notices (client_removed_notice.go) and no longer the flag's
// events; the flag, its ttl and its write are unchanged (CLIENTCLOSE.md), so
// its SET still reaches a subscriber of this pattern. The sockets host follows
// its key events through the sidecar's Redis seam, which has no sharded
// subscription to read the notices on (question
// main-merge-server-1216-sockets-removal-notices).

// The psubscribe pattern for the keyspace channels of every client's removed
// flag on a db.
func ClientRemovedKeyEventPattern(db int) string {
	return fmt.Sprintf("__keyspace@%d__:{*}%s", db, clientRemovedKeySuffix)
}

// The client id of a keyspace channel matching `ClientRemovedKeyEventPattern`.
func ParseClientRemovedKeyEvent(channel string) (server.Id, bool) {
	return parseClientKeyEvent(channel, clientRemovedKeySuffix)
}
