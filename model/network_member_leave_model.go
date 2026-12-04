package model

// §7.5's person left with no network (owner decision 854; QD-1722). A person
// whose network converted into a team in place holds no personal network beside
// the team, so once its membership ends, none of its own sign-ins would land
// anywhere and its email would stay taken: someone else's act would lock it out
// of its own account. So the act that ends a membership gives a person it
// leaves with no network to sign in to a new, empty personal network, in the
// same transaction, and every sign-in the person has lands there
// (NetworkOfOwnSignInSql).
//
//	acts      POST /network/member-remove and SCIM's active=false
//	          (DenyNetworkMemberInTx), a MemberRevoke in the config log
//	          (removeConfigMemberInTx), and the team's own deletion
//	          (removeNetworkTeamInTx). An account's deletion is none: the person
//	          goes with it (removeNetworkMembershipsOfUserInTx)
//	who       a user that still exists and whose sign-ins find no network: it
//	          owns none, and none it converted still holds its membership. A
//	          member that keeps a personal network is given nothing, and one that
//	          is still a member of another team is, since a sign-in lands in the
//	          person's own network and a team is reached by switching from it
//	holds     what a sign-up's network holds and nothing of the team: a name of
//	          NamePrefix and random hexadecimal, which its owner may change, a
//	          referral code and the created event the statistics replay. It has
//	          no devices, config, mail or storage; the day's free data is the
//	          daily run's (RefreshFreeTransferBalances)
//	once      the user's row is locked first, so two acts that end two of one
//	          person's memberships make one network between them
//
// The team's admin event of the removal is the record of the act: the new
// network's own log holds none, since nothing in it happened by anyone's act.
// The name search's entry commits with the network, and each process's index
// reads it from the search's update log.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/urnetwork/server"
)

// Tunables of the network a person left with none is given.
type NetworkMemberLeaveSettings struct {
	// The random bytes of the new network's name, two characters each. At
	// least 4, so that no two names are a single edit apart but by a chance
	// the name's check meets.
	NameRandomByteCount int
	// The names tried before the act that ends the membership fails.
	NameTryCount int
}

func DefaultNetworkMemberLeaveSettings() *NetworkMemberLeaveSettings {
	return &NetworkMemberLeaveSettings{
		NameRandomByteCount: 8,
		NameTryCount:        4,
	}
}

// The start of the new network's name.
const networkMemberLeaveNamePrefix = "network-"

// What the new network depends on apart from the database, so tests can replace
// it.
type networkMemberLeave struct {
	settings    *NetworkMemberLeaveSettings
	random      func(b []byte) error
	labelHolder NetworkLabelHolder
}

func newNetworkMemberLeave() *networkMemberLeave {
	return &networkMemberLeave{
		settings: DefaultNetworkMemberLeaveSettings(),
		random: func(b []byte) error {
			_, err := rand.Read(b)
			return err
		},
		labelHolder: defaultNetworkLabelHolder(),
	}
}

// No name was free in NameTryCount tries: the act that ends the membership
// fails, and nothing of it commits.
var errNetworkMemberLeaveName = errors.New("no free name for the network of a person left with none")

// Gives userId a new, empty personal network in the caller's transaction, at
// now, where it has none to sign in to (the file header), and answers its id,
// nil where it gives none. The caller has deleted the membership it ends.
func keepNetworkOfLeftUserInTx(ctx context.Context, tx server.PgTx, userId server.Id, now time.Time) *server.Id {
	return newNetworkMemberLeave().keepInTx(ctx, tx, userId, now)
}

func (self *networkMemberLeave) keepInTx(ctx context.Context, tx server.PgTx, userId server.Id, now time.Time) *server.Id {
	if !server.SidecarMg6Linked() {
		return nil
	}
	// the user's row, locked to the commit: a user that is gone needs none, and
	// another act ending another of its memberships waits and finds this one's
	found := false
	result, err := tx.Query(ctx, `SELECT 1 FROM network_user WHERE user_id = $1 FOR UPDATE`, userId)
	server.WithPgResult(result, err, func() {
		found = result.Next()
	})
	if !found {
		return nil
	}
	signsIn := false
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT `+NetworkOfOwnSignInSql("$1::uuid")+` IS NOT NULL`,
		userId,
	).Scan(&signsIn))
	if signsIn {
		return nil
	}

	networkId := server.NewId()
	name := self.nameInTx(ctx, tx, now)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network (network_id, network_name, admin_user_id, contains_profanity)
			VALUES ($1, $2, $3, false)
		`,
		networkId,
		name,
		userId,
	))
	CreateNetworkReferralCodeInTx(ctx, tx, networkId)
	// the post moves this process's own index, which the poll of the update log
	// moves too
	IndexNetworkNameInTx(ctx, tx, networkId, name)
	event := NewAuditNetworkEvent(AuditEventTypeNetworkCreated)
	event.NetworkId = networkId
	event.EventTime = now
	addAuditNetworkEventInTx(ctx, tx, event)
	return &networkId
}

// A name no network holds, no reclaim tombstone holds and dns_label does not
// hold. Raises errNetworkMemberLeaveName when NameTryCount random names are all
// held.
func (self *networkMemberLeave) nameInTx(ctx context.Context, tx server.PgTx, now time.Time) string {
	for range self.settings.NameTryCount {
		suffix := make([]byte, self.settings.NameRandomByteCount)
		server.Raise(self.random(suffix))
		name := networkMemberLeaveNamePrefix + hex.EncodeToString(suffix)
		if !networkNameHeldInTx(ctx, tx, name) &&
			!networkNameReclaimHeldInTx(ctx, tx, name, now) &&
			!self.labelHolder.HoldsNameInTx(ctx, tx, name) {
			return name
		}
	}
	panic(errNetworkMemberLeaveName)
}
