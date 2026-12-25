// Agents as customers on server main (sidecar DESIGN-MCP.md §51.5, §51.8, §51.12;
// AGENTS-HANDOFF.md items 1, 2, 3, 8 and 9; CO-148, CO-150; D-AG-2, D-AG-3, D-AG-9,
// D-AG-10, D-AG-18). New tables only: nothing existing is locked, scanned or
// rewritten, so it applies under the usual five-second lock bound while the
// running release writes none of them.
//
//	network_agent              an agent's own sign-up: the network is agent_only while
//	                           person_attach_time is null; a paid sign-up is marked, and
//	                           the paid sign-ups' daily budget counts these rows (Q-AG-3).
//	                           A network an unauthenticated x402 purchase made names its
//	                           settle transaction, once (a replay makes no second
//	                           network), and the paying wallet it is bound to. No
//	                           address is kept.
//	account_api_key_policy     an agent key's name lives on account_api_key; here its
//	                           caps in dollars and bytes a day and a month, its allowed
//	                           locations, its expiry, its revoke and its x402 payment cap
//	                           (at most $100 a payment)
//	account_api_key_client     the clients, and so the proxies, a key opened: its revoke
//	                           removes them, and the usage drain counts their bytes to it
//	account_api_key_usage_day  per key per UTC day, counts only: bytes, enclave seconds,
//	                           model calls, compute charges, searches, purchases. Never a
//	                           site, a destination, content, a DNS query or an address.
//	                           Kept 400 days, as the day rollups are
//	x402_purchase              every x402 purchase by its settle transaction, the key it
//	                           was made with, its sku and amount; a compute credit's
//	                           amount waits here for the compute ledger, which writes one
//	                           lot of market x402 per settlement (§48.8; entry 23)
//	team_x402_period           a Team month or a further seat's month bought by x402:
//	                           prepaid, with no subscription, credit line or usage
//	                           billing (§51.8; DESIGN §20.9)
package server

const agentAccountsSchemaSql = `
	SET LOCAL lock_timeout = '5s';

	CREATE TABLE network_agent (
		network_id uuid NOT NULL PRIMARY KEY,
		create_time timestamp NOT NULL,
		paid_signup boolean NOT NULL,
		person_attach_time timestamp NULL,
		signup_transaction varchar(256) NULL,
		payer_wallet varchar(128) NULL,
		payer_chain varchar(32) NULL
	);
	CREATE INDEX network_agent_paid_signup_create_time
	ON network_agent (create_time) WHERE paid_signup;
	CREATE UNIQUE INDEX network_agent_signup_transaction
	ON network_agent (signup_transaction) WHERE signup_transaction IS NOT NULL;

	CREATE TABLE account_api_key_policy (
		api_key_id uuid NOT NULL PRIMARY KEY,
		network_id uuid NOT NULL,
		spend_day_nano_usd bigint NULL,
		spend_month_nano_usd bigint NULL,
		byte_day bigint NULL,
		byte_month bigint NULL,
		locations text[] NULL,
		expire_time timestamp NULL,
		revoke_time timestamp NULL,
		payment_cap_nano_usd bigint NULL,
		update_time timestamp NOT NULL
	);
	CREATE INDEX account_api_key_policy_network_id
	ON account_api_key_policy (network_id);

	CREATE TABLE account_api_key_client (
		client_id uuid NOT NULL PRIMARY KEY,
		api_key_id uuid NOT NULL,
		network_id uuid NOT NULL,
		create_time timestamp NOT NULL
	);
	CREATE INDEX account_api_key_client_api_key_id
	ON account_api_key_client (api_key_id);
	CREATE INDEX account_api_key_client_network_id
	ON account_api_key_client (network_id);

	CREATE TABLE account_api_key_usage_day (
		network_id uuid NOT NULL,
		api_key_id uuid NOT NULL,
		day date NOT NULL,
		byte_count bigint NOT NULL DEFAULT 0,
		enclave_seconds bigint NOT NULL DEFAULT 0,
		model_calls bigint NOT NULL DEFAULT 0,
		charge_nano_usd bigint NOT NULL DEFAULT 0,
		searches bigint NOT NULL DEFAULT 0,
		purchase_count bigint NOT NULL DEFAULT 0,
		purchase_nano_usd bigint NOT NULL DEFAULT 0,
		update_time timestamp NOT NULL,
		PRIMARY KEY (network_id, api_key_id, day)
	);
	CREATE INDEX account_api_key_usage_day_day
	ON account_api_key_usage_day (day);

	CREATE TABLE x402_purchase (
		transaction_id varchar(256) NOT NULL PRIMARY KEY,
		network_id uuid NOT NULL,
		api_key_id uuid NULL,
		sku_id varchar(64) NOT NULL,
		amount_nano_usd bigint NOT NULL,
		chain varchar(32) NOT NULL,
		purchase_time timestamp NOT NULL,
		compute_credit_nano_usd bigint NULL,
		ledger_credit_time timestamp NULL
	);
	CREATE INDEX x402_purchase_network_id_purchase_time
	ON x402_purchase (network_id, purchase_time);
	CREATE INDEX x402_purchase_api_key_id_purchase_time
	ON x402_purchase (api_key_id, purchase_time) WHERE api_key_id IS NOT NULL;
	CREATE INDEX x402_purchase_ledger_pending
	ON x402_purchase (purchase_time) WHERE compute_credit_nano_usd IS NOT NULL AND ledger_credit_time IS NULL;

	CREATE TABLE team_x402_period (
		transaction_id varchar(256) NOT NULL PRIMARY KEY,
		network_id uuid NOT NULL,
		kind smallint NOT NULL,
		seats integer NOT NULL,
		start_time timestamp NOT NULL,
		end_time timestamp NOT NULL
	);
	CREATE INDEX team_x402_period_network_id_end_time
	ON team_x402_period (network_id, end_time);
`

// The position of the migration, found by its SQL, for its tests and the
// monitor's contract, so both follow it wherever a merge places it.
func AgentAccountsMigrationVersion() int {
	return sqlMigrationVersion(agentAccountsSchemaSql)
}
