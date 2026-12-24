// Command echctl keeps the edge's encrypted client hello (ECH) key file,
// the vault's ech/ech.yml (nginx/ech.go, connect/ECH.md), and prints what
// the owner publishes from it: the DNS HTTPS records and the list built into
// the apps. It also probes an edge address with ECH, the test client of a
// rollout. The owner runs it against their vault checkout; nothing here
// deploys, publishes or changes DNS.
//
// It never prints a private key: generate writes the new key to the file
// only, certificate copies a public name's key beside it, and every other
// command prints the configs, the public half.
//
// A new key is of the hybrid kem MLKEM768-X25519 (0x647a), so a recorded
// hello keeps its inner name hidden after X25519 falls (connect ech.go);
// --kem=x25519 makes an X25519 key, the way back. A change of kem is a
// rotation like any other.
//
// A file or pair that is not there yet is created create-only (O_EXCL), mode
// 0600, in a folder made 0700, so no run replaces what another wrote; an
// edit of an existing file goes through a private temporary file and a
// rename. check loads the vault's file and certificates exactly as a front
// starts from them, since a front that can't use them fails connect's start.
//
// The same commands keep the ECH enclave set, the vault's ech/enclave.yml, for
// ECH split mode on enclave endpoints (nginx/ech_split.go; sidecar
// DESIGN-MCP.md §51.10): --file=<vault>/main/ech/enclave.yml
// --public-name=mcp.bringyour.com. Its list offers the hybrid first and
// X25519 second (Q-AG-21): generate one key of each kem, then publish
// --newest --each-kem advertises the newest key of each. A key generated
// into enclave.yml takes a config id the edge's ech.yml beside it doesn't
// use, so a hello's config id names one set. check checks both files.
//
//	echctl generate    --file=<ech.yml> --public-name=<name> [--maximum-name-length=32] [--kem=mlkem768x25519|x25519]
//	echctl certificate --file=<ech.yml> --public-name=<name> --from=<dir>
//	echctl publish     --file=<ech.yml> (--config-id=<id> | --newest [--each-kem])
//	echctl retire      --file=<ech.yml> (--config-id=<id> | --older | --all)
//	echctl status      --file=<ech.yml>
//	echctl check       --vault=<vault home> --env=<env>
//	echctl records     --file=<ech.yml> --host=<name> [--host=<name> ...] [--ttl=300]
//	echctl bundle      --file=<ech.yml> --space-host=<host>
//	echctl probe       --address=<ip:port> --server-name=<name> (--file=<ech.yml> [--config-id=<id> | --newest] | --config-list=<base64>) [--quic]
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/nginx"
)

func main() {
	dependencies := commandDependencies{
		now:   time.Now,
		roots: connect.PinnedCertPool,
	}
	if err := runCommand(context.Background(), os.Args[1:], os.Stdout, dependencies); err != nil {
		fmt.Fprintln(os.Stderr, "echctl:", err)
		os.Exit(1)
	}
}

// What one command reads besides its flags, which tests replace.
type commandDependencies struct {
	// the clock a new key is stamped with
	now func() time.Time
	// the roots a probe verifies the edge with: connect's pinned roots, as
	// the apps verify it
	roots func() (*x509.CertPool, error)
}

const usage = "usage: echctl {generate|certificate|publish|retire|status|check|records|bundle|probe} [flags]"

// The kems generate makes keys of, by their --kem names: the hybrid, the
// kem of the edge's keys, and X25519, the way back (connect
// GenerateEchKeyWithKem).
var kemNameKemIds = map[string]uint16{
	"mlkem768x25519": connect.EchKemMlkem768X25519,
	"x25519":         connect.EchKemX25519HkdfSha256,
}

// The --kem name of kemId, or its number for a kem generate doesn't make.
func kemName(kemId uint16) string {
	for name, id := range kemNameKemIds {
		if id == kemId {
			return name
		}
	}
	return fmt.Sprintf("%#04x", kemId)
}

// The comment the key file starts with.
const keyFileHeader = "# The edge's ECH keys (server nginx/ech.go, connect/ECH.md). Secret.\n" +
	"# Keep it with echctl; each public name's certificate sits beside it as\n" +
	"# <name>.pem and <name>.key.\n"

// Runs one command.
func runCommand(ctx context.Context, args []string, output io.Writer, dependencies commandDependencies) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	command := args[0]
	flags := flag.NewFlagSet("echctl "+command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	file := flags.String("file", "", "the vault's ech/ech.yml")
	publicName := flags.String("public-name", "", "the outer name a censor sees")
	maximumNameLength := flags.Uint("maximum-name-length", 32, "the inner names are padded to at least this many bytes")
	kem := flags.String("kem", "mlkem768x25519", "the new key's kem: mlkem768x25519, the hybrid, or x25519, the way back")
	configId := flags.Int("config-id", -1, "a key's config id")
	var hosts multiFlag
	flags.Var(&hosts, "host", "a name the records publish the configs for (repeatable)")
	ttl := flags.Uint("ttl", 300, "the records' ttl, in seconds")
	spaceHost := flags.String("space-host", "", "the network space host the apps key the bundled list by")
	address := flags.String("address", "", "the edge address to probe, ip:port")
	serverName := flags.String("server-name", "", "the edge name the probe asks for inside")
	encodedConfigList := flags.String("config-list", "", "the config list to probe with, standard base64")
	probeQuic := flags.Bool("quic", false, "probe over quic instead of tcp")
	newest := flags.Bool("newest", false, "publish the key created last, in place of --config-id")
	eachKem := flags.Bool("each-kem", false, "with --newest: publish the key created last of each kem, the enclave set's hybrid and x25519 pair")
	older := flags.Bool("older", false, "retire every key accepted only that was created before the advertised one, in place of --config-id")
	all := flags.Bool("all", false, "retire every key, the advertised one included, keeping the public names: the rollback")
	from := flags.String("from", "", "a folder holding <name>.pem and .key, or a tls tree of <version>/<name>/<name>.pem and .key")
	vault := flags.String("vault", "", "the vault home, the checkout's root")
	env := flags.String("env", "", "the env whose front is checked, such as main")
	if err := flags.Parse(args[1:]); err != nil {
		return fmt.Errorf("%s: %w", command, err)
	}

	switch command {
	case "generate":
		kemId, ok := kemNameKemIds[*kem]
		if !ok {
			return fmt.Errorf("generate: --kem %q is not mlkem768x25519 or x25519", *kem)
		}
		return generateKey(*file, *publicName, *maximumNameLength, kemId, output, dependencies.now)
	case "certificate":
		return importCertificate(*file, *publicName, *from, output, dependencies.now)
	case "check":
		return checkVault(*vault, *env, output, dependencies.now)
	case "publish":
		return editKeyFile(*file, func(file *nginx.EchKeyFile, contents *nginx.EchKeyFileContents) error {
			var index int
			var err error
			switch {
			case *newest && *configId != -1:
				return errors.New("publish: --newest or --config-id, not both")
			case *eachKem && !*newest:
				return errors.New("publish: --each-kem goes with --newest")
			case *eachKem:
				indexes, err := newestKeyIndexEachKem(contents)
				if err != nil {
					return err
				}
				for i := range file.Keys {
					file.Keys[i].Retry = slices.Contains(indexes, i)
				}
				for _, i := range indexes {
					fmt.Fprintf(output, "key %d, kem %s, is advertised\n", contents.Keys[i].Config.ConfigId, kemName(contents.Keys[i].Config.KemId))
				}
				fmt.Fprintf(output, "every other key is accepted only; the list offers the hybrid first\n")
				return nil
			case *newest:
				index, err = newestKeyIndex(contents)
			default:
				index, err = keyIndex(contents, *configId)
			}
			if err != nil {
				return err
			}
			for i := range file.Keys {
				file.Keys[i].Retry = i == index
			}
			fmt.Fprintf(output, "key %d is the advertised key; every other key is accepted only\n", contents.Keys[index].Config.ConfigId)
			return nil
		})
	case "retire":
		return editKeyFile(*file, func(file *nginx.EchKeyFile, contents *nginx.EchKeyFileContents) error {
			if (*older && *all) || ((*older || *all) && *configId != -1) {
				return errors.New("retire: one of --config-id, --older and --all")
			}
			if *older {
				return retireOlderKeys(file, contents, output)
			}
			if *all {
				// the rollback: the public names and their certificates stay,
				// so a client still holding a config is told, authenticated,
				// that the edge has no ECH
				file.Keys = []nginx.EchKeyFileKey{}
				fmt.Fprintf(output, "every key removed; the public names stay, so fronts tell clients they have no ECH\n")
				return nil
			}
			index, err := keyIndex(contents, *configId)
			if err != nil {
				return err
			}
			if file.Keys[index].Retry {
				return fmt.Errorf("key %d is advertised: publish another key first", *configId)
			}
			file.Keys = slices.Delete(file.Keys, index, index+1)
			fmt.Fprintf(output, "key %d removed\n", *configId)
			return nil
		})
	case "status":
		contents, _, err := readKeyFile(*file)
		if err != nil {
			return err
		}
		return printStatus(contents, output)
	case "records":
		contents, _, err := readKeyFile(*file)
		if err != nil {
			return err
		}
		return printRecords(contents, hosts, *ttl, output)
	case "bundle":
		contents, _, err := readKeyFile(*file)
		if err != nil {
			return err
		}
		if *spaceHost == "" {
			return errors.New("bundle: --space-host is required")
		}
		encoded, err := advertisedConfigList(contents)
		if err != nil {
			return err
		}
		fmt.Fprintf(output, "// sdk/ech.go bundledEchConfigLists\n%q: %q,\n", *spaceHost, encoded)
		return nil
	case "probe":
		configList, err := probeConfigList(*file, *encodedConfigList, *configId, *newest)
		if err != nil {
			return err
		}
		roots, err := dependencies.roots()
		if err != nil {
			return err
		}
		return probe(ctx, *address, *serverName, configList, *probeQuic, roots, output)
	default:
		return fmt.Errorf("unknown command %q; %s", command, usage)
	}
}

// A repeatable string flag.
type multiFlag []string

func (self *multiFlag) String() string {
	return strings.Join(*self, ",")
}

func (self *multiFlag) Set(value string) error {
	*self = append(*self, value)
	return nil
}

// The checked contents of the key file at path and its raw form.
func readKeyFile(path string) (*nginx.EchKeyFileContents, *nginx.EchKeyFile, error) {
	if path == "" {
		return nil, nil, errors.New("--file is required")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: unreadable", path)
	}
	contents, err := nginx.ParseEchKeyFile(raw)
	if err != nil {
		return nil, nil, err
	}
	var file nginx.EchKeyFile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		return nil, nil, fmt.Errorf("%s: not the expected fields", path)
	}
	return contents, &file, nil
}

// The bytes of file, after checking that they parse as the front parses
// them.
func renderKeyFile(file *nginx.EchKeyFile) ([]byte, error) {
	body, err := yaml.Marshal(file)
	if err != nil {
		return nil, err
	}
	raw := append([]byte(keyFileHeader), body...)
	if _, err := nginx.ParseEchKeyFile(raw); err != nil {
		return nil, fmt.Errorf("the edited file would not load: %w", err)
	}
	return raw, nil
}

// Writes file over the existing one at path through a private temporary
// file and a rename.
func writeKeyFile(path string, file *nginx.EchKeyFile) error {
	raw, err := renderKeyFile(file)
	if err != nil {
		return err
	}
	return replacePrivateFile(path, raw)
}

// Writes raw over the file at path through a private temporary file beside
// it and a rename, so a reader sees the old bytes or the new, never part.
func replacePrivateFile(path string, raw []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(raw); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}

// Creates the file at path with raw, create-only (O_EXCL) and mode 0600, in
// a folder made 0700 when it is missing. A file already there, written by
// another run, is never replaced: the create fails instead. A failed write
// removes what it created.
func createPrivateFile(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	created, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s exists, and a new file is never written over one", path)
		}
		return err
	}
	if _, err := created.Write(raw); err != nil {
		created.Close()
		os.Remove(path)
		return err
	}
	if err := created.Sync(); err != nil {
		created.Close()
		os.Remove(path)
		return err
	}
	if err := created.Close(); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// Reads the key file, applies edit and writes it back.
func editKeyFile(path string, edit func(file *nginx.EchKeyFile, contents *nginx.EchKeyFileContents) error) error {
	contents, file, err := readKeyFile(path)
	if err != nil {
		return err
	}
	if err := edit(file, contents); err != nil {
		return err
	}
	return writeKeyFile(path, file)
}

// The index of the key created last, which a rotation publishes. Two keys
// created in the same second are refused: say which with --config-id.
func newestKeyIndex(contents *nginx.EchKeyFileContents) (int, error) {
	index := -1
	tied := false
	for i, key := range contents.Keys {
		switch {
		case index < 0 || key.Created.After(contents.Keys[index].Created):
			index = i
			tied = false
		case key.Created.Equal(contents.Keys[index].Created):
			tied = true
		}
	}
	if index < 0 {
		return 0, errors.New("the file has no keys")
	}
	if tied {
		return 0, errors.New("two keys were created last, at the same time: give --config-id")
	}
	return index, nil
}

// The index of the key created last of each kem, the hybrid's first: the
// enclave set's advertised pair. The hybrid must be among them.
func newestKeyIndexEachKem(contents *nginx.EchKeyFileContents) ([]int, error) {
	indexes := []int{}
	for _, kemId := range []uint16{connect.EchKemMlkem768X25519, connect.EchKemX25519HkdfSha256} {
		index := -1
		for i, key := range contents.Keys {
			if key.Config.KemId != kemId {
				continue
			}
			if index < 0 || key.Created.After(contents.Keys[index].Created) {
				index = i
			} else if key.Created.Equal(contents.Keys[index].Created) {
				return nil, fmt.Errorf("two %s keys were created last, at the same time", kemName(kemId))
			}
		}
		if 0 <= index {
			indexes = append(indexes, index)
		}
	}
	if len(indexes) == 0 || contents.Keys[indexes[0]].Config.KemId != connect.EchKemMlkem768X25519 {
		return nil, errors.New("the file has no hybrid key: generate one first")
	}
	return indexes, nil
}

// Removes every key accepted only that was created before the advertised
// one: the end of a rotation's overlap, once every client has had the new
// list for a week. A key created after it, the next rotation's, stays.
func retireOlderKeys(file *nginx.EchKeyFile, contents *nginx.EchKeyFileContents, output io.Writer) error {
	advertised := -1
	for i, key := range contents.Keys {
		if key.Retry {
			if 0 <= advertised {
				return errors.New("retire: more than one key is advertised")
			}
			advertised = i
		}
	}
	if advertised < 0 {
		return errors.New("retire: no key is advertised: publish one first")
	}
	keptKeys := []nginx.EchKeyFileKey{}
	removedIds := []string{}
	for i, key := range contents.Keys {
		if !key.Retry && key.Created.Before(contents.Keys[advertised].Created) {
			removedIds = append(removedIds, fmt.Sprintf("%d", key.Config.ConfigId))
			continue
		}
		keptKeys = append(keptKeys, file.Keys[i])
	}
	if len(removedIds) == 0 {
		return errors.New("retire: no key accepted only is older than the advertised one")
	}
	file.Keys = keptKeys
	fmt.Fprintf(output, "keys %s removed\n", strings.Join(removedIds, ", "))
	return nil
}

// The index of the key with configId, which file and contents list alike.
func keyIndex(contents *nginx.EchKeyFileContents, configId int) (int, error) {
	if configId < 0 || 255 < configId {
		return 0, errors.New("--config-id is required, 0 to 255")
	}
	for i, key := range contents.Keys {
		if int(key.Config.ConfigId) == configId {
			return i, nil
		}
	}
	return 0, fmt.Errorf("no key has config id %d", configId)
}

// Adds a new key of kemId for publicName, accepted only, to the file at
// path. A file that is not there yet is created create-only
// (createPrivateFile), so a first run never replaces a key file. The new key
// is advertised only once it is published, after a deploy has every block
// accepting it.
func generateKey(path string, publicName string, maximumNameLength uint, kemId uint16, output io.Writer, now func() time.Time) error {
	if path == "" {
		return errors.New("generate: --file is required")
	}
	publicName = strings.ToLower(publicName)
	if !connect.EchPublicNameValid(publicName) {
		return errors.New("generate: --public-name must be a dotted dns name")
	}
	if 255 < maximumNameLength {
		return errors.New("generate: --maximum-name-length is at most 255")
	}
	file := &nginx.EchKeyFile{}
	usedConfigIds := []uint8{}
	creating := false
	if _, err := os.Stat(path); err == nil {
		contents, existing, err := readKeyFile(path)
		if err != nil {
			return err
		}
		file = existing
		for _, key := range contents.Keys {
			usedConfigIds = append(usedConfigIds, key.Config.ConfigId)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		creating = true
	} else {
		return err
	}
	if !slices.Contains(file.PublicNames, publicName) {
		file.PublicNames = append(file.PublicNames, publicName)
	}
	// the enclave set takes no config id of the edge's set beside it
	if filepath.Base(path) == filepath.Base(nginx.EchSplitKeyFileResource) {
		edgePath := filepath.Join(filepath.Dir(path), filepath.Base(nginx.EchKeyFileResource))
		if _, err := os.Stat(edgePath); err == nil {
			edgeContents, _, err := readKeyFile(edgePath)
			if err != nil {
				return err
			}
			for _, key := range edgeContents.Keys {
				usedConfigIds = append(usedConfigIds, key.Config.ConfigId)
			}
		}
	}
	configId, err := connect.NewEchConfigId(usedConfigIds)
	if err != nil {
		return err
	}
	config, privateKey, err := connect.GenerateEchKeyWithKem(kemId, configId, publicName, uint8(maximumNameLength))
	if err != nil {
		return err
	}
	file.Keys = append(file.Keys, nginx.EchKeyFileKey{
		Config:     base64.StdEncoding.EncodeToString(config),
		PrivateKey: base64.StdEncoding.EncodeToString(privateKey),
		Created:    now().UTC().Truncate(time.Second),
		Retry:      false,
	})
	if creating {
		raw, err := renderKeyFile(file)
		if err != nil {
			return err
		}
		if err := createPrivateFile(path, raw); err != nil {
			return err
		}
		fmt.Fprintf(output, "created %s (mode 0600)\n", path)
	} else if err := writeKeyFile(path, file); err != nil {
		return err
	}
	fmt.Fprintf(output, "key %d added for %s, kem %#04x (%s), accepted only: deploy connect, probe it, then publish it\n", configId, publicName, kemId, kemName(kemId))
	fmt.Fprintf(output, "config %s\n", base64.StdEncoding.EncodeToString(config))
	return nil
}

// One certificate and key pair found for a public name, checked.
type certificatePair struct {
	pemPath    string
	keyPath    string
	pemBytes   []byte
	keyBytes   []byte
	leaf       *x509.Certificate
	reasonText string
}

// Reads and checks the pair at pemPath and keyPath for publicName: the key
// is the leaf's, the leaf covers the name, and it is valid at now. A pair
// that fails says why in reasonText, never quoting a key.
func readCertificatePair(pemPath string, keyPath string, publicName string, now time.Time) *certificatePair {
	pair := &certificatePair{pemPath: pemPath, keyPath: keyPath}
	pemBytes, err := os.ReadFile(pemPath)
	if err != nil {
		pair.reasonText = "unreadable"
		return pair
	}
	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		pair.reasonText = "no readable key beside it"
		return pair
	}
	certificate, err := tls.X509KeyPair(pemBytes, keyBytes)
	if err != nil {
		pair.reasonText = "the key is not the certificate's, or either is not PEM"
		return pair
	}
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		pair.reasonText = "the leaf does not parse"
		return pair
	}
	if err := leaf.VerifyHostname(publicName); err != nil {
		pair.reasonText = fmt.Sprintf("it does not cover %s (it lists %s)", publicName, strings.Join(leaf.DNSNames, ", "))
		return pair
	}
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		pair.reasonText = fmt.Sprintf("it is not valid now (%s to %s)", leaf.NotBefore.UTC().Format(time.RFC3339), leaf.NotAfter.UTC().Format(time.RFC3339))
		return pair
	}
	pair.pemBytes = pemBytes
	pair.keyBytes = keyBytes
	pair.leaf = leaf
	return pair
}

// Copies publicName's certificate (the leaf, then its chain) and key into
// the key file's folder as <name>.pem and <name>.key, where the front looks
// first (nginx.LoadEchKeySet). from is a folder holding <name>.pem (the
// leaf, then its chain) and <name>.key, or a tls tree of
// <version>/<name>/<name>.pem and .key, as `warpctl certs issue
// --names=<name>` writes all/tls.pending; of the
// pairs there that are valid now and cover the name, the one valid longest
// is taken. A first copy is create-only (createPrivateFile). A renewal
// replaces the pair beside the file only with one valid longer. The public
// name must be one the key file lists. Prints where the pair came from and
// until when it is valid, never the key.
func importCertificate(path string, publicName string, from string, output io.Writer, now func() time.Time) error {
	if path == "" || from == "" {
		return errors.New("certificate: --file and --from are required")
	}
	publicName = strings.ToLower(publicName)
	contents, _, err := readKeyFile(path)
	if err != nil {
		return err
	}
	if !slices.Contains(contents.PublicNames, publicName) {
		return fmt.Errorf("certificate: %s lists no public name %q; generate a key for it first", path, publicName)
	}

	candidatePaths := [][2]string{
		{filepath.Join(from, publicName+".pem"), filepath.Join(from, publicName+".key")},
	}
	if entries, err := os.ReadDir(from); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				dir := filepath.Join(from, entry.Name(), publicName)
				candidatePaths = append(candidatePaths, [2]string{filepath.Join(dir, publicName+".pem"), filepath.Join(dir, publicName+".key")})
			}
		}
	} else {
		return fmt.Errorf("certificate: --from %s: %w", from, err)
	}
	var chosen *certificatePair
	refusals := []string{}
	for _, candidatePath := range candidatePaths {
		if _, err := os.Stat(candidatePath[0]); err != nil {
			continue
		}
		pair := readCertificatePair(candidatePath[0], candidatePath[1], publicName, now())
		if pair.leaf == nil {
			refusals = append(refusals, fmt.Sprintf("%s: %s", pair.pemPath, pair.reasonText))
			continue
		}
		if chosen == nil || pair.leaf.NotAfter.After(chosen.leaf.NotAfter) {
			chosen = pair
		}
	}
	if chosen == nil {
		if len(refusals) == 0 {
			return fmt.Errorf("certificate: no %s.pem in %s or a version folder below it", publicName, from)
		}
		return fmt.Errorf("certificate: no usable pair for %s: %s", publicName, strings.Join(refusals, "; "))
	}

	folder := filepath.Dir(path)
	pemPath := filepath.Join(folder, publicName+".pem")
	keyPath := filepath.Join(folder, publicName+".key")
	_, pemErr := os.Stat(pemPath)
	_, keyErr := os.Stat(keyPath)
	switch {
	case errors.Is(pemErr, os.ErrNotExist) && errors.Is(keyErr, os.ErrNotExist):
		if err := createPrivateFile(keyPath, chosen.keyBytes); err != nil {
			return err
		}
		if err := createPrivateFile(pemPath, chosen.pemBytes); err != nil {
			os.Remove(keyPath)
			return err
		}
		fmt.Fprintf(output, "created %s and %s (mode 0600)\n", pemPath, keyPath)
	case pemErr == nil && keyErr == nil:
		existing := readCertificatePair(pemPath, keyPath, publicName, now())
		if existing.leaf != nil && !chosen.leaf.NotAfter.After(existing.leaf.NotAfter) {
			return fmt.Errorf("certificate: %s is valid until %s, and %s no longer; nothing replaced", pemPath, existing.leaf.NotAfter.UTC().Format(time.RFC3339), chosen.pemPath)
		}
		oldKeyBytes, err := os.ReadFile(keyPath)
		if err != nil {
			return err
		}
		if err := replacePrivateFile(keyPath, chosen.keyBytes); err != nil {
			return err
		}
		if err := replacePrivateFile(pemPath, chosen.pemBytes); err != nil {
			// the old pair stays whole
			replacePrivateFile(keyPath, oldKeyBytes)
			return err
		}
		fmt.Fprintf(output, "replaced %s and %s (mode 0600)\n", pemPath, keyPath)
	default:
		return fmt.Errorf("certificate: only one of %s and %s is there; move it aside and run again", pemPath, keyPath)
	}
	fmt.Fprintf(output, "certificate for %s from %s, issued by %s, valid until %s\n", publicName, chosen.pemPath, chosen.leaf.Issuer.CommonName, chosen.leaf.NotAfter.UTC().Format(time.RFC3339))
	return nil
}

// How many days before a public name's certificate lapses the warp alert
// EchCertificateExpiring fires (grafana/alerting/ech.yml).
const certificateExpiringDays = 21

// Loads the key file and every public name's certificate of the vault at
// vaultHome for env exactly as a front of env starts from them
// (nginx.LoadEchKeySet over the vault's resource precedence), and prints
// what a front would serve: the keys, the advertised ones, and each public
// name's certificate. An error is what would fail connect's start. A vault
// without the key file serves no ECH, which is no error.
func checkVault(vaultHome string, env string, output io.Writer, now func() time.Time) error {
	if vaultHome == "" || env == "" {
		return errors.New("check: --vault and --env are required")
	}
	if env == "." || env == ".." || strings.ContainsAny(env, `/\`) {
		return fmt.Errorf("check: --env %q is not a vault folder name", env)
	}
	resolve := func(resource string) (string, error) {
		paths, err := server.ResolveResourcePaths(vaultHome, env, resource)
		if err != nil {
			return "", err
		}
		return paths[0], nil
	}
	keyFilePath, err := resolve(nginx.EchKeyFileResource)
	if errors.Is(err, server.ErrResourceNotFound) {
		fmt.Fprintf(output, "no %s for %s: its fronts serve no ECH\n", nginx.EchKeyFileResource, env)
		return checkSplitVault(resolve, nil, output)
	}
	if err != nil {
		return fmt.Errorf("check: %w", err)
	}
	keySet, err := nginx.LoadEchKeySet(keyFilePath, resolve, vaultHome, env)
	if err != nil {
		return fmt.Errorf("check: a front of %s would fail to start: %w", env, err)
	}
	contents, _, err := readKeyFile(keyFilePath)
	if err != nil {
		return err
	}
	fmt.Fprintf(output, "key file %s\n", keyFilePath)
	if err := printStatus(contents, output); err != nil {
		return err
	}
	for _, publicName := range keySet.PublicNames() {
		source := "the tls/ tree's pair covering it"
		pemPath, pemErr := resolve(nginx.EchCertificateFolder + "/" + publicName + ".pem")
		if _, keyErr := resolve(nginx.EchCertificateFolder + "/" + publicName + ".key"); pemErr == nil && keyErr == nil {
			source = pemPath
		}
		fmt.Fprintf(output, "public name %s: certificate %s\n", publicName, source)
	}
	expiry := keySet.EarliestCertificateExpiry()
	daysLeft := int(expiry.Sub(now()).Hours() / 24)
	fmt.Fprintf(output, "the earliest public name certificate is valid until %s, %d days\n", expiry.UTC().Format(time.RFC3339), daysLeft)
	if daysLeft < certificateExpiringDays {
		fmt.Fprintf(output, "warning: under %d days, EchCertificateExpiring fires: renew it (echctl certificate) before a deploy\n", certificateExpiringDays)
	}
	keyCount, retryKeyCount := keySet.KeyCounts()
	if err := checkSplitVault(resolve, keySet, output); err != nil {
		return err
	}
	fmt.Fprintf(output, "ok: a front of %s starts with %d keys, %d advertised\n", env, keyCount, retryKeyCount)
	return nil
}

// Checks the enclave set, ech/enclave.yml, when the vault holds one, as a
// front loads it beside the edge's set: its advertised list (the hybrid
// first) and no config id of the edge's. Its public names must also be
// names the route table serves, which a front checks at start.
func checkSplitVault(resolve func(string) (string, error), edge *nginx.EchKeySet, output io.Writer) error {
	splitPath, err := resolve(nginx.EchSplitKeyFileResource)
	if errors.Is(err, server.ErrResourceNotFound) {
		fmt.Fprintf(output, "no %s: the ECH split step stays off (G-ECH-enclave)\n", nginx.EchSplitKeyFileResource)
		return nil
	}
	if err != nil {
		return fmt.Errorf("check: %w", err)
	}
	splitKeySet, err := nginx.LoadEchSplitKeySet(splitPath)
	if err != nil {
		return fmt.Errorf("check: a front would fail to start: %w", err)
	}
	contents, _, err := readKeyFile(splitPath)
	if err != nil {
		return err
	}
	edgeContents := []uint8{}
	if edge != nil {
		if edgePath, err := resolve(nginx.EchKeyFileResource); err == nil {
			if parsed, _, err := readKeyFile(edgePath); err == nil {
				for _, key := range parsed.Keys {
					edgeContents = append(edgeContents, key.Config.ConfigId)
				}
			}
		}
	}
	for _, key := range contents.Keys {
		if slices.Contains(edgeContents, key.Config.ConfigId) {
			return fmt.Errorf("check: a front would fail to start: %s key %d has a config id of %s's", nginx.EchSplitKeyFileResource, key.Config.ConfigId, nginx.EchKeyFileResource)
		}
	}
	fmt.Fprintf(output, "enclave set %s\n", splitPath)
	if err := printStatus(contents, output); err != nil {
		return err
	}
	keyCount, retryKeyCount := splitKeySet.KeyCounts()
	fmt.Fprintf(output, "enclave set: %d keys, %d advertised, for public names %s (each must be a name the route table serves)\n", keyCount, retryKeyCount, strings.Join(splitKeySet.PublicNames(), ", "))
	return nil
}

// The keys, public halves only.
func printStatus(contents *nginx.EchKeyFileContents, output io.Writer) error {
	fmt.Fprintf(output, "public names: %s\n", strings.Join(contents.PublicNames, ", "))
	for _, key := range contents.Keys {
		state := "accepted only"
		if key.Retry {
			state = "advertised"
		}
		fmt.Fprintf(output, "key %d: %s, %s, created %s, kem %#04x (%s)\n", key.Config.ConfigId, key.Config.PublicName, state, key.Created.UTC().Format(time.RFC3339), key.Config.KemId, kemName(key.Config.KemId))
	}
	if encoded, err := advertisedConfigList(contents); err == nil {
		fmt.Fprintf(output, "advertised config list %s\n", encoded)
	} else {
		fmt.Fprintf(output, "no key is advertised\n")
	}
	return nil
}

// The advertised keys' config list in standard base64.
func advertisedConfigList(contents *nginx.EchKeyFileContents) (string, error) {
	configs := [][]byte{}
	// the hybrid's configs first, as the enclave set's list offers them
	// (Q-AG-21); the edge set advertises one key
	for _, hybrid := range []bool{true, false} {
		for _, key := range contents.Keys {
			if key.Retry && (key.Config.KemId == connect.EchKemMlkem768X25519) == hybrid {
				configs = append(configs, key.Config.Raw)
			}
		}
	}
	if len(configs) == 0 {
		return "", errors.New("no key is advertised: publish one first")
	}
	configList, err := connect.MarshalEchConfigList(configs)
	if err != nil {
		return "", err
	}
	return connect.EncodeEchConfigList(configList), nil
}

// The DNS HTTPS records of the advertised configs for each host: the zone
// file form, which the Cloudflare and Route 53 consoles take as the value,
// and a Route 53 change batch.
func printRecords(contents *nginx.EchKeyFileContents, hosts []string, ttl uint, output io.Writer) error {
	if len(hosts) == 0 {
		return errors.New("records: at least one --host is required")
	}
	encoded, err := advertisedConfigList(contents)
	if err != nil {
		return err
	}
	value := fmt.Sprintf("1 . ech=%q", encoded)
	fmt.Fprintf(output, "; HTTPS records, zone file form\n")
	type resourceRecord struct {
		Value string `json:"Value"`
	}
	type resourceRecordSet struct {
		Name            string           `json:"Name"`
		Type            string           `json:"Type"`
		TTL             uint             `json:"TTL"`
		ResourceRecords []resourceRecord `json:"ResourceRecords"`
	}
	type change struct {
		Action            string            `json:"Action"`
		ResourceRecordSet resourceRecordSet `json:"ResourceRecordSet"`
	}
	changeBatch := struct {
		Comment string   `json:"Comment"`
		Changes []change `json:"Changes"`
	}{
		Comment: "ECH configs of the edge (connect/ECH.md)",
	}
	for _, host := range hosts {
		host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
		if !connect.EchPublicNameValid(host) {
			return fmt.Errorf("records: %q is not a dns name", host)
		}
		fmt.Fprintf(output, "%s. %d IN HTTPS %s\n", host, ttl, value)
		changeBatch.Changes = append(changeBatch.Changes, change{
			Action: "UPSERT",
			ResourceRecordSet: resourceRecordSet{
				Name:            host + ".",
				Type:            "HTTPS",
				TTL:             ttl,
				ResourceRecords: []resourceRecord{{Value: value}},
			},
		})
	}
	changeBatchBytes, err := json.MarshalIndent(&changeBatch, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintf(output, "\n; Route 53 change batch\n%s\n", changeBatchBytes)
	return nil
}

// The config list a probe offers: one given in base64, or the file's. Of a
// file, the key with configId or the newest key alone, or else every key's
// config, so keys not yet advertised can be probed too; Go's client offers
// the first config of a list it can use, so a rotation's new key, listed
// after the old one, is probed by its id or as the newest.
func probeConfigList(path string, encodedConfigList string, configId int, newest bool) ([]byte, error) {
	if encodedConfigList != "" {
		if configId != -1 || newest {
			return nil, errors.New("probe: --config-id and --newest pick a key of --file, not of --config-list")
		}
		return connect.DecodeEchConfigList(encodedConfigList)
	}
	contents, _, err := readKeyFile(path)
	if err != nil {
		return nil, err
	}
	if len(contents.Keys) == 0 {
		return nil, errors.New("probe: the file has no keys")
	}
	configs := [][]byte{}
	switch {
	case newest && configId != -1:
		return nil, errors.New("probe: --newest or --config-id, not both")
	case newest:
		index, err := newestKeyIndex(contents)
		if err != nil {
			return nil, err
		}
		configs = append(configs, contents.Keys[index].Config.Raw)
	case configId != -1:
		index, err := keyIndex(contents, configId)
		if err != nil {
			return nil, err
		}
		configs = append(configs, contents.Keys[index].Config.Raw)
	default:
		for _, key := range contents.Keys {
			configs = append(configs, key.Config.Raw)
		}
	}
	return connect.MarshalEchConfigList(configs)
}

// Dials address once with ECH for serverName, verifying the edge with roots,
// and prints the config it offers, the first of the list Go's client can
// use, and what the edge did: accepted, with the protocol, or rejected, with
// the retry configs it advertised.
func probe(ctx context.Context, address string, serverName string, configList []byte, overQuic bool, roots *x509.CertPool, output io.Writer) error {
	if address == "" || serverName == "" {
		return errors.New("probe: --address and --server-name are required")
	}
	configs, err := connect.ParseEchConfigList(configList)
	if err != nil {
		return fmt.Errorf("probe: %w", err)
	}
	fmt.Fprintf(output, "offering key %d (%s), kem %#04x (%s)\n", configs[0].ConfigId, configs[0].PublicName, configs[0].KemId, kemName(configs[0].KemId))
	tlsConfig := &tls.Config{
		ServerName:                     serverName,
		RootCAs:                        roots,
		MinVersion:                     tls.VersionTLS13,
		EncryptedClientHelloConfigList: configList,
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var state tls.ConnectionState
	if overQuic {
		tlsConfig.NextProtos = []string{"h3"}
		conn, err := quic.DialAddr(ctx, address, tlsConfig, &quic.Config{})
		if err != nil {
			return printProbeError(err, output)
		}
		state = conn.ConnectionState().TLS
		conn.CloseWithError(0, "")
	} else {
		tlsConfig.NextProtos = []string{"h2", "http/1.1"}
		dialer := &tls.Dialer{Config: tlsConfig}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			return printProbeError(err, output)
		}
		state = conn.(*tls.Conn).ConnectionState()
		conn.Close()
	}
	fmt.Fprintf(output, "accepted: ech %t for %s over %q\n", state.ECHAccepted, state.ServerName, state.NegotiatedProtocol)
	return nil
}

// Prints a probe's failure: a rejection with what it advertised, which is
// the edge answering, or the error.
func printProbeError(err error, output io.Writer) error {
	var rejection *tls.ECHRejectionError
	if !errors.As(err, &rejection) {
		return fmt.Errorf("probe: %w", err)
	}
	if len(rejection.RetryConfigList) == 0 {
		fmt.Fprintf(output, "rejected with no retry configs: the edge serves the public name and has no ech keys\n")
		return nil
	}
	configs, parseErr := connect.ParseEchConfigList(rejection.RetryConfigList)
	if parseErr != nil {
		return fmt.Errorf("probe: rejected with unusable retry configs: %w", parseErr)
	}
	configIds := []string{}
	for _, config := range configs {
		configIds = append(configIds, fmt.Sprintf("%d (%s)", config.ConfigId, config.PublicName))
	}
	fmt.Fprintf(output, "rejected; the edge advertises %s\n", strings.Join(configIds, ", "))
	return nil
}
