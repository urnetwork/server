// Admission and completion of agent spending. The operation id is a digest,
// never a payment header, an api key or the content of a job. Apply before
// switching any purchase or compute traffic to the new handlers.

package server

// A hold and the usage it becomes share an admission date. A payment can
// remain unresolved after a lost reply. Only a definitive result releases it.
const agentSpendSchemaSql = `
    SET LOCAL lock_timeout = '5s';
    CREATE TABLE agent_spend (
        spend_id bytea PRIMARY KEY CHECK (octet_length(spend_id) = 32),
        network_id uuid NOT NULL,
        api_key_id uuid,
        kind text NOT NULL,
        sku_id text NOT NULL,
        amount_nano_usd bigint NOT NULL CHECK (amount_nano_usd >= 0),
        credit_nano_usd bigint NOT NULL CHECK (credit_nano_usd >= 0),
        admitted_at timestamp NOT NULL,
        charge_nano_usd bigint NOT NULL DEFAULT 0,
        enclave_seconds bigint NOT NULL DEFAULT 0,
        model_calls bigint NOT NULL DEFAULT 0,
        searches bigint NOT NULL DEFAULT 0,
        state text NOT NULL CHECK (state IN ('held','pending','paid','posted','refused','unknown')),
        settlement_terms jsonb,
        fingerprint bytea,
        payer_in_payment boolean NOT NULL DEFAULT false,
        transaction_id text,
        chain text,
        update_time timestamp NOT NULL
    );
    CREATE TABLE agent_enclave_owner (
        network_id uuid NOT NULL,
        enclave_id uuid NOT NULL,
        sidecar_id uuid NOT NULL,
        api_key_id uuid NOT NULL,
        listing_safe boolean NOT NULL DEFAULT false,
        PRIMARY KEY (network_id, enclave_id),
        UNIQUE (network_id, sidecar_id)
    );
    CREATE INDEX agent_spend_network
    ON agent_spend (network_id, spend_id);
    CREATE INDEX agent_spend_open
    ON agent_spend (network_id, api_key_id, admitted_at)
    WHERE state NOT IN ('posted','refused');
    CREATE INDEX agent_spend_unresolved
    ON agent_spend (update_time, spend_id)
    WHERE kind = 'payment' AND state NOT IN ('posted','refused');
    CREATE UNIQUE INDEX agent_spend_transaction
    ON agent_spend (transaction_id) WHERE transaction_id IS NOT NULL;
    CREATE INDEX agent_spend_finished
    ON agent_spend (admitted_at, spend_id)
    WHERE kind <> 'payment' AND state IN ('posted','refused');
`

// Binaries admitting work require the spending table.
func AgentSpendMigrationVersion() int {
	return sqlMigrationVersion(agentSpendSchemaSql)
}
