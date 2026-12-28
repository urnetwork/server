package model

// The payout wallet change trail: every change of where a network's payouts go
// that owes the payout wallet notice (security_notice_model.go) is also
// recorded with who made it, in the change's transaction, as an
// audit_network_event of type payout_wallet_changed.
//
// The notice tells the owner. The trail lets an investigation see later which
// sign-in or which device made a change: the notice's outbox row is pruned
// after delivery, and a deleted account takes its users, sessions, clients
// and devices with it, while the audit feed keeps a network's events for
// AuditNetworkEventExpiration whatever happens to the network.
//
// A record holds the changes as the notice lists them (masked wallets) and the
// actor (session.RequestActor): the credential (the network's sign-in, a
// device's client token, an API key or an OAuth identity); the kind of the
// sign-in session (password, an SSO provider, wallet, seed phrase, auth code,
// ...), read from the session store at change time, since the session is gone
// once the account is; the user, device, client and session ids; the declared
// device type, app version and origin; the user agent; and the bucket hash of
// the client address (server.ClientIpHash). Never the address. A change whose
// wallets could not be read, before it (its watch's first read failed) or after
// it, owes no notice and is still recorded, its unread wallets marked
// (SecurityWalletChange.PreviousUnread, NewUnread).

import (
	"context"
	"encoding/json"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Who made a payout wallet change, as its trail records it.
type PayoutWalletChangeActor struct {
	// session.RequestCredential*, or "" when no credential authenticated the
	// request
	Credential string `json:"credential,omitempty"`
	// the kind the credential's session was registered with
	// (session.NetworkSession.Kind); PayoutWalletSessionKindUnknown when the
	// session store holds no such session, PayoutWalletSessionKindUnavailable
	// when it did not answer in time, and "" for a credential without a
	// session
	SessionKind   string     `json:"session_kind,omitempty"`
	UserId        *server.Id `json:"user_id,omitempty"`
	DeviceId      *server.Id `json:"device_id,omitempty"`
	ClientId      *server.Id `json:"client_id,omitempty"`
	RootClientId  *server.Id `json:"root_client_id,omitempty"`
	SessionId     *server.Id `json:"session_id,omitempty"`
	DeviceType    string     `json:"device_type,omitempty"`
	AppVersion    string     `json:"app_version,omitempty"`
	Distribution  string     `json:"distribution,omitempty"`
	BrowserOrigin string     `json:"browser_origin,omitempty"`
	UserAgent     string     `json:"user_agent,omitempty"`
	// hex of the bucket hash of the client address
	ClientIpHash string `json:"client_ip_hash,omitempty"`
}

// The details of a payout_wallet_changed audit event.
type PayoutWalletChangeTrail struct {
	Changes []*SecurityWalletChange `json:"changes"`
	// nil for a change no request made: a task or an operator command
	Actor *PayoutWalletChangeActor `json:"actor"`
}

const (
	PayoutWalletSessionKindUnknown     = "unknown"
	PayoutWalletSessionKindUnavailable = "unavailable"
)

// How long a change waits for the session store to name its session's kind.
// The read runs in the change's transaction; a payout wallet change is rare.
// Tests shorten it rather than wait.
var payoutWalletTrailSessionKindTimeout = 500 * time.Millisecond

// The actor of the request whose session ctx belongs to, or nil.
func payoutWalletChangeActor(ctx context.Context) *PayoutWalletChangeActor {
	requestActor, ok := session.RequestActorFromContext(ctx)
	if !ok {
		return nil
	}
	actor := &PayoutWalletChangeActor{
		Credential:    requestActor.Credential,
		UserId:        requestActor.UserId,
		DeviceId:      requestActor.DeviceId,
		ClientId:      requestActor.ClientId,
		RootClientId:  requestActor.RootClientId,
		SessionId:     requestActor.SessionId,
		DeviceType:    requestActor.DeviceType,
		AppVersion:    requestActor.AppVersion,
		Distribution:  requestActor.Distribution,
		BrowserOrigin: requestActor.BrowserOrigin,
		UserAgent:     requestActor.UserAgent,
		ClientIpHash:  requestActor.ClientIpHash,
	}
	if requestActor.SessionId != nil && requestActor.NetworkId != nil {
		kindCtx, cancel := context.WithTimeout(ctx, payoutWalletTrailSessionKindTimeout)
		kind, err := session.SessionMintKind(kindCtx, *requestActor.NetworkId, *requestActor.SessionId)
		cancel()
		switch {
		case err != nil:
			actor.SessionKind = PayoutWalletSessionKindUnavailable
		case kind == "":
			actor.SessionKind = PayoutWalletSessionKindUnknown
		default:
			actor.SessionKind = kind
		}
	}
	return actor
}

// Records the changes of where the network's payouts go, made in the caller's
// transaction, with the actor of the request ctx belongs to. A failure fails
// the change, as any of its own statements would.
func recordPayoutWalletChangeTrailInTx(ctx context.Context, tx server.PgTx, networkId server.Id, changes []*SecurityWalletChange) {
	if len(changes) == 0 {
		return
	}
	trail := &PayoutWalletChangeTrail{
		Changes: changes,
		Actor:   payoutWalletChangeActor(ctx),
	}
	details, err := json.Marshal(trail)
	server.Raise(err)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO audit_network_event (
				event_id,
				event_time,
				network_id,
				event_type,
				event_details
			)
			VALUES ($1, $2, $3, $4, $5)
		`,
		server.NewId(),
		server.NowUtc(),
		networkId,
		AuditEventTypePayoutWalletChanged,
		string(details),
	))
}
