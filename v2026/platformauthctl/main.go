// Command platformauthctl makes the keys of the platform's post-quantum
// server authentication (G2; connect PLATFORM-AUTH.md, server platformauth)
// and issues the day's keys by hand: the fronts' server keys and the
// key-history and extender directory signers (G6, G8), which the same root
// certifies, so they need no key of their own here. The owner runs it against
// their vault checkout; nothing here deploys or publishes.
//
// It never prints a private key or a secret. generate-root, generate-spare and
// generate-wrap-secret write new files only: create-only (O_EXCL), mode 0600,
// in folders made 0700, so no run replaces a key. The spare is locked with age
// and a passphrase the owner types (age -a -p), as the release spares are, so
// its seed reaches only age's input. Every command prints only public lines:
// the kind, the key id and the public key, which the apps pin (connect
// platform_auth_roots.go). They are also appended to
// ~/.urnetwork-platform-auth/public-keys.txt.
//
//	platformauthctl generate-root        --file=<vault>/platform-auth/platform_auth_root.yml
//	platformauthctl generate-spare       --file=<vault>/platform-auth/platform_auth_spare.age
//	platformauthctl generate-wrap-secret --file=<vault>/main/platform_auth.yml
//	platformauthctl public               --file=<root file>
//	platformauthctl issue                --root=<root file> [--manual]
package main

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026/platformauth"
)

func main() {
	dependencies := commandDependencies{
		publicFile: defaultPublicFile(),
		lock:       ageLock,
	}
	if err := runCommand(context.Background(), os.Args[1:], os.Stdout, dependencies); err != nil {
		fmt.Fprintln(os.Stderr, "platformauthctl:", err)
		os.Exit(1)
	}
}

// What a command uses besides its flags, which tests replace.
type commandDependencies struct {
	// where public lines are appended; "" appends none
	publicFile string
	// locks contents into path with the owner's passphrase
	lock func(contents []byte, path string) error
}

const usage = "usage: platformauthctl {generate-root|generate-spare|generate-wrap-secret|public|issue} [flags]"

const rootFileHeader = "# The post-quantum root of the platform's servers (connect PLATFORM-AUTH.md,\n" +
	"# server platformauth). Secret. Delivered only to the issuer's host.\n"

const wrapSecretFileHeader = "# The secret that seals the fronts' post-quantum server keys in the\n" +
	"# database (server platformauth). Secret.\n"

func runCommand(ctx context.Context, args []string, output io.Writer, dependencies commandDependencies) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	command := args[0]
	flags := flag.NewFlagSet("platformauthctl "+command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	file := flags.String("file", "", "the file to write or read")
	root := flags.String("root", platformauth.DefaultRootFile, "the root file")
	manual := flags.Bool("manual", false, "issue now, outside the daily schedule")
	if err := flags.Parse(args[1:]); err != nil {
		return fmt.Errorf("%s: %w", command, err)
	}
	switch command {
	case "generate-root":
		return generateRoot(*file, "root", output, dependencies)
	case "generate-spare":
		return generateSpare(*file, output, dependencies)
	case "generate-wrap-secret":
		return generateWrapSecret(*file, output)
	case "public":
		loaded, _, err := platformauth.LoadRoot(*file)
		if err != nil {
			return err
		}
		return printPublic(loaded, "root", output, "")
	case "issue":
		return platformauth.RunIssue(ctx, *root, *manual)
	default:
		return errors.New(usage)
	}
}

// Writes contents to a new file, mode 0600, in a folder made 0700; an
// existing file is never replaced.
func writeNewFile(path string, contents []byte) error {
	if path == "" {
		return errors.New("--file is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(contents); err != nil {
		file.Close()
		os.Remove(path)
		return err
	}
	return file.Close()
}

// A new ML-DSA-87 key from the system's randomness.
func newKey() (*mldsa.PrivateKey, error) {
	seed := make([]byte, mldsa.PrivateKeySize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	return mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
}

// The new root, written to file; prints its public line.
func generateRoot(path string, role string, output io.Writer, dependencies commandDependencies) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s exists; a root is never replaced", path)
	}
	key, err := newKey()
	if err != nil {
		return err
	}
	contents, err := platformauth.EncodeRootFile(key, rootFileHeader)
	if err != nil {
		return err
	}
	if err := writeNewFile(path, contents); err != nil {
		return err
	}
	return printPublic(key, role, output, dependencies.publicFile)
}

// The new spare, locked with the owner's passphrase into file; prints its
// public line.
func generateSpare(path string, output io.Writer, dependencies commandDependencies) error {
	if path == "" {
		return errors.New("--file is required")
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s exists; a spare is never replaced", path)
	}
	key, err := newKey()
	if err != nil {
		return err
	}
	contents, err := platformauth.EncodeRootFile(key, rootFileHeader)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := dependencies.lock(contents, path); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return printPublic(key, "spare", output, dependencies.publicFile)
}

// Locks contents with age and a passphrase the owner types into a new file:
// the contents go to age's input only.
func ageLock(contents []byte, path string) error {
	if _, err := exec.LookPath("age"); err != nil {
		return errors.New("age is not installed (brew install age)")
	}
	command := exec.Command("age", "-a", "-p", "-o", path)
	command.Stdin = &readerOnly{contents: contents}
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	return command.Run()
}

// An io.Reader over bytes, nothing else, so exec hands it to the child
// through a pipe.
type readerOnly struct {
	contents []byte
	offset   int
}

func (self *readerOnly) Read(p []byte) (int, error) {
	if len(self.contents) <= self.offset {
		return 0, io.EOF
	}
	n := copy(p, self.contents[self.offset:])
	self.offset += n
	return n, nil
}

// The new wrapping secret, written to file; prints nothing of it.
func generateWrapSecret(path string, output io.Writer) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s exists; the wrapping secret is never replaced here", path)
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	contents, err := platformauth.EncodeWrapSecretFile(secret, wrapSecretFileHeader)
	if err != nil {
		return err
	}
	if err := writeNewFile(path, contents); err != nil {
		return err
	}
	fmt.Fprintf(output, "wrote a new wrapping secret to %s\n", path)
	return nil
}

// Prints a key's public line, and appends it to publicFile: the role, the
// kind, the key id and the public key, standard base64.
func printPublic(key *mldsa.PrivateKey, role string, output io.Writer, publicFile string) error {
	keyId, err := protocol.PlatformKeyId(protocol.PlatformKeyKindMlDsa87, key.PublicKey().Bytes())
	if err != nil {
		return err
	}
	line := fmt.Sprintf(
		"platform-auth-%s %s %s %s\n",
		role,
		protocol.PlatformKeyKindName(protocol.PlatformKeyKindMlDsa87),
		hex.EncodeToString(keyId[:]),
		base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()),
	)
	if _, err := io.WriteString(output, line); err != nil {
		return err
	}
	if publicFile == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(publicFile), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(publicFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = file.WriteString(line)
	return err
}

// ~/.urnetwork-platform-auth/public-keys.txt
func defaultPublicFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".urnetwork-platform-auth", "public-keys.txt")
}
