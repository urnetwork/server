//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !sidecar_native_s5

package sidecare2e

import (
	"context"
	"testing"
)

// The store variant runs on the helpers of the MAIL cases' store, which only a build with sidecar_native_s5 has. A row that names the
// variant without the tag is a wrong row, so it fails and does not skip.
func (self *maildnsPrivate) openStore(t testing.TB) context.Context {
	t.Helper()
	t.Fatal("MAILDNS-18 on store needs tags=sidecar_native_s5")
	return nil
}
