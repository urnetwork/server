//go:build sidecar_localstack && sidecar_pending && sidecar_testhooks

// The same local service as T2, under the T3 rule runner.
package sidecart3

import "testing"

// Use the local stack and its network clock for both service schedules.
func TestFs150TokensVisitorServiceOnT3(t *testing.T) {
	testEnv().Run(t, func(tb testing.TB) {
		report := RunRegisteredClause(tb, "FS-150", "visitor service", nil)
		if report.Fixed == nil || report.Twin == nil {
			tb.Fatal("missing the refusal schedule or its valid service twin")
		}
	})
}
