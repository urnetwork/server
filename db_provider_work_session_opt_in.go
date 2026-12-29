// The provider work session journal, written only for its signer.
//
// The journal's trigger on network_client_connection
// (db_provider_work_session.go) appended an event for the connections of every
// provider client. The journal is read by the signer alone
// (model/provider_work_session.go), which is optional; without one the appends
// cost every connect and disconnect of a provider a head and an event that
// nothing reads.
//
// The trigger now appends only in a transaction that opts in with
// urnetwork.provider_work_cooperating. The connection owners already set it
// where they take the endpoint fences (model
// providerWorkLockSessionMutationHeadInTx), which from this change they do only
// for a configured signer.
//
// # Rolling deploys
//
// A process of an earlier release sets the setting for every connection it
// writes, so it fences and journals exactly as before while it runs. A process
// of this release takes no fence and appends nothing, so neither waits for the
// other's fence. The connection rows themselves are written the same way by
// both, and an earlier process retires a connection whose admit this release did
// not journal, as it does for a connection that opened before the journal held
// its client. Going back to the earlier release resumes its journal; no
// migration has to be undone.
//
// # A later signer
//
// The journal is no longer complete: a connection written without the opt-in
// leaves no trace in it. Deploying a signer later therefore needs a migration
// that journals every connection again, as the append for provider clients only
// (db_provider_work_session_providers.go) already does.
package server

// The trigger with the opt-in before everything else it does. It replaces the
// function's body only, with no table lock, so it applies before or after any
// deploy.
const providerWorkSessionMutationOptInSql = `
SET LOCAL lock_timeout = '5s';
CREATE OR REPLACE FUNCTION provider_work_session_mutation() RETURNS trigger LANGUAGE plpgsql AS $session_mutation$
BEGIN
` + providerWorkSessionMutationOptInClauseSql + ` IF TG_OP='UPDATE' AND ROW(OLD.client_id,OLD.connection_id,OLD.connected,OLD.extender_id)
  IS NOT DISTINCT FROM ROW(NEW.client_id,NEW.connection_id,NEW.connected,NEW.extender_id) THEN RETURN NEW; END IF;
 IF TG_OP<>'INSERT' AND OLD.connected THEN
  PERFORM provider_work_session_append(OLD.client_id,OLD.connection_id,'retire',NULL);
 END IF;
 IF TG_OP<>'DELETE' AND NEW.connected THEN
  PERFORM provider_work_session_append(NEW.client_id,NEW.connection_id,'admit',NEW.extender_id);
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END;
$session_mutation$;
`

// What the opt-in adds to the v776 body. The trigger runs after the row's
// change, so its return value is ignored. The setting reads null in a session
// that never set it and empty after a transaction that did.
const providerWorkSessionMutationOptInClauseSql = ` IF current_setting('urnetwork.provider_work_cooperating',true) IS DISTINCT FROM '1' THEN RETURN NULL; END IF;
`
