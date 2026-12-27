package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Whether userId's own sign-in brought the sidecar whose client token byJwt is,
// for what only that person reads on a network that keeps its own storage, where
// this server holds no log to say whose device a client is (DESIGN-COMPUTE
// §14.3). True only where all of it holds:
//
//   - the client is a sidecar's, owned by userId, and neither tagged, ephemeral
//     nor enrolled with an auth key, which are a server's, an agent's, an
//     enclave's and a Delegation's;
//   - no sidecar's client minted it: a server's or an enclave's token mints
//     children that carry none of its marks but strict_exp;
//   - the token is not one of those that a network hands out: an Embed
//     network's, an agent key's or an adopted device's
//     (ClientCredentialRefusesAdmin);
//   - its session began with a person's sign-in (session.SessionSignedIn) and
//     not with an API key, which may be an agent's and whose client's rows say
//     nothing of it;
//   - nobody ended either (decision 1584): the client is active, the session is
//     not revoked, and no sidecar of the same app was removed. An app's own
//     client outlives its sidecar's removal and can mint the next one, which no
//     approval here holds back, so it reads again only after a new sign-in.
//
// What it cannot tell, it refuses: a token of no session, a session the store
// does not hold, a client with no owner row, a binary that does not link MG0 and
// MG1. An error is the caller's to refuse on.
func ClientOfOwnSignIn(ctx context.Context, byJwt *session.ByJwt, userId server.Id) (own bool, returnErr error) {
	if !server.SidecarMg0Linked() || !server.SidecarMg1Linked() || byJwt == nil || byJwt.ClientId == nil || !byJwt.StrictExp ||
		byJwt.ApiKeyId != nil || byJwt.GuestMode || byJwt.LagGuest || byJwt.SessionId == nil {
		return false, nil
	}
	marked := false
	if r := server.HandleError(func() {
		if ClientCredentialRefusesAdmin(ctx, byJwt) {
			return
		}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT EXISTS (
						SELECT 1
						FROM network_client
						INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
						LEFT JOIN network_client_owner parent_owner ON parent_owner.client_id = network_client.source_client_id
						WHERE
							network_client.client_id = $1 AND
							network_client.network_id = $2 AND
							network_client.active = true AND
							network_client_owner.owner_user_id = $3 AND
							network_client_owner.strict_exp AND
							network_client_owner.auth_key_id IS NULL AND
							NOT network_client_owner.tagged AND
							NOT network_client_owner.ephemeral AND
							NOT COALESCE(parent_owner.strict_exp, false) AND
							NOT EXISTS (
								SELECT 1
								FROM sidecar_identity
								INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
								INNER JOIN network_client removed ON removed.client_id = sidecar_identity_binding.client_id
								WHERE
									sidecar_identity.network_id = $2 AND
									sidecar_identity.status = $4 AND
									removed.source_client_id = network_client.source_client_id
							)
					)
				`,
				*byJwt.ClientId,
				byJwt.NetworkId,
				userId,
				SidecarIdentityStatusRevoked,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&marked))
				}
			})
		})
	}); r != nil {
		return false, fmt.Errorf("client of a sign-in: %v", r)
	}
	if !marked {
		return false, nil
	}
	own, err := session.SessionSignedIn(ctx, byJwt.NetworkId, *byJwt.SessionId)
	if err != nil {
		return false, fmt.Errorf("client of a sign-in: %w", err)
	}
	if !own {
		return false, nil
	}
	// last, so a sign-out that landed meanwhile counts
	if err := session.CheckSession(ctx, byJwt.NetworkId, *byJwt.SessionId); errors.Is(err, session.ErrSessionRevoked) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("client of a sign-in: %w", err)
	}
	return true, nil
}
