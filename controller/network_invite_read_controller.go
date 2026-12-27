package controller

// POST /network/member-invite-read (§7.5): public, its credential the invite's bearer in the body. Limited per caller address and per
// invite before the invite is read, each counted in the shared IP rate-limit histories, by the address's hash and the invite's id
// (I-13). A bearer that doesn't parse counts against its caller's address too, so guessing costs the same as reading.
//
// Nothing here logs or answers the bearer.

import (
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Tunables of the limits.
type NetworkInviteReadSettings struct {
	// One caller address's reads in AddressLookback, whatever the invites: 60 in 10 min, a workshop whose people join from one room.
	// Non-positive limits nothing.
	AddressLimit    int
	AddressLookback time.Duration
	// One invite's reads in InviteLookback, whatever the addresses: 60 in 10 min. Non-positive limits nothing.
	InviteLimit    int
	InviteLookback time.Duration
}

func DefaultNetworkInviteReadSettings() *NetworkInviteReadSettings {
	return &NetworkInviteReadSettings{
		AddressLimit:    60,
		AddressLookback: 10 * time.Minute,
		InviteLimit:     60,
		InviteLookback:  10 * time.Minute,
	}
}

// The prefix of the reads' rate-limit histories.
const networkInviteReadRateLimitKeyPrefix = "network_invite_read."

func ReadNetworkMemberInvite(args *model.ReadNetworkMemberInviteArgs, clientSession *session.ClientSession) (*model.ReadNetworkMemberInviteResult, error) {
	return readNetworkMemberInviteWithSettings(args, clientSession, DefaultNetworkInviteReadSettings())
}

func readNetworkMemberInviteWithSettings(args *model.ReadNetworkMemberInviteArgs, clientSession *session.ClientSession, settings *NetworkInviteReadSettings) (*model.ReadNetworkMemberInviteResult, error) {
	if err := limitNetworkInviteRead(clientSession, args.InviteId(), settings); err != nil {
		return nil, err
	}
	return model.ReadNetworkMemberInvite(args, clientSession)
}

// Counts one read against the caller's address and against the invite, and refuses past either limit. An address that can't be read counts
// as one caller for everybody without one, so it lifts no limit.
func limitNetworkInviteRead(clientSession *session.ClientSession, inviteId *server.Id, settings *NetworkInviteReadSettings) error {
	rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
	if err != nil {
		clientAddressHash, _, err := clientSession.ClientAddressHashPort()
		if err != nil {
			clientAddressHash = [32]byte{}
		}
		rateLimitClient = server.NewStoredRateLimitClient(clientAddressHash)
	}
	now := server.NowUtc()
	take := func(target string, limit int, lookback time.Duration) error {
		if limit <= 0 {
			return nil
		}
		_, allowed, err := server.CheckIpRateLimitAttempt(clientSession.Ctx, rateLimitClient, target, now, server.IpRateLimitAttemptSettings{
			KeyPrefix:       networkInviteReadRateLimitKeyPrefix,
			AddressLookback: lookback,
			// the history holds this attempt and refuses at its limit
			AddressLimit:   limit + 1,
			GlobalLookback: lookback,
			GlobalLimit:    limit + 1,
		})
		switch {
		case err != nil:
			return fmt.Errorf("invite read rate limit: %w", err)
		case !allowed:
			return &model.NetworkEnrollRefusal{
				Status: http.StatusTooManyRequests, Code: "rate_limited", Message: "Too many tries. Try again later.",
				RetryAfter: int(lookback / time.Second),
			}
		}
		return nil
	}
	if err := take("", settings.AddressLimit, settings.AddressLookback); err != nil {
		return err
	}
	if inviteId == nil {
		return nil
	}
	return take("invite_"+inviteId.String(), settings.InviteLimit, settings.InviteLookback)
}
