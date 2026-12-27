package releasegates

// Reads what the check goes by: the config of one env, the vault's file names, and this checkout's build.

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/warp/services"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Where the files are. The vault may be "", for a check of the config alone.
type Places struct {
	Env string
	// the config checkout's and the vault's directories, over their env's
	ConfigHome string
	VaultHome  string
	// the sidecar.yml to be sent where it is not the env's own, and the one that runs, "" for none
	NextPath string
	LivePath string
	// cli/api/enrollment.mk of the release's server checkout
	EnrollmentPath string
	Now            time.Time
}

var enrollmentPattern = regexp.MustCompile(`(?m)^API_ENROLLMENT := (open|closed)$`)

// One file's first layer: what it names, and each gate's percent as written.
type sidecarText struct {
	Sidecar map[string]yaml.Node `yaml:"sidecar"`
}

// Reads everything the check goes by. A file that is there and does not read is an error; one that is not there leaves its
// gate closed.
func ReadFacts(places *Places) (*Facts, error) {
	envConfig := filepath.Join(places.ConfigHome, places.Env)
	nextPath := places.NextPath
	if nextPath == "" {
		nextPath = filepath.Join(envConfig, SidecarFile)
	}
	data, err := os.ReadFile(nextPath)
	if err != nil {
		return nil, err
	}
	facts, err := ParseSidecar(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", nextPath, err)
	}
	facts.Env, facts.Now = places.Env, places.Now
	facts.StorageHome = model.GetNetworkLogLocalSettings().MoveHome
	if places.LivePath != "" {
		if facts.Live, err = server.ReadSidecarConfigFile(places.LivePath); err != nil {
			return nil, fmt.Errorf("%s: %w", places.LivePath, err)
		}
	}
	facts.ConfigFile = lookIn(envConfig, filepath.Join(places.ConfigHome, "all"))
	facts.VaultFile = func(string) (int64, bool) { return 0, false }
	if places.VaultHome != "" {
		facts.VaultFile = lookIn(filepath.Join(places.VaultHome, places.Env), filepath.Join(places.VaultHome, "all"))
		if facts.EvsBlocks, err = evsBlocks(places.VaultHome, places.Env); err != nil {
			return nil, err
		}
	}

	dns := struct {
		Delegated struct {
			Enabled bool `yaml:"enabled"`
		} `yaml:"delegated"`
	}{}
	search := struct {
		SigningEnabled bool `yaml:"signing_enabled"`
	}{}
	abuse := struct {
		HoldsEnabled bool `yaml:"holds_enabled"`
	}{}
	confirmed := struct {
		Confirmed map[string]Confirmation `yaml:"confirmed"`
	}{}
	for _, file := range []struct {
		name string
		into any
	}{{DnsFile, &dns}, {SearchSignerFile, &search}, {AbuseFile, &abuse}, {ConfirmedFile, &confirmed}} {
		if err := readYaml(filepath.Join(envConfig, file.name), file.into); err != nil {
			return nil, err
		}
	}
	facts.Delegated, facts.Search, facts.Holds = dns.Delegated.Enabled, search.SigningEnabled, abuse.HoldsEnabled
	facts.Confirmed = confirmed.Confirmed
	for name := range facts.Confirmed {
		if need := Needs[name]; need == nil || need.look != nil {
			return nil, fmt.Errorf("%s confirms %q, which is nothing that a person confirms", ConfirmedFile, name)
		}
	}

	enrollment, err := os.ReadFile(places.EnrollmentPath)
	if err != nil {
		return nil, err
	}
	match := enrollmentPattern.FindSubmatch(enrollment)
	if match == nil {
		return nil, fmt.Errorf("%s has no line API_ENROLLMENT := open or closed", places.EnrollmentPath)
	}
	facts.EnrollBuild = string(match[1]) == "open"
	return facts, nil
}

// The facts that a sidecar.yml gives by itself.
func ParseSidecar(data []byte) (*Facts, error) {
	config, err := server.ParseSidecarConfigText(data)
	if err != nil {
		return nil, err
	}
	text := sidecarText{}
	if err := yaml.Unmarshal(data, &text); err != nil {
		return nil, err
	}
	facts := &Facts{Next: config, Percents: map[string]int{}, Keys: slices.Sorted(maps.Keys(text.Sidecar))}
	preview := text.Sidecar["preview_networks"]
	facts.Previewed = len(preview.Content)
	for name, node := range text.Sidecar {
		if node.Kind != yaml.MappingNode {
			continue
		}
		if name == "file_clusters" {
			clusters := map[string]yaml.Node{}
			if err := node.Decode(&clusters); err != nil {
				return nil, err
			}
			facts.FileClusters = slices.Sorted(maps.Keys(clusters))
			continue
		}
		gate := struct {
			Percent int `yaml:"percent"`
		}{}
		if slices.Contains(byNetwork, name) {
			if err := node.Decode(&gate); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			facts.Percents[name] = gate.Percent
		}
	}
	return facts, nil
}

func readYaml(path string, into any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(data, into); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// Whether a file is in one of the directories, by its directory entry alone.
func lookIn(directories ...string) func(name string) (byteCount int64, there bool) {
	return func(name string) (int64, bool) {
		for _, directory := range directories {
			if info, err := os.Stat(filepath.Join(directory, name)); err == nil && info.Mode().IsRegular() {
				return info.Size(), true
			}
		}
		return 0, false
	}
}

// How many evs processes services.yml runs: its blocks on each of its hosts.
func evsBlocks(vaultHome string, env string) (int, error) {
	config, err := services.LoadServicesConfigFrom(vaultHome, env)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("services.yml: %w", err)
	}
	evs := config.Latest().Services[server.SidecarGateEvs]
	if evs == nil {
		return 0, nil
	}
	return len(evs.Blocks) * len(services.HostsForService(config.Latest(), server.SidecarGateEvs)), nil
}
