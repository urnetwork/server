// `sidecarctl services missing <env> <fragment>...` says what the new services of the sidecar build still need before
// their first start: which blocks the vault's services.yml lacks, which secret files, and which config files, each with
// how it is made. It runs where the vault is (warp_vault_home.go), beside warp/services/sidecar-blocks/'s fragments, and
// only reads: services.yml, as `services apply-fragment` reads it, and the names, sizes and kinds of the other files. It
// opens no secret, prints no value of services.yml, and reaches no host, database or network.
//
// What a fragment names is read from the fragment, so a file that a block gains is asked for without a change here
// beyond how it is made (TestEverySecretFileOfTheFragmentsSaysHowItIsMade). What no fragment names, since the block
// that reads it mounts the whole vault, is in servicesMissingOtherFiles.
//
// The last part of the output is what no file here can answer: computers, ports, the zone, mail and roles, each with
// the command that looks. Exit code 1 while anything is missing.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/warp/services"
)

// Registers services missing.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "services missing",
		usage:   "<env> <fragment>...",
		summary: "Say which blocks, secret files and config files the new services (warp/services/sidecar-blocks/*.yml) still lack in the vault and config warpctl uses, and how each is made. Reads only, opens no secret and contacts nothing.",
		run:     runServicesMissing,
	})
}

// Reads the env and the fragments named, and says on out what is missing. It changes nothing and prints no secret.
func runServicesMissing(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("services missing", flag.ContinueOnError)
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) < 2 {
		return sidecarctlUsageErrorf("want an env and at least one fragment")
	}
	vaultHome, err := findWarpVaultHome()
	if err != nil {
		return err
	}
	missingCount, err := servicesMissing(vaultHome, filepath.Join(filepath.Dir(vaultHome), "config"), positionals[0], positionals[1:], out)
	if err != nil {
		return err
	}
	if 0 < missingCount {
		return fmt.Errorf("%d things are missing", missingCount)
	}
	return nil
}

// A file the release's services read: who reads it, how it is made, and what stays off without it, "" for one its
// block does not start without.
type servicesMissingFile struct {
	name    string
	reader  string
	how     string
	without string
}

// How a secret file is made, by its name's pattern, <env> and $1 standing for the env and the name's own part. The
// first match counts.
var servicesMissingHows = []struct {
	pattern *regexp.Regexp
	how     string
}{
	{regexp.MustCompile(`^internal-gate-([a-z-]+)\.yml$`), "sidecarctl internal bearer-keygen --class=$1 --out=internal-gate-$1.yml --verify=internal-gate-verify.yml"},
	{regexp.MustCompile(`^file-clusters-([a-z-]+)\.yml$`), "by hand, one user for each cluster $1 reaches: xops main/ansible/FILE-CLUSTERS.md, Block users; run-file-clusters.sh then makes the users"},
	{regexp.MustCompile(`^grafana-push-([a-z-]+)\.yml$`), "by hand: `users`, holding one entry with name and password, and the same name with the role push in config/<env>/grafana.yml (server grafana.go)"},
	{regexp.MustCompile(`^oauth-jwks-(svc|chg)\.json$`), "warpctl oauth keygen <env> --set=$1"},
	{regexp.MustCompile(`^pg-(tlsedge|mxedge|smtpedge)\.yml$`), "psql \"<admin connection>\" -f server/db/roles/$1.sql makes the role; the file's shape and PgBouncer's line are in that script's header"},
	{regexp.MustCompile(`^pg-searchsigner\.yml$`), "by hand, in pg.yml's shape: a database and a role of the signer's own; then sidecarctl searchsigner migrate <env>"},
	{regexp.MustCompile(`^redis-(searchsigner|compute-admissions)\.yml$`), "by hand, in redis.yml's shape: a Redis of its own that keeps nothing on disk (xops main/ansible/COMPUTE-OPERATIONS.md)"},
	{regexp.MustCompile(`^searchsigner-keys\.yml$`), "sidecarctl searchsigner keygen --out=<file>; its payer and signer_key go into the signed policy's search line"},
	{regexp.MustCompile(`^(searchsigner-server|compute-searchsigner-client)\.yml$`), "sidecarctl searchsigner certs, which makes both files at once"},
	{regexp.MustCompile(`^evs-receipt-keys\.json$`), "by hand: {\"keys\": [{\"key_id\": 1, \"key\": \"<openssl rand -base64 32>\", \"issue_from_ms\": <now>}]} (sidecar evsservice/upload_keys.go)"},
	{regexp.MustCompile(`^socket-ticket-keys\.yml$`), "sidecarctl sockets ticket-keygen -out socket-ticket-keys.yml"},
	{regexp.MustCompile(`^dns-key-windows-`), "the key ceremony with two people: sidecarctl dns ceremony prepare, sign on the offline module, then assemble"},
	{regexp.MustCompile(`^dns-zsk\.private$`), "the current zone key of the ceremony; run-edges.sh brings it to the signers' home alone (xops main/ansible/DNS-EDGES.md)"},
	{regexp.MustCompile(`^internal-verify\.yml$`), "by hand: the SHA-256 of internal-dnsedge.yml's, internal-certs.yml's and the monitors' bearers, by class (xops main/ansible/DNS-EDGES.md, step 1)"},
	{regexp.MustCompile(`^platform-mail\.(pem|key)$`), "our own certificate chain for mx. and rpt., leaf first, and its key, as warpctl certs issue <env> writes them"},
	{regexp.MustCompile(`^smtpedge-x-ur-ref\.yml$`), "by hand: issue_key_id, and keys with an id from 1 to 255 and a base64 key each (server model/smtp_x_ur_ref_key_file.go)"},
	{regexp.MustCompile(`^(wake-vendors|abuse-postmaster-tools|abuse-snds)\.yml$`), "`{}` until the account exists, then its credentials (warp services/sidecar-blocks/README.md, Applying them)"},
	{regexp.MustCompile(`^support_model\.yml$`), "`{}` until our own model runs, then its address and model (server feedbackhost names the shape)"},
	{regexp.MustCompile(`^compute-(providers|gamma-signer)\.yml$`), "by hand, from the seller's account (xops main/ansible/COMPUTE-OPERATIONS.md; server computehost/host.go names the shape)"},
	{regexp.MustCompile(`^searchsigner-(base|refill)\.yml$`), "by hand (server searchsignerhost/host.go names the shape); the refill's is `{}` while a person fills the payer"},
	{regexp.MustCompile(`^(pg|redis|services|monitor)\.yml$`), "in the vault since long before; look why it is gone"},
}

// The secret files of blocks that mount the whole vault, which no fragment names.
var servicesMissingOtherFiles = []servicesMissingFile{
	{name: "internal-gate-verify.yml", reader: "api", how: "sidecarctl internal bearer-keygen writes it beside each class's file", without: "api refuses every service's calls"},
	{name: "internal-gate-connect.yml", reader: "connect", how: "sidecarctl internal bearer-keygen --class=connect --out=internal-gate-connect.yml --verify=internal-gate-verify.yml", without: "contracts are not checked against the ACL"},
	{name: "internal-dnsedge.yml", reader: "connect", how: "by hand: 256 random bits as `current`, its SHA-256 in internal-verify.yml (xops main/ansible/DNS-EDGES.md, step 1)", without: "the zone is not served"},
	{name: "internal-certs.yml", reader: "taskworker", how: "by hand, like internal-dnsedge.yml, under the class certs", without: "no certificates for people's names"},
	{name: "certs-account-letsencrypt.yml", reader: "taskworker", how: "by hand: the CA's account key", without: "no certificates from Let's Encrypt"},
	{name: "certs-account-gts.yml", reader: "taskworker", how: "by hand: the CA's account key", without: "no certificates from Google"},
	{name: "certs-account-zerossl.yml", reader: "taskworker", how: "by hand: the CA's account key", without: "no certificates from ZeroSSL"},
	{name: "compute-ledger.yml", reader: "api, taskworker", how: "by hand: payer_hash_key and promo_hash_key, two different `openssl rand -base64 32`", without: "no purchase or code for AI models and cloud computers"},
	{name: "abuse-mailbox.yml", reader: "api, taskworker", how: "sidecarctl abuse mailbox-keygen --out=abuse-mailbox.yml --private-out=<file off the servers>", without: "no reports of misuse by mail"},
	{name: "abuse-staff.yml", reader: "api", how: "by hand: the SHA-256 of each reviewer's bearer (server controller/abuse_staff_controller.go)", without: "nobody can review a case"},
	{name: "abuse-flaggers.yml", reader: "api", how: "by hand: the SHA-256 of each flagger's key (server model/abuse_flagger_model.go)", without: "no reports from trusted flaggers"},
	{name: "abuse-web-risk.yml", reader: "taskworker", how: "a key of Google's Web Risk", without: "published pages are not checked against Google's list"},
	{name: "mail-dns-connect-dck1.pem", reader: "api", how: "a key pair of our own; its public half goes into config/<env>/mail-dns-connect.yml", without: "no one-click DNS for people's own mail domains"},
}

// The files of config/<env> the new services read.
var servicesMissingConfigFiles = []servicesMissingFile{
	{name: "sidecar.yml", reader: "every service", how: "in the config repo", without: "every switch is closed"},
	{name: "dns.yml", reader: "dns, the signers, connect, api", how: "in the config repo"},
	{name: "edge.yml", reader: "api, tlsedge, mxedge", how: "in the config repo: each edge block's hosts", without: "no edge gets its devices"},
	{name: "tlsedge.yml", reader: "tlsedge", how: "in the config repo"},
	{name: "mxedge.yml", reader: "mxedge", how: "in the config repo"},
	{name: "certs.yml", reader: "taskworker, api", how: "in the config repo", without: "no certificates for people's names"},
	{name: "smtpedge.yml", reader: "smtpedge, and the platform's mail listener", how: "by hand: sending_addresses with HELO name and mark (warp services/sidecar-blocks/README.md, smtpedge.yml)", without: "no mail goes out, and reports about our mail are dropped"},
	{name: "abuse.yml", reader: "api, taskworker", how: "by hand (server abuse_config.go)", without: "holds refuse and no case is passed on"},
	{name: "searchsigner.yml", reader: "searchsigner", how: "by hand: signing_enabled, and each search engine with its most for a day", without: "paid web searches are not signed"},
	{name: "mail-dns-connect.yml", reader: "api", how: "by hand (server api/handlers/mail_records_handlers.go)", without: "no one-click DNS for people's own mail domains"},
}

// What only a look at hosts, the zone or the database answers.
var servicesMissingLooks = []struct{ what, how string }{
	{"Storage computers", "ansible-inventory -i xops/main/ansible/inventory.yml --graph file_clusters names them; group_vars/file_clusters.yml needs the artifact's sha256 (xops main/ansible/FILE-CLUSTERS.md)"},
	{"The files on each edge host, after run-edges.sh", "ssh <host> sudo ls -ln <WARP_HOME>/vault/<env> <WARP_HOME>/vault-signer: the scoped ones are 65532:65532, mode 0400"},
	{"Ports 25, 53, 5671, 8443 and 8883 at the routers", "run-routers.sh --check"},
	{"DNS of our own names", "warpctl dns plan <env>"},
	{"The zone at two of our addresses, over TCP too", "dig +tcp @<address> <zone> SOA (xops main/ansible/DNS-EDGES.md)"},
	{"Outgoing mail: the provider's port 25, and reverse names", "dig -x <each address of smtpedge.yml>, which must name its HELO name"},
	{"Database roles", "psql: SELECT rolname FROM pg_roles WHERE rolname IN ('tlsedge', 'mxedge', 'smtpedge')"},
	{"The images", "warpctl ls versions <env>"},
}

// What a fragment adds, as far as this command asks.
type servicesMissingFragment struct {
	path        string
	placeholder []int
	services    map[string][]string
}

// Reads a fragment whether or not its placeholders are filled in.
func readServicesMissingFragment(path string) (*servicesMissingFragment, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	file := struct {
		Version struct {
			Services map[string]struct {
				SecretFiles []string `yaml:"secret_files"`
			} `yaml:"services"`
		} `yaml:"version"`
	}{}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(file.Version.Services) == 0 {
		return nil, fmt.Errorf("%s names no service: want a fragment of warp/services/sidecar-blocks/", path)
	}
	fragment := &servicesMissingFragment{path: path, services: map[string][]string{}}
	for name, service := range file.Version.Services {
		fragment.services[name] = service.SecretFiles
	}
	for index, line := range strings.Split(string(data), "\n") {
		if text, _, _ := strings.Cut(line, "#"); strings.Contains(text, services.ServicesFragmentPlaceholderPrefix) {
			fragment.placeholder = append(fragment.placeholder, index+1)
		}
	}
	return fragment, nil
}

// Prints what is missing and what is there, and returns how many things are missing.
func servicesMissing(vaultHome string, configHome string, env string, fragmentPaths []string, out io.Writer) (int, error) {
	servicesConfigPath := services.ServicesConfigPath(vaultHome, env)
	servicesYaml, err := os.ReadFile(servicesConfigPath)
	if err != nil {
		return 0, err
	}
	missingCount := 0
	thereCount := 0
	say := func(there bool, format string, arguments ...any) {
		if there {
			thereCount += 1
			return
		}
		missingCount += 1
		fmt.Fprintf(out, "MISSING  "+format+"\n", arguments...)
	}
	section := func(title string, body func()) {
		fmt.Fprintf(out, "%s\n", title)
		thereCount = 0
		before := missingCount
		body()
		fmt.Fprintf(out, "%d there, %d missing\n\n", thereCount, missingCount-before)
	}

	readers := map[string][]string{}
	var walkErr error
	section("Blocks in "+servicesConfigPath, func() {
		for _, path := range fragmentPaths {
			fragment, err := readServicesMissingFragment(path)
			if err != nil {
				walkErr = err
				return
			}
			for service, secretFiles := range fragment.services {
				if strings.HasPrefix(service, services.ServicesFragmentPlaceholderPrefix) {
					// a dns signer, whose name carries its host's
					service = "dnssigner"
				}
				for _, secretFile := range secretFiles {
					if !slices.Contains(readers[secretFile], service) {
						readers[secretFile] = append(readers[secretFile], service)
					}
				}
			}
			state, err := servicesFragmentState(servicesYaml, servicesConfigPath, env, fragment)
			if err != nil {
				say(false, "%s: %s", filepath.Base(path), err)
				continue
			}
			say(state == "", "%s: %s", filepath.Base(path), state)
		}
	})
	if walkErr != nil {
		return 0, walkErr
	}

	envVault := filepath.Join(vaultHome, env)
	files := []servicesMissingFile{}
	for _, name := range slices.Sorted(maps.Keys(readers)) {
		slices.Sort(readers[name])
		files = append(files, servicesMissingFile{name: name, reader: strings.Join(readers[name], ", "), how: servicesMissingHow(name)})
	}
	sayFile := func(directories []string, file servicesMissingFile) {
		state := "gone"
		for _, directory := range directories {
			// the first that exists is the one that is read
			if state = servicesMissingFileState(filepath.Join(directory, file.name)); state != "gone" {
				break
			}
		}
		without := "the block does not start without it"
		if file.without != "" {
			without = "without it: " + file.without
		}
		say(state == "", "%s (%s), %s; %s\n         %s", file.name, file.reader, state, without, strings.ReplaceAll(file.how, "<env>", env))
	}
	section("Secret files in "+envVault, func() {
		for _, file := range files {
			// where warp looks for a secret_files entry (warp's README, What is vault)
			scopedHome := filepath.Join(filepath.Dir(vaultHome), "vault-scoped")
			sayFile([]string{filepath.Join(scopedHome, env), scopedHome, envVault, vaultHome}, file)
		}
		for _, file := range servicesMissingOtherFiles {
			// where a service that mounts the whole vault looks
			sayFile([]string{envVault, filepath.Join(vaultHome, "all")}, file)
		}
	})
	section("Config files in "+filepath.Join(configHome, env), func() {
		for _, file := range servicesMissingConfigFiles {
			sayFile([]string{filepath.Join(configHome, env), filepath.Join(configHome, "all")}, file)
		}
	})
	fmt.Fprintf(out, "Not to be seen from here; look with\n")
	for _, look := range servicesMissingLooks {
		fmt.Fprintf(out, "    %s\n        %s\n", look.what, strings.ReplaceAll(look.how, "<env>", env))
	}
	return missingCount, nil
}

// Why the vault's file does not hold the fragment yet, "" when it does.
func servicesFragmentState(servicesYaml []byte, servicesConfigPath string, env string, fragment *servicesMissingFragment) (string, error) {
	if 0 < len(fragment.placeholder) {
		// what is filled in lives in the owner's copy, so the vault's file is asked for the service alone
		config, err := services.ParseServicesConfig(servicesYaml, servicesConfigPath, env)
		if err != nil {
			return "", err
		}
		for name, secretFiles := range fragment.services {
			held := config.Latest().Services[name]
			if strings.HasPrefix(name, services.ServicesFragmentPlaceholderPrefix) {
				held = nil
				for heldName, service := range config.Latest().Services {
					if strings.HasPrefix(heldName, "dnssigner-") {
						held = service
					}
				}
			}
			if held == nil {
				return fmt.Sprintf("not applied, and its lines %v wait for our own values (fill-in-...)", fragment.placeholder), nil
			}
			for _, secretFile := range secretFiles {
				if !slices.Contains(held.SecretFiles, secretFile) {
					return fmt.Sprintf("%s is there without %s", name, secretFile), nil
				}
			}
		}
		return "", nil
	}
	loaded, err := services.LoadServicesFragment(fragment.path)
	if err != nil {
		return "", err
	}
	result, err := services.ApplyServicesFragments(servicesYaml, servicesConfigPath, env, loaded)
	if err != nil {
		return "", fmt.Errorf("the vault's file refuses it: %w", err)
	}
	if result.Changed() {
		return fmt.Sprintf("not applied, or not whole: %d entries are missing (sidecarctl services apply-fragment)", len(result.Changes)), nil
	}
	return "", nil
}

// Why a file is no use as it stands, "" for a regular file that holds something. It is not opened.
func servicesMissingFileState(path string) string {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "gone"
	case err != nil:
		return "not to be read"
	case !info.Mode().IsRegular():
		return "no file"
	case info.Size() == 0:
		return "empty"
	}
	return ""
}

// How the secret file name is made, "" for one nobody wrote down.
func servicesMissingHow(name string) string {
	for _, how := range servicesMissingHows {
		if match := how.pattern.FindStringSubmatchIndex(name); match != nil {
			return string(how.pattern.ExpandString(nil, how.how, name, match))
		}
	}
	return ""
}
