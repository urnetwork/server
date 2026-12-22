// Turn a network's mail off (§15.15; DESIGN.md §12.7's mail-off set, B21's "Mail, on or off"): what POST /mail/disable
// writes, the other half of EnableMail.
package model

import (
	"context"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Turns mail off for the caller's network, which its owner or an Owner or Admin of its Team may do, as mail records'
// repairs are theirs (ErrMailDnsRefused). One transaction drops the mail_network row and any direct MX, retires every
// receiver's published key with its TLSA, and writes each zone's mail-off set, the null MX at @ and * and no
// _mta-sts, _smtp._tls or mail host, so mail is never off in one and on in the other. The routes follow, and the
// edge records with the system publish's *. Turned off again it writes nothing. The mailboxes, their messages and the
// addresses stay, and a later enable starts from them, its §14.7 send gate counting from that enable.
func DisableMail(clientSession *session.ClientSession, root string) error {
	if !mailRouteLinked() {
		return ErrMailUnlinked
	}
	if root == "" {
		return ErrDnsUnlinked
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	err := dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			if !mailDnsAdmin(ctx, tx, clientSession) {
				panic(dnsWriteRefusal{err: ErrMailDnsRefused})
			}
			if err := disableMailInTx(ctx, tx, networkId, root); err != nil {
				panic(dnsWriteRefusal{err: err})
			}
		}, server.TxReadCommitted)
	})
	if err != nil {
		return err
	}
	SyncDnsEdgeRecordsInProcess(ctx, networkId, root)
	if _, err := ProjectMailRoutes(ctx, networkId, root); err != nil {
		// the pass removes them within its round
		glog.Warningf("[mail]routes of a network disabled just now wait for the pass: %v\n", err)
	}
	return nil
}

func disableMailInTx(ctx context.Context, tx server.PgTx, networkId server.Id, root string) error {
	if getMailNetworkInQuerier(ctx, tx, networkId) == nil {
		return nil
	}
	// each receiver's lock before the zone's, as a key's write takes them, in one order for all
	for _, receiverId := range mailHostReceiversInTx(ctx, tx, networkId) {
		if err := DnsDeleteTlsaInTx(ctx, tx, networkId, receiverId); err != nil {
			return err
		}
	}
	removeMailNetworkInTx(ctx, tx, networkId)
	_, err := DnsSetMailRecordsInTx(ctx, tx, networkId, root, false, nil)
	return err
}

// The network's receivers that hold a published key, in id order.
func mailHostReceiversInTx(ctx context.Context, tx server.PgTx, networkId server.Id) []server.Id {
	receiverIds := []server.Id{}
	result, err := tx.Query(ctx, `
		SELECT DISTINCT receiver_sidecar_id FROM mail_host_key WHERE network_id = $1 AND state = $2 ORDER BY receiver_sidecar_id
	`, networkId, string(MailHostKeyStatePublished))
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var receiverId server.Id
			server.Raise(result.Scan(&receiverId))
			receiverIds = append(receiverIds, receiverId)
		}
	})
	return receiverIds
}
