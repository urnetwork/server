//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && !(linux && sidecar_testhooks && sidecar_native_s5)

package sidecare2e

import "testing"

// The MAIL cases on Community run over the variant world, which only a Linux build with these tags has. A row that
// names the store without them is a wrong row, so it fails and does not skip.
func failUserMailStoreAbsent(t *testing.T) {
	t.Helper()
	t.Fatal("a MAIL case on the store needs a Linux build with tags=sidecar_testhooks,sidecar_native_s5")
}

// See the file's comment.
func runUserMail1Store(t *testing.T) { failUserMailStoreAbsent(t) }

// See the file's comment.
func runUserMail2Store(t *testing.T) { failUserMailStoreAbsent(t) }

// See the file's comment.
func runUserMail3Store(t *testing.T) { failUserMailStoreAbsent(t) }
