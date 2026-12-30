// Which early access programs take requests: config/<env>/early_access.yml.
// Read once per process, so a change reaches a process at its next start.
//
//	programs:
//	  sidecar:            # the beta of Burner and Bot
//	    mode: dry_run     # off, or dry_run: takes requests and lets nobody in
//
// It fails closed. Without the file, with a file that does not parse or has a
// key it does not know, no program takes requests, and one program set wrongly
// is left out alone. Each problem is logged.
package model

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
)

const EarlyAccessConfigFileName = "early_access.yml"

// The beta of Burner and Bot.
const EarlyAccessProgramSidecar = "sidecar"

// A program's modes. There is none yet that lets anybody in.
const (
	EarlyAccessModeOff    = "off"
	EarlyAccessModeDryRun = "dry_run"
)

// A program's key, at most as long as network_early_access's column.
var earlyAccessProgramPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

type earlyAccessYaml struct {
	Programs map[string]*earlyAccessProgramYaml `yaml:"programs"`
}

type earlyAccessProgramYaml struct {
	Mode string `yaml:"mode"`
}

// The programs of one file. Immutable once parsed; nil and the zero value have
// none.
type EarlyAccessConfig struct {
	programModes map[string]string
}

// Whether the program takes requests.
func (self *EarlyAccessConfig) Open(program string) bool {
	return self != nil && self.programModes[program] == EarlyAccessModeDryRun
}

// The programs that check out, and an error that names every problem. Empty
// data has no program and no problem.
func ParseEarlyAccessConfig(data []byte) (*EarlyAccessConfig, error) {
	config := &EarlyAccessConfig{programModes: map[string]string{}}
	file := &earlyAccessYaml{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(file); errors.Is(err, io.EOF) {
		return config, nil
	} else if err != nil {
		return config, fmt.Errorf("%s: %w", EarlyAccessConfigFileName, err)
	}
	problems := []error{}
	for _, program := range slices.Sorted(maps.Keys(file.Programs)) {
		programYaml := file.Programs[program]
		switch {
		case !earlyAccessProgramPattern.MatchString(program):
			problems = append(problems, fmt.Errorf("%s: %q is no program key", EarlyAccessConfigFileName, program))
		case programYaml == nil || programYaml.Mode != EarlyAccessModeOff && programYaml.Mode != EarlyAccessModeDryRun:
			problems = append(problems, fmt.Errorf("%s: the mode of %q is neither off nor dry_run", EarlyAccessConfigFileName, program))
		default:
			config.programModes[program] = programYaml.Mode
		}
	}
	return config, errors.Join(problems...)
}

var earlyAccessConfig = sync.OnceValue(func() *EarlyAccessConfig {
	resource, err := server.Config.SimpleResource(EarlyAccessConfigFileName)
	if err != nil {
		glog.Infof("[early_access]no program takes requests. err = %s\n", err)
		return nil
	}
	data, err := resource.BytesE()
	if err != nil {
		glog.Errorf("[early_access]no program takes requests. err = %s\n", err)
		return nil
	}
	config, err := ParseEarlyAccessConfig(data)
	if err != nil {
		glog.Errorf("[early_access]left out what is set wrongly. err = %s\n", err)
	}
	return config
})

// A test's config in place of the file's.
var earlyAccessConfigOverride atomic.Pointer[EarlyAccessConfig]

// The process's config.
func EarlyAccess() *EarlyAccessConfig {
	if config := earlyAccessConfigOverride.Load(); config != nil {
		return config
	}
	return earlyAccessConfig()
}

// Has the programs take requests, and no other, until the returned restore.
func Testing_OpenEarlyAccess(programs ...string) func() {
	config := &EarlyAccessConfig{programModes: map[string]string{}}
	for _, program := range programs {
		config.programModes[program] = EarlyAccessModeDryRun
	}
	previous := earlyAccessConfigOverride.Swap(config)
	return func() {
		earlyAccessConfigOverride.Store(previous)
	}
}
