//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

// The system's roots of the journeys' process. Go reads them once in a process, and a device's own TLS trusts them for
// the broker, a seller's machine, a website and a resolver. So the authorities of all that stand in one file, which is
// made once and read before the first case that needs one of them, whichever that is; a second file would come too late.

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

var userProcessRoots struct {
	stateLock sync.Mutex
	path      string
}

// Makes the file the system's roots for the test and what it starts, and has the process read it. A case then checks
// that its own authority is among what was read: something may have read the machine's own before.
func useUserProcessRoots(t testing.TB) string {
	t.Helper()
	userProcessRoots.stateLock.Lock()
	defer userProcessRoots.stateLock.Unlock()
	if userProcessRoots.path == "" {
		outside, err := worldOutsideAuthorityOnce()
		if err != nil {
			t.Fatal(err)
		}
		roots := slices.Concat(userPublicNetRootsOnce(t), userTeeRootsOnce(t), outside.rootPem)
		// kept past this test, for the process's one read
		dir, err := os.MkdirTemp("", "user-roots-")
		if err != nil {
			t.Fatal(err)
		}
		if closing := caseCloseRunning.Load(); closing != nil {
			closing.sharePath(dir, "the stand-ins' roots, which the process reads once and every later case of it trusts")
		}
		path := filepath.Join(dir, "roots.pem")
		if err := os.WriteFile(path, roots, 0o600); err != nil {
			t.Fatal(err)
		}
		userProcessRoots.path = path
	}
	t.Setenv("SSL_CERT_FILE", userProcessRoots.path)
	if _, err := x509.SystemCertPool(); err != nil {
		t.Fatal(err)
	}
	return userProcessRoots.path
}
