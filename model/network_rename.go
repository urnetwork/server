package model

// Renames of a network, and the rules every rename obeys whichever route asks
// for it: POST /account/change-name and /account/claim-name, and POST
// /network/user/update, the rename of older apps. Every one of them renames
// through NetworkUpdate, so the routes cannot drift apart. NetworkUpdate
// renames through §7.12's RenameNetwork (network_rename_model.go), which holds
// the sidecar's rules beside these: §12.5's label rules or §21.6's screen, a
// team's renames by its Admins, dns_label's names, and the rename's admin event.
//   - the renaming user has a verified identity bound: a verified email or
//     phone login, a social login, or a wallet;
//   - the name is valid (ValidateNetworkName) and free: no other user's
//     network holds it, and it is not in its reclaim cooldown;
//   - no other network's name is within one edit of it, or drawn like it, and
//     it does not read as URnetwork's own or its support: the near-duplicate
//     rule network create and /auth/network-check apply
//     (networkNameNearAnotherNetwork). The renamed network's own name is left
//     out, so a network may keep its name or correct it by a character;
//   - the rename spends one of the day's attempts, from the change budget, or
//     from the claim budget for a claim;
//   - the released name enters its reclaim cooldown: no network may take it
//     for NetworkRenameSettings.ReclaimCooldown, its releaser's included.
//
// A name that is not available is refused as network create refuses it
// (networkNameNotAvailableMessage). The cooldown holds against every write of
// a network name, so network create refuses a name in it too
// (networkNameUnavailableInTx). /network/user/update used to rename with none
// of these rules: it neither honored the cooldown nor started one, needed no
// bound identity, and spent no attempt. Change-name and claim-name never
// applied the near-duplicate rule, and /network/user/update lost it when it
// joined them here, so a verified account could take a name one character
// from another network's.

import (
	"context"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The refusal of a rename by a user with no verified identity bound.
const networkRenameIdentityNotBoundMessage = "You must verify an email, bind a social login, or connect a wallet before changing your network name."

// Test-only scheduling hook between NetworkUpdate's availability check and its
// write, in the write's transaction. Production leaves it nil; tests use it to
// commit the name for another network in between, without sleeps or scheduler
// luck.
var networkUpdateBeforeWrite func()

// Sets networkUpdateBeforeWrite for a test in another package. Returns the func
// that restores the previous hook.
func Testing_SetNetworkUpdateBeforeWrite(beforeWrite func()) (restore func()) {
	previousBeforeWrite := networkUpdateBeforeWrite
	networkUpdateBeforeWrite = beforeWrite
	return func() {
		networkUpdateBeforeWrite = previousBeforeWrite
	}
}

type NetworkUpdateArgs struct {
	NetworkName string
	// a claim (/account/claim-name) spends the claim budget; every other
	// rename spends the change budget
	Claim bool
}

type NetworkUpdateError struct {
	Message string `json:"message"`
}

type NetworkUpdateResult struct {
	// the name the network has now, validated (normalized) as network create
	// stores it
	NetworkName string              `json:"network_name,omitempty"`
	Error       *NetworkUpdateError `json:"error,omitempty"`
}

// Renames the session's network to the validated (normalized) form of the
// name, under the rules above, through RenameNetwork. A refusal is answered in
// the result. The name is checked before the budget, so a name that is not
// available costs no attempt: the exact name, its reclaim cooldown, and the
// near-duplicate rule. The exact name and its cooldown are checked again in
// the write's own transaction, so a name another network took or that entered
// its reclaim cooldown since is refused too; the near-duplicate rule is
// checked once, before the write, as network create checks it. Another
// network committing the name after that transaction's snapshot meets the
// write on the unique index, which is refused the same way and rolls back the
// old name's cooldown. The write's transaction also replaces the network's
// entry in the network name search, and this process's in-memory index follows
// once it has committed.
//
// A name the network has already is set already: the request is answered as
// the rename was, and spends no attempt. The attempt is spent in the write's
// transaction, under a lock on the network's row, so copies of one rename take
// turns there however they arrive: the resend of a rename whose answer was
// lost, the user's retry of it, or two copies at once. The later finds the name
// set. A second rename to another name is a second rename, and spends an
// attempt.
func NetworkUpdate(
	networkUpdate NetworkUpdateArgs,
	clientSession *session.ClientSession,
) (*NetworkUpdateResult, error) {
	refusal := func(message string) (*NetworkUpdateResult, error) {
		return &NetworkUpdateResult{
			Error: &NetworkUpdateError{
				Message: message,
			},
		}, nil
	}

	if !networkRenameIdentityBound(clientSession.Ctx, clientSession.ByJwt.UserId) {
		return refusal(networkRenameIdentityNotBoundMessage)
	}

	result := RenameNetwork(clientSession, &RenameNetworkArgs{
		NewName:     networkUpdate.NetworkName,
		Claim:       networkUpdate.Claim,
		BeforeWrite: networkUpdateBeforeWrite,
	})
	if result.Error != nil {
		if result.Error.Code == RenameNetworkRefusalNotAvailable {
			return refusal(networkNameNotAvailableMessage)
		}
		return refusal(result.Error.Message)
	}
	return &NetworkUpdateResult{
		NetworkName: result.NetworkName,
	}, nil
}

// Whether the name is in its reclaim cooldown now, as of the query's snapshot.
func networkNameInReclaimCooldown(
	ctx context.Context,
	query server.PgCanQuery,
	networkName string,
) bool {
	return networkNameReclaimHeldInTx(ctx, query, networkName, server.NowUtc())
}

// Whether a new network may not take the name, as of the transaction's
// snapshot: a network holds it (networkNameHeldInTx), it is in its reclaim
// cooldown, a claim or a decision keeps it (networkNameKeptInTx), or dns_label
// holds it as a label or an alias (§12.5). A release
// commits its cooldown with the rename that frees the name, so a snapshot sees
// the name held either way.
func networkNameUnavailableInTx(ctx context.Context, tx server.PgTx, networkName string) bool {
	return networkNameHeldInTx(ctx, tx, networkName) ||
		networkNameInReclaimCooldown(ctx, tx, networkName) ||
		networkNameKeptInTx(ctx, tx, nil, networkName, server.NowUtc()) ||
		defaultNetworkLabelHolder().HoldsNameInTx(ctx, tx, networkName)
}

// Whether the user has a verified identity bound: a verified email or phone
// password login, a social login, or a wallet. A signed wallet challenge is
// itself proof the user controls that identity, as a verified email or a
// social login is. Seedphrase-only users keep the name they were given.
func networkRenameIdentityBound(ctx context.Context, userId server.Id) bool {
	bound := false
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1 FROM network_user_auth_password
					WHERE user_id = $1 AND verified = true
					UNION ALL
					SELECT 1 FROM network_user_auth_sso
					WHERE user_id = $1
					UNION ALL
					SELECT 1 FROM network_user_auth_wallet
					WHERE user_id = $1
				)
			`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&bound))
			}
		})
	})
	return bound
}
