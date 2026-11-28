// Command echctl keeps the edge's encrypted client hello (ECH) key file,
// the vault's ech/ech.yml (nginx/ech.go, connect/ECH.md), and prints what
// the owner publishes from it: the DNS HTTPS records and the list built into
// the apps. It also probes an edge address with ECH, the test client of a
// rollout. The owner runs it against their vault checkout; nothing here
// deploys, publishes or changes DNS.
//
// It never prints a private key: generate writes the new key to the file
// only, and every other command prints the configs, the public half.
//
//	echctl generate --file=<ech.yml> --public-name=<name> [--maximum-name-length=32]
//	echctl publish  --file=<ech.yml> --config-id=<id>
//	echctl retire   --file=<ech.yml> --config-id=<id>
//	echctl status   --file=<ech.yml>
//	echctl records  --file=<ech.yml> --host=<name> [--host=<name> ...] [--ttl=300]
//	echctl bundle   --file=<ech.yml> --space-host=<host>
//	echctl probe    --address=<ip:port> --server-name=<name> (--file=<ech.yml> | --config-list=<base64>) [--quic]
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

	"github.com/urnetwork/connect"
	"github.com/urnetwork/quic-go"
	"github.com/urnetwork/server/nginx"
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

const usage = "usage: echctl {generate|publish|retire|status|records|bundle|probe} [flags]"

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
	configId := flags.Int("config-id", -1, "a key's config id")
	var hosts multiFlag
	flags.Var(&hosts, "host", "a name the records publish the configs for (repeatable)")
	ttl := flags.Uint("ttl", 300, "the records' ttl, in seconds")
	spaceHost := flags.String("space-host", "", "the network space host the apps key the bundled list by")
	address := flags.String("address", "", "the edge address to probe, ip:port")
	serverName := flags.String("server-name", "", "the edge name the probe asks for inside")
	encodedConfigList := flags.String("config-list", "", "the config list to probe with, standard base64")
	probeQuic := flags.Bool("quic", false, "probe over quic instead of tcp")
	if err := flags.Parse(args[1:]); err != nil {
		return fmt.Errorf("%s: %w", command, err)
	}

	switch command {
	case "generate":
		return generateKey(*file, *publicName, *maximumNameLength, output, dependencies.now)
	case "publish":
		return editKeyFile(*file, func(file *nginx.EchKeyFile, contents *nginx.EchKeyFileContents) error {
			index, err := keyIndex(contents, *configId)
			if err != nil {
				return err
			}
			for i := range file.Keys {
				file.Keys[i].Retry = i == index
			}
			fmt.Fprintf(output, "key %d is the advertised key; every other key is accepted only\n", *configId)
			return nil
		})
	case "retire":
		return editKeyFile(*file, func(file *nginx.EchKeyFile, contents *nginx.EchKeyFileContents) error {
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
		configList, err := probeConfigList(*file, *encodedConfigList)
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

// Writes file to path through a private temporary file and a rename, after
// checking that what it writes parses as the front parses it.
func writeKeyFile(path string, file *nginx.EchKeyFile) error {
	body, err := yaml.Marshal(file)
	if err != nil {
		return err
	}
	raw := append([]byte(keyFileHeader), body...)
	if _, err := nginx.ParseEchKeyFile(raw); err != nil {
		return fmt.Errorf("the edited file would not load: %w", err)
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".ech.yml.*")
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
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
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

// Adds a new key for publicName, accepted only, to the file at path, which
// it creates when there is none. The new key is advertised only once it is
// published, after a deploy has every block accepting it.
func generateKey(path string, publicName string, maximumNameLength uint, output io.Writer, now func() time.Time) error {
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
	if _, err := os.Stat(path); err == nil {
		contents, existing, err := readKeyFile(path)
		if err != nil {
			return err
		}
		file = existing
		for _, key := range contents.Keys {
			usedConfigIds = append(usedConfigIds, key.Config.ConfigId)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !slices.Contains(file.PublicNames, publicName) {
		file.PublicNames = append(file.PublicNames, publicName)
	}
	configId, err := connect.NewEchConfigId(usedConfigIds)
	if err != nil {
		return err
	}
	config, privateKey, err := connect.GenerateEchKey(configId, publicName, uint8(maximumNameLength))
	if err != nil {
		return err
	}
	file.Keys = append(file.Keys, nginx.EchKeyFileKey{
		Config:     base64.StdEncoding.EncodeToString(config),
		PrivateKey: base64.StdEncoding.EncodeToString(privateKey),
		Created:    now().UTC().Truncate(time.Second),
		Retry:      false,
	})
	if err := writeKeyFile(path, file); err != nil {
		return err
	}
	fmt.Fprintf(output, "key %d added for %s, accepted only: deploy connect, probe it, then publish it\n", configId, publicName)
	fmt.Fprintf(output, "config %s\n", base64.StdEncoding.EncodeToString(config))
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
		fmt.Fprintf(output, "key %d: %s, %s, created %s, kem %#04x\n", key.Config.ConfigId, key.Config.PublicName, state, key.Created.UTC().Format(time.RFC3339), key.Config.KemId)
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
	for _, key := range contents.Keys {
		if key.Retry {
			configs = append(configs, key.Config.Raw)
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

// The config list a probe offers: the file's advertised list, or one given
// in base64.
func probeConfigList(path string, encodedConfigList string) ([]byte, error) {
	if encodedConfigList != "" {
		return connect.DecodeEchConfigList(encodedConfigList)
	}
	contents, _, err := readKeyFile(path)
	if err != nil {
		return nil, err
	}
	// a probe of keys not yet advertised offers every key's config
	configs := [][]byte{}
	for _, key := range contents.Keys {
		configs = append(configs, key.Config.Raw)
	}
	if len(configs) == 0 {
		return nil, errors.New("probe: the file has no keys")
	}
	return connect.MarshalEchConfigList(configs)
}

// Dials address once with ECH for serverName, verifying the edge with roots,
// and prints what the edge did: accepted, with the protocol, or rejected,
// with the retry configs it advertised.
func probe(ctx context.Context, address string, serverName string, configList []byte, overQuic bool, roots *x509.CertPool, output io.Writer) error {
	if address == "" || serverName == "" {
		return errors.New("probe: --address and --server-name are required")
	}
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
