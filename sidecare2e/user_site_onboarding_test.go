//go:build sidecar_e2e && sidecar_pending && !windows

package sidecare2e

import (
	"os"
	"path/filepath"
	"testing"
)

// What SITE's cases, and the others that take files of the run's, read and write them with.

// A path the run gives the case by name; a run without it is skipped, naming it.
func site1Input(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Skipf("requires an explicit %s fixture path", name)
	}
	if !filepath.IsAbs(value) {
		t.Fatalf("%s must be an absolute path", name)
	}
	if _, err := os.Stat(value); err != nil {
		t.Fatal(err)
	}
	return value
}

// Holds the case to loopback.
func site1Private(t *testing.T) {
	t.Helper()
	requireLoopbackOnly(t, "SITE-1")
}

// A file's bytes.
func site1Read(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return contents
}

// Writes a file, with its folder.
func site1Write(t *testing.T, path string, contents []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
}
