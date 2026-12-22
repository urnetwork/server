//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && !(linux && sidecar_testhooks && sidecar_native_s5)

// MAIL-7 runs stock `ur` devices and the phone's app, which only a Linux build with these tags has. A row or a run that
// names the case without them is wrong, so it fails and does not skip.

package sidecare2e

import "testing"

func failUserMail7Absent(t *testing.T) {
	t.Helper()
	t.Fatal("MAIL-7 needs a Linux build with tags=sidecar_testhooks,sidecar_native_s5")
}

func runUserMail7(t *testing.T) { failUserMail7Absent(t) }

func runUserMail7WrongPasswords(t *testing.T) { failUserMail7Absent(t) }

func runUserMail7LargeMailbox(t *testing.T) { failUserMail7Absent(t) }

func runUserMail7Lan(t *testing.T) { failUserMail7Absent(t) }
