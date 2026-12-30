//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The Redis families a world's stores hold that no row of metadata_list.yml names by its key (INTEGRATION.md 10.3's
// check 2), each with what stands for the row.

package sidecare2e

import (
	"regexp"

	"github.com/urnetwork/sidecar/sidecartest"
)

// How connect logs the end of a handshake that nobody answers. One that its own client ends sooner, as the end of a case
// does, is no error and is logged as none.
const caseHandshakeUnanswered = ` completeHandshake failed: tls handshake timeout after 1m0s$`

// The ids and hashes of a key.
const (
	caseRedisId   = `[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`
	caseRedisHash = `[0-9a-f]{64}`
	// a customer, a payment or a checkout of Stripe's
	caseStripeId = `[a-z]+_[0-9A-Za-z_]+`
)

// A family whose row says it in words, and one the platform writes with no Sidecar on. A
// key outside every pattern and every row is a finding, so a new family is one until someone says what covers it.
func defaultCaseRedisFamilies() []*sidecartest.CaseRedisFamily {
	families := []*sidecartest.CaseRedisFamily{}
	covered := func(row string, says string, pattern string) {
		families = append(families, &sidecartest.CaseRedisFamily{Pattern: regexp.MustCompile(`^` + pattern + `$`), Row: row, Says: says})
	}
	covered("api-1", "the origins of card purchases",
		`stripe-card-origin-fields:\{(network:`+caseRedisId+`|pro-checkouts:`+caseRedisId+`|session:`+caseStripeId+`)\}`)
	covered("api-1", "the holds on them",
		`stripe-card-hold:\{(network:`+caseRedisId+`|(address|email):`+caseRedisHash+`|(customer|session):`+caseStripeId+`)\}`)
	covered("api-1", "the failed cards of each buyer",
		`stripe-card-failures:(network:`+caseRedisId+`|(customer|intent):`+caseStripeId+`)`)
	covered("api-1", "the declined cards of each checkout", `stripe-checkout-decline-events:\{`+caseStripeId+`\}`)
	covered("api-3", "under POST /auth/sso-discover's own key prefix", `sso_discover\.\{address_`+caseRedisHash+`\}\.address`)
	covered("api-3", "per caller address hash under POST /network/member-invite-read's own key prefix and per invitation under {invite_<invite_id>}",
		`network_invite_read\.\{(invite_`+caseRedisId+`\}\.(global|address\.`+caseRedisHash+`)|address_`+caseRedisHash+`\}\.address)`)
	covered("api-11", "Redis enrollment attempt histories",
		`network_enroll\.\{(enroll_key_`+caseRedisId+`\}\.(global|address\.`+caseRedisHash+`)|address_`+caseRedisHash+`\}\.address)`)
	covered("api-11", "{dpop_<client_id>} (proof jti)", `\{dpop_`+caseRedisId+`\}[A-Za-z0-9_-]+`)
	covered("api-14", "report attempts per caller address hash", `abuse_report\.\{address_`+caseRedisHash+`\}\.address`)
	covered("compute-12", "the routes' per-address limit on api-3's {address_<hash>} histories, under the routes' own key prefix",
		`compute_model_(index|chunk)\.\{address_`+caseRedisHash+`\}\.address_[0-9]+`)
	covered("connect-1", "the Redis contract-hole projection (existing)",
		`contract-hole:v2:\{(`+caseRedisId+`:`+caseRedisId+`\}:(count|members|closed|publication|oversized)|refresh\}:ready)`)
	covered("connect-1", "the Redis contract_create_request record for retries", `contract_create_request:\{`+caseRedisId+`\}:`+caseRedisId)
	covered("connect-1", "the Redis relay-carried record of a client pair", `relay-carried:v1:\{`+caseRedisId+`:`+caseRedisId+`\}`)
	covered("compute-1", "{cmpd_<k_p>} (direct calls in flight",
		`\{cmpd_`+caseRedisHash+`\}:(n:[0-9]+|h:[0-9]+|q|r:[0-9a-f]{32}:[0-9a-f]{32})`)
	covered("compute-1", "{cmpp_<k_p>} (direct calls pending", `\{cmpp_`+caseRedisHash+`\}:(f|p|d:[0-9]{8}:([crow]|n:[0-9a-f]{32}))`)
	covered("api-13", "Redis network_tier_versioned:<network_id>", `network_tier_versioned:`+caseRedisId)
	covered("api-13", "the connected_sidecar sorted set", `\{sq_`+caseRedisId+`\}connected_sidecar`)
	covered("api-13", "the verified flag", `\{sq_`+caseRedisId+`\}verified`)
	covered("api-13", "{sq_<network_id>} (rates", `\{sq_`+caseRedisId+`\}(rate:|rate_debit:).+`)
	// an erasure at the storage limit uploads its closures within a day's allowance and a turn of the network's pacing
	covered("api-13", "each erasing sidecar's closure bytes for the day", `\{sq_`+caseRedisId+`\}closure_(bytes_day|pace|turns)`)
	covered("api-13", "{escrow_<balance_id>}approx_floor", `\{escrow_`+caseRedisId+`\}approx_floor`)
	covered("api-13", "escrow's per-balance Redis reservations (existing)",
		`\{escrow_`+caseRedisId+`\}(approx_reserved|approx_contracts|approx_expiry|approx_recovery_v2|approx_pending_v3|net|net_revision)`)

	earlier := func(writer string, pattern string) {
		families = append(families, &sidecartest.CaseRedisFamily{Pattern: regexp.MustCompile(`^` + pattern + `$`), Earlier: writer})
	}
	earlier("model/network_client_model.go: a client's own key, its post-quantum key's hash, its connections, and how often "+
		"each error ended one, by the error's words without its addresses",
		`(ckey|ckeypq)_`+caseRedisId+`|\{(ce|cen)_`+caseRedisId+`\}(count|message_.+)|\{pcc_`+caseRedisId+`\}`)
	earlier("model/network_client_reliability_model.go: each client's connections and transfers in a block of time, by shard",
		`client_reliability_stats\.[0-9]+\.[0-9]+`)
	earlier("model/network_client_location_model.go: the places providers are in, and the scored providers of each",
		`location_directory_v3|\{cs_[01]_[a-z]_`+caseRedisId+`_`+caseRedisId+`\}[acfms]_[lg](_[0-9a-z]+)*`)
	earlier("model/network_client_score_capability.go: the providers that can do each thing a search asks for",
		`\{provider_(capability_(dualstack|tcp)|post_quantum_positive|modern)\}`)
	earlier("model/search_provider_stats_model.go: how often each provider came up in an hour's searches", `search_provider_match(\.[0-9]+|_periods)`)
	earlier("model/network_client_resident_model.go: a client's resident", `ncr_`+caseRedisId)
	earlier("model/subscription_model.go: a network's plan and balances",
		`pro_versioned:`+caseRedisId+`|\{account_balance_`+caseRedisId+`\}(np|npbc)`)
	earlier("controller/subscription_details_controller.go: a network's subscriptions as the stores last said, and how often a "+
		"change dropped them", `subscription_details(_generation)?:`+caseRedisId)
	earlier("model/peer_model.go, model/peer_admission_model.go and model/provider_intent_model.go: a network's connected peers, and "+
		"for minutes the slot that a removed client left",
		`\{np_`+caseRedisId+`\}(connected|connected_provider|connected_proxy|disconnected|eid|meta|(mr|mv|p|released|left_[^:]*):.*|pi|pi_exempt|pi_expire|pi_present|store_place)`)
	earlier("session: a network's sessions, each one's row, last use and revocation, and when the next of them is due",
		`\{ns_`+caseRedisId+`\}((s|u|r|op):`+caseRedisId+`|[a-z_]+)|\{nsi_[0-9]{2}\}(z|r:`+caseRedisId+`)?|\{ca_`+caseRedisId+`\}[hrz]|\{rv_`+caseRedisId+`_[0-9]+\}|jwt_network_id_[cu]_`+caseRedisId)
	// a stream's key is the ids of its two ends and of the clients between them, 16 bytes each and as they are
	earlier("model/stream_model.go: the streams of a pair of clients, each stream's id and contracts, and each client's hops, for a day",
		`\{(?s:.{8,160})\}s2_sk_(sid|cs)|\{`+caseRedisId+`\}s2_(c_hops|c_eid|ct_sk|ct_sid)|\{`+caseRedisId+`\.`+caseRedisId+`\}s2_pk`)
	earlier("model/stream_authorization_model.go: which client is at each end of a stream, for as long as it may stay",
		`\{sa_`+caseRedisId+`\}[bpr]`)
	earlier("model/client_close_model.go: a client removed, or asked to close its contracts", `\{`+caseRedisId+`\}c_(removed|close)`)
	earlier("model/provider_liveness_lease.go: when each provider was last heard, and the processes that write it",
		`\{provider_live(:[0-9]{2}|_writers:2)\}`)
	earlier("model/egress_index.go: the providers no search may answer, whole and by shard", `\{provider_hard_exclusions(:[0-9]+:[0-9]+)?\}(:generation)?`)
	earlier("model/clock_model.go: the bytes the whole platform has carried", `clock\.transfer_byte_count\.block_[0-9]+`)
	earlier("model/network_create_source_limit.go: networks created from a source network, by its keyed hash, and from an ASN",
		`\{ncsrc_(`+caseRedisHash+`|asn_[0-9]+)\}w[0-9]+_[0-9]+`)
	earlier("model/auth_model_attempt.go and model/auth_address_lookup.go: the sign-in attempts of an address and an account, of "+
		"each address on an account, and the lookups an account made",
		`auth_attempt\.\{[a-z]+_(`+caseRedisHash+`|`+caseRedisId+`)\}\.[a-z]+(\.`+caseRedisHash+`)?`)
	earlier("model/network_client_data_cap_model.go: the bytes each paying client's contracts settled in one half minute, until they "+
		"are added to its month in Postgres", `client_data_usage\.[0-9]+\.[0-9]+`)
	earlier("controller/subscription_stripe_card_hold.go and controller/subscription_stripe_pro_checkout.go: who started a card "+
		"purchase, a session and a network, the caller's address by its keyed hash, and a network's Pro checkouts, for 48 hours",
		`stripe-card-origin-fields:\{(network:`+caseRedisId+`|pro-checkouts:`+caseRedisId+`|session:cs_[A-Za-z0-9_]+)\}`)
	earlier("model/onboarding_event_model.go: a day's onboarding counts", `\{ocd_[^}]+\}[0-9]+`)
	earlier("model/onboarding_rate_limit.go: the calls to an onboarding or checkout route, from an address, by its hash, and in all",
		`onboarding\.[a-z_]+\.\{[a-z_]+\}\.(address\.`+caseRedisHash+`|global)`)
	earlier("model/network_client_model.go and model/provider_appearance_model.go: a provider's modes, keys and appearances",
		`\{pm_`+caseRedisId+`\}(hold|pms|rp|sk_[0-9]+)|\{pa_`+caseRedisId+`\}m`)
	earlier("ip_ratelimit.go and model/connect_control_limit.go: connections from an address",
		`\{connect_`+caseRedisHash+`\}(burst_[0-9]+|total_.+)|\{connect_control_limit_[^}]+\}`)
	earlier("model/connect_move_load.go and its budget: the exchange's load", `\{connect_load\}.*|\{connect_move\}.*`)
	earlier("model/subscription_payer_due_close.go: that a network asked in the last two minutes to have its overdue contracts closed, "+
		"by its id", `payer_due_contract_close_`+caseRedisId)
	// the platform's main has each of these and none of Sidecar
	earlier("router/idempotency_store.go: an answer, sealed, under a peppered digest of its caller and key until the key expires",
		`http_idempotency:\{`+caseRedisHash+`\}`)
	earlier("model/auth_verify_code_limit.go: the wrong codes of a sign-up, an address and a network, by id and hash",
		`auth_verify_code\.\{(code|network)_`+caseRedisId+`\}\.[a-z]+|auth_verify_code\.\{[a-z]+_`+caseRedisHash+`\}\.[a-z]+`)
	earlier("model/auth_code_domain_limit.go: the codes sent to a mail domain in a window, by half the domain's SHA-256",
		`\{acdom_[0-9a-f]{32}\}w[0-9]+_[0-9]+`)
	earlier("ip_ratelimit.go: the calls of an address, by its keyed hash, to the routes of one limit in a window",
		`\{ratelimit_[a-z_]+_`+caseRedisHash+`\}[a-z_]+_[0-9]+`)
	earlier("model/account_code.go: the codes that an account waits for to change its email address or remove its payout wallet, by "+
		"their digests, with the addresses, until the request ends", `\{account_code:[a-z_]+:`+caseRedisId+`\}request`)
	earlier("model/network_client_location_model.go: the list of every provider location, which each search begins with", `\{cl\}i`)
	earlier("oauth/code_replay.go and oauth/refresh_replay.go: the sealed answer of a code's or a refresh token's exchange, for a resend, "+
		"by a digest", `oauth_(code|refresh)_replay:\{`+caseRedisHash+`\}`)
	return families
}
