package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026/platformauth"
)

// The ceremony writes each key create-only, mode 0600 in a 0700 folder,
// prints and records only public lines, and never replaces a key; the spare
// goes only to its lock, never to a file in the clear or the output.
func TestCeremonyWritesKeysAndPrintsOnlyPublicLines(t *testing.T) {
	dir := t.TempDir()
	publicFile := filepath.Join(dir, "public", "public-keys.txt")
	var lockedContents []byte
	dependencies := commandDependencies{
		publicFile: publicFile,
		lock: func(contents []byte, path string) error {
			lockedContents = bytes.Clone(contents)
			// a stand-in for age: what it writes is not the contents
			return os.WriteFile(path, []byte("-----BEGIN AGE ENCRYPTED FILE-----\nstand-in\n"), 0o644)
		},
	}
	rootPath := filepath.Join(dir, "vault", "platform-auth", "platform_auth_root.yml")
	sparePath := filepath.Join(dir, "vault", "platform-auth", "platform_auth_spare.age")
	wrapPath := filepath.Join(dir, "vault", "main", "platform_auth.yml")
	output := &bytes.Buffer{}
	for _, args := range [][]string{
		{"generate-root", "--file=" + rootPath},
		{"generate-spare", "--file=" + sparePath},
		{"generate-wrap-secret", "--file=" + wrapPath},
	} {
		if err := runCommand(context.Background(), args, output, dependencies); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	for _, path := range []string{rootPath, sparePath, wrapPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %o", path, info.Mode().Perm())
		}
		dirInfo, _ := os.Stat(filepath.Dir(path))
		if dirInfo.Mode().Perm() != 0o700 {
			t.Errorf("%s folder mode %o", path, dirInfo.Mode().Perm())
		}
	}
	root, _, err := platformauth.LoadRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	seedHex := hex.EncodeToString(root.Bytes())
	publicLines, err := os.ReadFile(publicFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{output.String(), string(publicLines)} {
		if strings.Contains(text, seedHex) {
			t.Fatal("a seed was printed")
		}
	}
	if !strings.Contains(string(publicLines), "platform-auth-root ml-dsa-87 ") || !strings.Contains(string(publicLines), "platform-auth-spare ml-dsa-87 ") || strings.Count(string(publicLines), "\n") != 2 {
		t.Fatalf("public lines %q", publicLines)
	}
	spareFile, _ := os.ReadFile(sparePath)
	if bytes.Contains(spareFile, []byte("seed_hex")) || !bytes.Contains(lockedContents, []byte("seed_hex")) {
		t.Fatal("the spare was not locked, or reached the file in the clear")
	}
	wrapFile, _ := os.ReadFile(wrapPath)
	if strings.Contains(output.String(), strings.TrimSpace(strings.SplitN(string(wrapFile), "server_key_wrap_secret_hex:", 2)[1])) {
		t.Fatal("the wrapping secret was printed")
	}
	// never replaced
	for _, args := range [][]string{
		{"generate-root", "--file=" + rootPath},
		{"generate-spare", "--file=" + sparePath},
		{"generate-wrap-secret", "--file=" + wrapPath},
	} {
		if err := runCommand(context.Background(), args, &bytes.Buffer{}, dependencies); err == nil {
			t.Fatalf("%v replaced a key", args)
		}
	}
}
