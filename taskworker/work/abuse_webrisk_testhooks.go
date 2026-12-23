//go:build sidecar_testhooks

// Points this process's hourly Web Risk check at a test's stand-in for the API.

package work

import (
	"net/http"
)

// Starts the process's check anew, with no list and no cursor, its client reaching the API through transport alone,
// until restore starts it anew on its own. The key stays vault's and the switch and the roots stay abuse.yml's.
func Testing_UseAbuseWebRiskTransport(transport http.RoundTripper) (restore func()) {
	install := func(deps *abuseWebRiskDeps) {
		abuseWebRiskProcess.stateLock.Lock()
		defer abuseWebRiskProcess.stateLock.Unlock()
		abuseWebRiskProcess.scan = newAbuseWebRiskScan(DefaultAbuseWebRiskSettings(), deps)
	}
	deps := defaultAbuseWebRiskDeps()
	deps.transport = transport
	install(deps)
	return func() {
		install(defaultAbuseWebRiskDeps())
	}
}
