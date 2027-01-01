//go:build !sidecar_pending

package api

// The routes for a signed-in caller that a binary with main's migrations alone does not serve yet: it links none of
// the sidecar's table groups (db_migrations_sidecar.go), so each of these answers 503 with Retry-After before it reads
// the credential, whoever calls and with every switch open. The sweeps over the api's routes hold it to exactly these
// (requireUnlinkedAnswer); a group that moves into the release takes its routes out of the list.
var unlinkedRoutes = map[string]bool{
	// the compute ledger's tables (MG-C1)
	"GET /compute/balance":         true,
	"GET /compute/charges":         true,
	"GET /compute/overruns":        true,
	"GET /compute/paygo":           true,
	"GET /compute/reserve":         true,
	"GET /compute/spend":           true,
	"GET /compute/statement":       true,
	"GET /compute/terms":           true,
	"GET /compute/tiers":           true,
	"POST /compute/checkout":       true,
	"POST /compute/credits/crypto": true,
	"POST /compute/credits/x402":   true,
	"POST /compute/overruns":       true,
	"POST /compute/paygo":          true,
	"POST /compute/promo/redeem":   true,
	"POST /compute/refund":         true,
	"POST /compute/request":        true,
	"POST /compute/reserve":        true,
	"POST /compute/terms":          true,
	// mail to and from the internet and its reports (MG5, MG9)
	"POST /abuse/mail-report": true,
	"POST /smtp/appeal":       true,
	"POST /smtp/dkim-keys":    true,
	"GET /smtp/reports":       true,
	"GET /smtp/status":        true,
	// a network's mail and its DNS (MG2, MG5, MG7)
	"DELETE /mail/direct-mx":         true,
	"POST /mail/burned":              true,
	"POST /mail/direct-mx":           true,
	"POST /mail/disable":             true,
	"POST /mail/enable":              true,
	"POST /mail/enable-again":        true,
	"GET /mail/records":              true,
	"POST /mail/records/check":       true,
	"POST /mail/records/repair":      true,
	"GET /mail/status":               true,
	"POST /network/dns/connect":      true,
	"POST /network/dns/dmarc-manage": true,
	// a sleeping device's wake and its push token (MG1, MG8)
	"POST /sidecar/hint":       true,
	"POST /sidecar/push-token": true,
	"POST /sidecar/wake":       true,
}
