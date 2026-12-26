package server

// The vault's tls names, which TransportTls answers a server name without a
// pair from (tls.go), and when it reads them again. Every name and certificate
// is synthetic.

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// A name's directory is seen in every place ResourcePaths looks for a file in
// it, and a version directory of another resource adds none.
func TestResourceDirectoryNamesAreFromEveryPlaceOfALookup(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	places := []string{
		"tls",
		filepath.Join("tls", "1.0.0"),
		filepath.Join("1.0.0", "tls"),
		filepath.Join("local", "tls", "1.0.0", "2.0.0"),
		filepath.Join("local", "1.0.0", "tls", "2.0.0"),
		filepath.Join("all", "tls"),
	}
	names := []string{}
	for i, place := range places {
		name := string(rune('a'+i)) + ".example"
		names = append(names, name)
		directory := filepath.Join(vaultRoot, place, name)
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, name+".crt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Vault.ResourcePaths(filepath.Join("tls", name, name+".crt")); err != nil {
			t.Fatalf("%s is no place of a lookup: %v", place, err)
		}
	}
	for _, otherDirectory := range []string{
		filepath.Join("other", "1.0.0", "g.example"),
		filepath.Join("env2", "tls", "h.example"),
	} {
		if err := os.MkdirAll(filepath.Join(vaultRoot, otherDirectory), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	directoryNames := Vault.resourceDirectoryNames("tls")
	// the version directories themselves, which hold no file of their name
	delete(directoryNames, "1.0.0")
	delete(directoryNames, "2.0.0")
	connect.AssertEqual(t, slices.Sorted(maps.Keys(directoryNames)), names)
	connect.AssertEqual(t, len(Vault.resourceDirectoryNames("absent")), 0)
}

// A pair that arrives, or is completed, after its name was asked for serves
// once the vault's names may be read again, and until then the vault is not
// read for the name.
func TestTransportTlsServesAPairThatArrivesLater(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	incompleteHostName := "incomplete.example"
	incompletePair := newTestTlsPair(t, incompleteHostName)
	incompleteDirectory := filepath.Join(vaultRoot, "tls", incompleteHostName)
	writeTestTlsPairLocation(t, incompleteDirectory, incompleteHostName, incompletePair, true, false)

	transportTls := NewTransportTls(
		map[string]bool{"**.example": true, incompleteHostName: true},
		DefaultTransportTlsSettings(),
	)
	now := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	transportTls.now = func() time.Time {
		return now
	}
	hostName := "name.wildcard.example"
	requireMissing := func() {
		t.Helper()
		for _, missingHostName := range []string{hostName, incompleteHostName} {
			if _, err := transportTls.GetTlsConfig(missingHostName); err == nil {
				t.Fatalf("%s has a certificate", missingHostName)
			}
		}
	}
	requireMissing()

	resourceName := "star.wildcard.example"
	wildcardPair := newTestTlsPair(t, "*.wildcard.example")
	writeTestTlsPairLocation(t, filepath.Join(vaultRoot, "tls", resourceName), resourceName, wildcardPair, true, true)
	writeTestTlsPairLocation(t, incompleteDirectory, incompleteHostName, incompletePair, false, true)
	now = now.Add(tlsResourceNamesMinReadInterval - 1)
	requireMissing()

	now = now.Add(1)
	requireTestTlsLeaf(t, transportTls, hostName, wildcardPair.certificateDerBytes)
	requireTestTlsLeaf(t, transportTls, incompleteHostName, incompletePair.certificateDerBytes)
}

// A name whose certificate is in use, and any further name of a wildcard in
// use, is served without the vault: neither its files nor its resolver.
func TestTransportTlsServesCertificatesInUseWithoutTheVault(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	ownPair := newTestTlsPair(t, "own.wildcard.example")
	wildcardPair := newTestTlsPair(t, "*.wildcard.example")
	writeTestTlsPairLocation(t, filepath.Join(vaultRoot, "tls", "own.wildcard.example"), "own.wildcard.example", ownPair, true, true)
	writeTestTlsPairLocation(t, filepath.Join(vaultRoot, "tls", "star.wildcard.example"), "star.wildcard.example", wildcardPair, true, true)
	transportTls := NewTransportTls(
		map[string]bool{"**.example": true},
		DefaultTransportTlsSettings(),
	)
	now := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	transportTls.now = func() time.Time {
		return now
	}
	requireTestTlsLeaf(t, transportTls, "own.wildcard.example", ownPair.certificateDerBytes)
	requireTestTlsLeaf(t, transportTls, "name.wildcard.example", wildcardPair.certificateDerBytes)

	func() {
		// any use of the vault's resolver panics
		vault := Vault
		Vault = nil
		defer func() {
			Vault = vault
		}()
		requireTestTlsLeaf(t, transportTls, "own.wildcard.example", ownPair.certificateDerBytes)
		requireTestTlsLeaf(t, transportTls, "name.wildcard.example", wildcardPair.certificateDerBytes)
		requireTestTlsLeaf(t, transportTls, "other.wildcard.example", wildcardPair.certificateDerBytes)
	}()

	// a read of an empty vault, which a name without a pair causes, takes
	// nothing away
	if err := os.RemoveAll(filepath.Join(vaultRoot, "tls")); err != nil {
		t.Fatal(err)
	}
	now = now.Add(tlsResourceNamesMinReadInterval)
	if _, err := transportTls.GetTlsConfig("name.none.example"); err == nil {
		t.Fatal("a name without a pair has a certificate")
	}
	requireTestTlsLeaf(t, transportTls, "own.wildcard.example", ownPair.certificateDerBytes)
	requireTestTlsLeaf(t, transportTls, "other.wildcard.example", wildcardPair.certificateDerBytes)
}
