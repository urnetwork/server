package model

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/server"
)

// §15.15's mail tables (MAIL-M7-21; §2.8 mx-2, mx-3), MG7's §15 part: which
// networks take mail (mail_network), which had it turned off by an Owner or
// Admin (mail_network_off), the receivers' published host keys
// (mail_host_key_model.go), a Team's direct MX (mail_direct_mx_model.go) and
// the router's session records (mail_connection_record_model.go). No row holds
// a sender's address, a burner label or any per-network mail address (owner
// decisions 32, 34).
//
// Nothing here reads or writes the tables unless the binary links MG7
// (server.SidecarMg7Linked): a read answers nothing and a write
// ErrMailUnlinked, so code reading them stays off until M7's Gn-out
// registers the group (D-OPS-10).

// The binary does not link MG7, so the tables are not there.
var ErrMailUnlinked = errors.New("mail tables need MG7")

// A mail-enabled network (mx-3).
type MailNetwork struct {
	NetworkId server.Id
	// When mail was turned on, which starts §14.7's 24 h send gate
	// (SMTP-M9-10 reads it). Turned off and on again, it counts anew.
	CreateTime time.Time
}

// What POST /mail/enable answers while an Owner's or Admin's off stands (owner decision 1257): a 403 whose code a device
// reads, so its app says who can turn mail on again rather than trying.
type MailTurnedOffError struct{}

// MailTurnedOffError's code.
const MailTurnedOffCode = "mail_turned_off"

// See MailTurnedOffError.
var ErrMailTurnedOff = &MailTurnedOffError{}

func (self *MailTurnedOffError) Error() string {
	return "403 An Owner or Admin turned mail off for this network."
}

// The body RaiseHttpError answers with.
func (self *MailTurnedOffError) HttpErrorResultBody() any {
	return map[string]string{
		"error": "An Owner or Admin turned mail off for this network.",
		"code":  MailTurnedOffCode,
	}
}

// Turns mail on for networkId inside the caller's transaction, POST
// /mail/enable's write (MAIL-M7-22 adds §12's mail records beside it). A
// network already enabled keeps its row and its create_time, so enabling
// again never restarts the send gate. Returns the row and whether this call
// created it. ErrMailTurnedOff while an Owner's or Admin's off stands, where
// the caller's transaction must not commit.
func EnableMailInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (mailNetwork *MailNetwork, created bool, err error) {
	if !server.SidecarMg7Linked() {
		return nil, false, ErrMailUnlinked
	}
	mailNetwork, created = insertMailNetworkInTx(ctx, tx, networkId)
	// read after the insert, which waited for a disable that ran meanwhile
	if created && !getMailOffTimeInQuerier(ctx, tx, networkId).IsZero() {
		return nil, false, ErrMailTurnedOff
	}
	return mailNetwork, created, nil
}

// Turns mail on inside the transaction of an Owner's or Admin's own act, which takes back an off (owner decision 1257).
// Returns the row and whether this call created it.
func enableMailByAdminInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (mailNetwork *MailNetwork, created bool) {
	mailNetwork, created = insertMailNetworkInTx(ctx, tx, networkId)
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM mail_network_off WHERE network_id = $1`, networkId))
	return
}

// The network's row, made or as it stands, held to the end of tx.
func insertMailNetworkInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (mailNetwork *MailNetwork, created bool) {
	mailNetwork = &MailNetwork{NetworkId: networkId}
	// the update changes nothing and holds the row to the end of tx, so mail turned off at the same moment comes wholly
	// before this or wholly after it; xmax is 0 for a row this statement inserted
	server.Raise(tx.QueryRow(
		ctx,
		`
		INSERT INTO mail_network (network_id, create_time)
		VALUES ($1, $2)
		ON CONFLICT (network_id) DO UPDATE SET create_time = mail_network.create_time
		RETURNING create_time, xmax = 0
		`,
		networkId,
		server.NowUtc(),
	).Scan(&mailNetwork.CreateTime, &created))
	// the addresses under the network's names carry its mail from now on, and nobody else's ever (DESIGN-NAMES.md S6)
	keepNetworkNameMailInTx(ctx, tx, networkId, server.NowUtc())
	return
}

// When an Owner or Admin turned the network's mail off, zero where none did or it is on again.
func getMailOffTimeInQuerier(ctx context.Context, querier server.PgQuerier, networkId server.Id) (offTime time.Time) {
	result, err := querier.Query(ctx, `SELECT off_time FROM mail_network_off WHERE network_id = $1`, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&offTime))
		}
	})
	return
}

// The network's mail row, nil when mail is off or the binary does not link
// MG7.
func GetMailNetwork(ctx context.Context, networkId server.Id) (mailNetwork *MailNetwork) {
	if !server.SidecarMg7Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		mailNetwork = getMailNetworkInQuerier(ctx, conn, networkId)
	})
	return
}

// As GetMailNetwork, inside the caller's transaction.
func GetMailNetworkInTx(ctx context.Context, tx server.PgTx, networkId server.Id) *MailNetwork {
	if !server.SidecarMg7Linked() {
		return nil
	}
	return getMailNetworkInQuerier(ctx, tx, networkId)
}

// Whether mail is on for the network, its row held to the end of tx, so mail
// turned off meanwhile waits and then sees what tx wrote.
func lockMailNetworkInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (on bool) {
	result, err := tx.Query(ctx, `SELECT true FROM mail_network WHERE network_id = $1 FOR SHARE`, networkId)
	server.WithPgResult(result, err, func() {
		on = result.Next()
	})
	return
}

func getMailNetworkInQuerier(ctx context.Context, querier server.PgQuerier, networkId server.Id) (mailNetwork *MailNetwork) {
	result, err := querier.Query(
		ctx,
		`SELECT network_id, create_time FROM mail_network WHERE network_id = $1`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			mailNetwork = &MailNetwork{}
			server.Raise(result.Scan(&mailNetwork.NetworkId, &mailNetwork.CreateTime))
		}
	})
	return
}

// What a network's deletion does to its mail rows, in the deletion's
// transaction (mx-3's ttl): mail_network, an off and every direct-MX row go, the
// network's receivers being removed with it, and its published host keys
// retire, to go 30 days later with the rest. A binary that does not link MG7
// does nothing.
func removeMailNetworkInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	if !server.SidecarMg7Linked() {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM mail_network WHERE network_id = $1`, networkId))
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM mail_network_off WHERE network_id = $1`, networkId))
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM mail_direct_mx WHERE network_id = $1`, networkId))
	retireNetworkMailHostKeysInTx(ctx, tx, networkId, server.NowUtc())
}
