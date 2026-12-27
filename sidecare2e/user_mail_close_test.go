//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What the MAIL cases tell the shared close of their mail, built with and without the test hooks.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"net/mail"
	"strings"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The effects the cases hold their mail to: a delivery is one message in the mailbox, by its Message-ID, and a send is
// one at its recipients' server, by its subject and their domain (userMailTakenKey).
const (
	userMail1ListEffect  = "a message in Sam's mailbox"
	userMail4TakenEffect = "a message at a correspondent's server"
)

// Joins closing to a MAIL case's world, which takes its network's second policy at once and not a minute after the
// first.
func joinUserMailWorld(closing *caseClose, settings *WorldSettings) {
	settings.T3 = cmp.Or(settings.T3, sidecart3.DefaultT3WorldSettings())
	settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	closing.join(settings)
}

// Reads the Message-ID of every message client lists in folder, of the one address or for "" of the whole mailbox: what
// userMail1ListEffect is held to.
func userMailListed(client *sidecar.MailClient, folder sidecar.MailFolder, address string) func(ctx context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		args := &sidecar.MailListArgs{Folder: folder, Limit: DefaultWorldMailSettings().ListEntryCount}
		list := func() (*sidecar.MailListPage, error) {
			if address == "" {
				return client.List(ctx, args)
			}
			return client.ListAddress(ctx, address, args)
		}
		page, err := list()
		if err != nil {
			return nil, err
		}
		messageIds := []string{}
		for _, entry := range page.Entries {
			messageIds = append(messageIds, entry.Entry.GetMessageId())
		}
		return messageIds, nil
	}
}

// The Message-IDs of all client's mailbox holds, the trash with it, which no listing of every folder shows.
func userMailHeld(client *sidecar.MailClient) func(ctx context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		messageIds := []string{}
		for _, folder := range []sidecar.MailFolder{sidecar.MailFolderAll, sidecar.MailFolderTrash} {
			listed, err := userMailListed(client, folder, "")(ctx)
			if err != nil {
				return nil, err
			}
			messageIds = append(messageIds, listed...)
		}
		return messageIds, nil
	}
}

// The key a message is counted under once a domain took it.
func userMailTakenKey(subject, domain string) string {
	return subject + " to " + domain
}

// Reads what the servers took, one key a transaction: what userMail4TakenEffect is held to.
func userMailTaken(servers ...*sidecartest.ScriptedMx) func(ctx context.Context) ([]string, error) {
	return func(context.Context) ([]string, error) {
		keys := []string{}
		for _, server := range servers {
			for _, transaction := range server.Transactions() {
				message, err := mail.ReadMessage(bytes.NewReader(transaction.Message))
				if err != nil {
					return nil, err
				}
				_, domain, _ := strings.Cut(strings.Trim(transaction.Recipients[0], "<>"), "@")
				keys = append(keys, userMailTakenKey(message.Header.Get("Subject"), domain))
			}
		}
		return keys, nil
	}
}

// What the close leaves out in the MAIL cases whose steps already read it.
func leaveOutUserMailReads(closing *caseClose) {
	closing.leaveOut("each step reads the message, the entry or the record on the device that made it and on another", sidecartest.CaseCheckRecord)
	closing.leaveOut("the messages are a few hundred bytes each; TIER-3 and MAIL-4 hold mail's draw to its ledger", sidecartest.CaseCheckMoney)
}

// Holds the network's balance to what its mail drew: at the mail edge every byte the servers took, at evs the longest
// message's own copy at least, and at a relay its devices' frames to each other where no direct path stands.
func expectUserMailSent(closing *caseClose, network *sidecart3.T3Network, servers ...*sidecartest.ScriptedMx) {
	taken, longest := 0, 0
	for _, server := range servers {
		for _, transaction := range server.Transactions() {
			taken += len(transaction.Message)
			longest = max(longest, len(transaction.Message))
		}
	}
	ledger := closing.transferLedger(network)
	ledger.DrawsAtLeast(sidecar.QuotaMeterSmtp+" "+network.Name, network.Name, int64(taken))
	ledger.DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, int64(longest))
	ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+network.Name, network.Name, closing.settings.RelayMostByteCount)
}
