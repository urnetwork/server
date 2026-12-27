package model

// Renames of a network, and the rules every rename obeys whichever route asks
// for it: POST /account/change-name and /account/claim-name, and POST
// /network/user/update, the rename of older apps. Every one of them renames
// through NetworkUpdate, so the routes cannot drift apart:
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
//     for networkNameReclaimCooldown, its releaser's included.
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
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// How long a released network name is held from every network.
const networkNameReclaimCooldown = 24 * time.Hour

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

// Renames the network the session's user administers to the validated
// (normalized) form of the name, under the rules above. A refusal is answered
// in the result. The name is checked before the budget, so a name that is not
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
	ctx := clientSession.Ctx
	userId := clientSession.ByJwt.UserId
	refusal := func(message string) (*NetworkUpdateResult, error) {
		return &NetworkUpdateResult{
			Error: &NetworkUpdateError{
				Message: message,
			},
		}, nil
	}

	if !networkRenameIdentityBound(ctx, userId) {
		return refusal(networkRenameIdentityNotBoundMessage)
	}

	validatedNetworkName, err := ValidateNetworkName(networkUpdate.NetworkName)
	if err != nil {
		return refusal(err.Error())
	}

	available := false
	// the network the user administers, and its name
	var ownNetworkId *server.Id
	ownNetworkName := ""
	server.Db(ctx, func(conn server.PgConn) {
		available = networkNameAvailableForUser(ctx, conn, validatedNetworkName, userId)
		ownNetworkId, ownNetworkName = networkOfAdminUser(ctx, conn, userId)
	})
	// The near-duplicate rule leaves the user's own network out. The name the
	// network has already changes nothing, so it is set already even when
	// another network's name is within one edit of it, as names given before
	// the rule can be.
	if available && validatedNetworkName != ownNetworkName {
		available = !networkNameNearAnotherNetwork(ctx, validatedNetworkName, ownNetworkId)
	}
	if !available {
		return refusal(networkNameNotAvailableMessage)
	}

	// Claim (the account's first name of its own) and change get separate
	// daily budgets: bundling them would let a normal onboarding claim consume
	// half of a new user's same-day rename budget before they've even picked a
	// real name.
	rateLimitAction := AccountActionChangeNetworkName
	rateLimitDailyLimit := AccountActionChangeNetworkNameDailyLimit
	if networkUpdate.Claim {
		rateLimitAction = AccountActionClaimNetworkName
		rateLimitDailyLimit = AccountActionClaimNetworkNameDailyLimit
	}

	var posts []server.PostFunction
	// the network has the name already: set by an earlier copy of this
	// request, or an earlier rename
	held := false
	// the budget's refusal
	var refused error
	taken := NetworkNameTx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		posts = nil
		held = false
		refused = nil
		available = networkNameAvailableForUser(ctx, tx, validatedNetworkName, userId)
		if !available {
			return
		}

		// the user's network, locked: copies of one rename take turns here,
		// and the later reads the name the earlier set
		var networkId *server.Id
		var oldName *string
		result, err := tx.Query(
			ctx,
			`
			SELECT network_id, network_name FROM network
			WHERE admin_user_id = $1
			FOR UPDATE
			`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var name string
				server.Raise(result.Scan(&networkId, &name))
				oldName = &name
			}
		})
		if oldName != nil && *oldName == validatedNetworkName {
			held = true
			return
		}
		// spent with the rename and under its lock: once per rename, and
		// given back when the write is refused
		if err := CheckAndRecordAccountActionRateLimitInTx(
			ctx,
			tx,
			userId,
			rateLimitAction,
			rateLimitDailyLimit,
			AccountActionDailyWindow,
		); err != nil {
			refused = err
			return
		}

		if networkUpdateBeforeWrite != nil {
			networkUpdateBeforeWrite()
		}

		// A claim's old name is held too. It is usually the name the account
		// was given at sign-up, but a claim is not limited to that one, and the
		// release of a name of the user's own is what the cooldown protects.
		if oldName != nil {
			holdReleasedNetworkNameInTx(ctx, tx, *oldName)
		}

		tag := RaiseNetworkNameWrite(tx.Exec(
			ctx,
			`
				UPDATE network
				SET network_name = $2
				WHERE admin_user_id = $1
			`,
			userId,
			validatedNetworkName,
		))
		// the unique index lets the update set the name on one network only,
		// the one read above
		if networkId != nil && tag.RowsAffected() == 1 {
			recordAccountChangeInTx(ctx, tx, *networkId, AccountChangeTrail{
				Change:   AccountChangeNetworkName,
				Previous: *oldName,
				New:      validatedNetworkName,
			})
			posts = append(posts, IndexNetworkNameInTx(ctx, tx, *networkId, validatedNetworkName))
		}
	})
	if !available || taken {
		return refusal(networkNameNotAvailableMessage)
	}
	if refused != nil {
		return refusal(refused.Error())
	}
	if !held {
		// the rename committed
		server.RunPosts(ctx, posts...)
	}

	return &NetworkUpdateResult{
		NetworkName: validatedNetworkName,
	}, nil
}

// Whether the user may take the name: no other user's network holds it, and it
// is not in its reclaim cooldown. A name the user's own network holds is
// available to it, the cooldown aside, since setting it changes nothing. Reads
// through the query's snapshot, so the write's transaction repeats the check
// that came before it.
func networkNameAvailableForUser(
	ctx context.Context,
	query server.PgCanQuery,
	networkName string,
	userId server.Id,
) bool {
	var adminUserId *server.Id
	result, err := query.Query(
		ctx,
		`
			SELECT admin_user_id FROM network
			WHERE network_name = $1
		`,
		networkName,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var owner server.Id
			server.Raise(result.Scan(&owner))
			adminUserId = &owner
		}
	})
	if adminUserId != nil {
		return *adminUserId == userId
	}
	return !networkNameInReclaimCooldown(ctx, query, networkName)
}

// The network the user administers and its name, as of the query's snapshot:
// nil and "" when the user administers none.
func networkOfAdminUser(
	ctx context.Context,
	query server.PgCanQuery,
	userId server.Id,
) (networkId *server.Id, networkName string) {
	result, err := query.Query(
		ctx,
		`
			SELECT network_id, network_name FROM network
			WHERE admin_user_id = $1
		`,
		userId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&networkId, &networkName))
		}
	})
	return
}

// Whether the name is in its reclaim cooldown, as of the query's snapshot.
func networkNameInReclaimCooldown(
	ctx context.Context,
	query server.PgCanQuery,
	networkName string,
) bool {
	inCooldown := false
	result, err := query.Query(
		ctx,
		`
			SELECT cool_down_until FROM network_name_reclaim
			WHERE old_name = $1
		`,
		networkName,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var coolDownUntil time.Time
			server.Raise(result.Scan(&coolDownUntil))
			inCooldown = server.NowUtc().Before(coolDownUntil)
		}
	})
	return inCooldown
}

// Holds a released name from every network for networkNameReclaimCooldown, in
// the transaction that releases it.
func holdReleasedNetworkNameInTx(ctx context.Context, tx server.PgTx, networkName string) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_name_reclaim (old_name, cool_down_until)
			VALUES ($1, $2)
			ON CONFLICT (old_name) DO UPDATE
			SET cool_down_until = EXCLUDED.cool_down_until
		`,
		networkName,
		server.NowUtc().Add(networkNameReclaimCooldown),
	))
}

// Whether a new network may not take the name, as of the transaction's
// snapshot: a network holds it (networkNameHeldInTx), or it is in its reclaim
// cooldown. A release commits its cooldown with the rename that frees the
// name, so a snapshot sees the name held either way.
func networkNameUnavailableInTx(ctx context.Context, tx server.PgTx, networkName string) bool {
	return networkNameHeldInTx(ctx, tx, networkName) || networkNameInReclaimCooldown(ctx, tx, networkName)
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
