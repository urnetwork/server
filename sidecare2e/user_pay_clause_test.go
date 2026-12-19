//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && !sidecar_testhooks

// Exercise the real unpublished-clause refusal on the ordinary host.
package sidecare2e

const userPayPublishedClause = false

func publishUserPaySearchTerms() func() {
	return func() {}
}
