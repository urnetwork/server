package server

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A test binary never looks at the deployment's secrets home: only where
// WARP_SECRETS_HOME names.
func TestScopedVaultTestBinaryLooksOnlyWhereNamed(t *testing.T) {
	t.Setenv("WARP_SECRETS_HOME", "")
	if home, ok := SecretsHome(); ok {
		t.Fatalf("a test binary looks at %s", home)
	}
	dir := t.TempDir()
	t.Setenv("WARP_SECRETS_HOME", dir)
	if home, ok := SecretsHome(); !ok || home != dir {
		t.Fatalf("the secrets home is %q %t, want %q", home, ok, dir)
	}
}

// A scoped file the container has at its secrets home is read there, ahead of
// the vault's; a value pushed over the vault's file still stands in first.
func TestScopedVaultReadsTheSecretsHomeFirst(t *testing.T) {
	t.Setenv("WARP_ENV", "local")
	secrets := t.TempDir()
	vault := t.TempDir()
	t.Setenv("WARP_SECRETS_HOME", secrets)
	t.Setenv("WARP_VAULT_HOME", vault)
	if err := os.WriteFile(filepath.Join(secrets, "scoped-test.yml"), []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, "scoped-test.yml"), []byte("a: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := ScopedVault.RequireSimpleResource("scoped-test.yml").RequireInt("a"); a != 1 {
		t.Fatalf("read %d, want the secrets home's 1", a)
	}
	if a := Vault.RequireSimpleResource("scoped-test.yml").RequireInt("a"); a != 2 {
		t.Fatalf("the vault read %d, want its own 2", a)
	}

	pop := Vault.PushSimpleResource("scoped-test.yml", []byte("a: 3\n"))
	if a := ScopedVault.RequireSimpleResource("scoped-test.yml").RequireInt("a"); a != 3 {
		t.Fatalf("read %d, want the pushed 3", a)
	}
	pop()
	if a := ScopedVault.RequireSimpleResource("scoped-test.yml").RequireInt("a"); a != 1 {
		t.Fatalf("read %d after the pop, want the secrets home's 1", a)
	}
}

// A container without the file reads the vault's, as every service did before
// the split; a file in neither is not found.
func TestScopedVaultFallsBackToTheVault(t *testing.T) {
	t.Setenv("WARP_ENV", "local")
	vault := t.TempDir()
	t.Setenv("WARP_SECRETS_HOME", t.TempDir())
	t.Setenv("WARP_VAULT_HOME", vault)
	if err := os.WriteFile(filepath.Join(vault, "scoped-fallback-test.yml"), []byte("a: 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := ScopedVault.RequireSimpleResource("scoped-fallback-test.yml").RequireInt("a"); a != 4 {
		t.Fatalf("read %d, want the vault's 4", a)
	}
	if _, err := ScopedVault.SimpleResource("scoped-absent-test.yml"); !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("an absent file read %v, want not found", err)
	}
}

// Something at the secrets home that is no regular file is an error, never an
// absence that falls back to the vault; and a name is a file name.
func TestScopedVaultRefusesWhatItCannotRead(t *testing.T) {
	t.Setenv("WARP_ENV", "local")
	secrets := t.TempDir()
	t.Setenv("WARP_SECRETS_HOME", secrets)
	t.Setenv("WARP_VAULT_HOME", t.TempDir())
	if err := os.Mkdir(filepath.Join(secrets, "scoped-dir-test.yml"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ScopedVault.SimpleResource("scoped-dir-test.yml"); !errors.Is(err, ErrResourceUnavailable) {
		t.Fatalf("a directory read %v, want unavailable", err)
	}
	for _, name := range []string{"", "../scoped-test.yml", "a/scoped-test.yml", "/etc/passwd"} {
		if _, err := ScopedVault.SimpleResource(name); !errors.Is(err, ErrResourceUnavailable) {
			t.Fatalf("%q read %v, want unavailable", name, err)
		}
	}
}
