//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && !(linux && sidecar_testhooks && sidecar_native_s5)

// MAIL-5 to MAIL-8 run the devices' own apps and stock `ur`, which only a Linux build with these tags has. A row or a run
// that names a case without them is wrong, so it fails and does not skip.

package sidecare2e

import "testing"

// Fails a case that this build leaves out. See the file's comment.
func failUserMailAbsent(t *testing.T) {
	t.Helper()
	t.Fatal("this mail case needs a Linux build with tags=sidecar_testhooks,sidecar_native_s5")
}

// See the file's comment.
func runUserMail5(t *testing.T) { failUserMailAbsent(t) }

// See the file's comment.
func runUserMail6(t *testing.T) { failUserMailAbsent(t) }

// See the file's comment.
func runUserMail6Model(t *testing.T) { failUserMailAbsent(t) }

// See the file's comment.
func runUserMail7(t *testing.T) { failUserMailAbsent(t) }

// See the file's comment.
func runUserMail7WrongPasswords(t *testing.T) { failUserMailAbsent(t) }

// See the file's comment.
func runUserMail7LargeMailbox(t *testing.T) { failUserMailAbsent(t) }

// See the file's comment.
func runUserMail7Lan(t *testing.T) { failUserMailAbsent(t) }

// See the file's comment.
func runUserMail8(t *testing.T) { failUserMailAbsent(t) }
