// The monitor's credential for the verification evidence indexes (GET
// /verify/proofs, GET /verify/stats). Their rows name providers, so the api
// serves them only to the operator's monitor, with the operator secret of the
// prober routes, and to admitted validators (owner decision, 2026-12-12:
// "Sign-in only"). The secret is read from the vault beside the settings and
// sent only to the two enrolled api origins.
package monitor

import (
	"context"
	"net/url"
	"strings"

	"github.com/urnetwork/server/v2026"
)

// The header the api reads the operator secret from (the prober routes').
const subnetEvidenceSecretHeader = "X-UR-Operator-Secret"

// The operator secret from the vault, empty when the vault has none or the
// file cannot be read.
func loadSubnetEvidenceSecret() string {
	resource, err := server.Vault.SimpleResource("provider_egress.yml")
	if err != nil {
		return ""
	}
	values := resource.String("ingest_secret")
	if len(values) != 1 {
		return ""
	}
	return strings.TrimSpace(values[0])
}

// Attaches the evidence secret to present settings. Absent settings stay
// absent, so an unenrolled monitor reads no secret.
func subnetCorrectnessSettingsWithEvidenceSecret(settings *SubnetCorrectnessSettings, loadSecret func() string) *SubnetCorrectnessSettings {
	if settings == nil {
		return nil
	}
	settings.EvidenceSecret = loadSecret()
	return settings
}

// Attaches the evidence secret to present replay settings, for the anchored
// attempt payloads the api answers only to the operator's monitor and admitted
// validators once its reads close (owner decision 51, 2026-12-12). Absent
// settings stay absent.
func subnetReplaySettingsWithEvidenceSecret(settings *SubnetReplaySettings, loadSecret func() string) *SubnetReplaySettings {
	if settings == nil {
		return nil
	}
	settings.EvidenceSecret = loadSecret()
	return settings
}

// Reads one verification evidence index at an enrolled origin with the
// operator secret. Without a secret nothing is sent, and the read is unknown
// with its own reason; a refusal of the secret has another.
func readSubnetEvidenceApi(ctx context.Context, run *subnetRun, origin, path string, query url.Values, limit int64) ([]byte, string, error) {
	if run.settings.EvidenceSecret == "" {
		return nil, "", subnetReadFailure("evidence-credential-missing", nil)
	}
	return readSubnetApiWithSecret(ctx, run, origin, path, query, limit, run.settings.EvidenceSecret)
}
