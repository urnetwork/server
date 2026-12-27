package session

// Whose sign-in a sidecar's client lives on, as its binding keeps it (sidecar_identity_binding.device_client_id and
// session_id; owner decision 1592). A device that is taken out of its network loses that sign-in too
// (model/network_client_remove_sign_in.go), also where it has rested for so long that its client's own row is gone.

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
)

// Whether the client network_client names lives on a person's sign-in, as SQL over its owner row and its parent's: not
// a tagged or an ephemeral one, not one that came by an auth key, and no sidecar's child, whose session is another
// device's.
const sidecarBindingSignInSql = `
	NOT network_client_owner.tagged AND
	NOT network_client_owner.ephemeral AND
	network_client_owner.auth_key_id IS NULL AND
	NOT COALESCE(parent_owner.strict_exp, false)
`

// The app's own client, whose child an app's sidecar is, and the session of the sign-in, for a client that is about to
// be bound: nil each where the client has none, and both for one of no person's sign-in.
func SidecarBindingSignInInTx(ctx context.Context, tx server.PgTx, networkId server.Id, clientId server.Id) (deviceClientId *server.Id, sessionId *server.Id, err error) {
	err = tx.QueryRow(
		ctx,
		`
			SELECT network_client.source_client_id, network_client.session_id
			FROM network_client
			INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
			LEFT JOIN network_client_owner parent_owner ON parent_owner.client_id = network_client.source_client_id
			WHERE
				network_client.client_id = $1 AND
				network_client.network_id = $2 AND
			`+sidecarBindingSignInSql,
		clientId,
		networkId,
	).Scan(&deviceClientId, &sessionId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	return deviceClientId, sessionId, err
}

// Has a bound client's binding name the session that the client moved to.
func followSidecarBindingSessionInTx(ctx context.Context, tx server.PgTx, networkId server.Id, clientId server.Id, sessionId server.Id) error {
	if !server.SidecarMg1Linked() {
		return nil
	}
	_, err := tx.Exec(
		ctx,
		`
			UPDATE sidecar_identity_binding
			SET session_id = $3
			FROM network_client
			INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
			LEFT JOIN network_client_owner parent_owner ON parent_owner.client_id = network_client.source_client_id
			WHERE
				sidecar_identity_binding.client_id = $1 AND
				sidecar_identity_binding.session_id IS DISTINCT FROM $3 AND
				network_client.client_id = $1 AND
				network_client.network_id = $2 AND
			`+sidecarBindingSignInSql,
		clientId,
		networkId,
		sessionId,
	)
	return err
}
