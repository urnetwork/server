// The early access programs' config (config/<env>/early_access.yml; mmm
// SIDECAR-BETA.md §3, its HANDOFF.md §4.2). Like onboarding.yml and
// reengagement.yml it is data shipped by config injection and read once per
// process, so a change reaches a process at its next start. It is optional:
// without the file there is no program, so the early access routes refuse and
// the plan carries no early_access field.
//
//	programs:
//	  sidecar:
//	    mode: dry_run            # off | dry_run | on; only the owner sets on
//	    daily_admit: 25
//	    random_share_bps: 1000
//	    max_members: 9000
//	    run_at_utc: "15:00"
//	    platforms: [ios, macos, android]
//	    links:
//	      testflight: https://testflight.apple.com/join/...
//	      play: https://play.google.com/apps/testing/...
//
// Only after the final readout and retirement of this beta, the operator
// may explicitly record final_readout_utc for sidecar in mode off. Never
// infer a readout from a pause, a run, a request or the act of closing.
//
// Every figure here is the program's setting, read from the parsed instance;
// nothing has a default but zero. The file fails closed. A key it does not
// know, or YAML that does not parse, leaves every program absent. A program
// whose key is not a lower-case identifier, whose mode is not one of the three,
// whose figure is out of range, whose run time is not HH:MM, whose platform is
// unknown or named twice, or whose link is not an https URL is absent, and the
// rest stand. Each problem is logged. The pause is not here: it is a database
// switch (early_access_state, EarlyAccessPause), so it takes effect within a
// minute without a publish.
//
// A program's links go only to its admitted members (the plan's work); the
// TestFlight link never reaches public output (HANDOFF.md §4.5).
package model

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server"
)

// The config file's name under config/<env>.
const EarlyAccessConfigFileName = "early_access.yml"

// A program's modes. Off accepts no request and runs nothing; dry run
// accepts requests and the daily job records what it would admit, admitting no
// one; on admits.
const (
	EarlyAccessModeOff    = "off"
	EarlyAccessModeDryRun = "dry_run"
	EarlyAccessModeOn     = "on"
)

// The platforms a program may have beta links for, and the link each reads
// (HANDOFF.md §4.2; spec §9: iPhone, iPad and Mac through TestFlight, Android
// through Play testing, the desktop apps through a desktop link if one ships).
const (
	EarlyAccessPlatformIos     = "ios"
	EarlyAccessPlatformMacos   = "macos"
	EarlyAccessPlatformAndroid = "android"
	EarlyAccessPlatformWindows = "windows"
	EarlyAccessPlatformLinux   = "linux"
)

// The program the Burner and Bot beta runs under.
const EarlyAccessProgramSidecar = "sidecar"

// The basis points of a whole: random_share_bps is a share of daily_admit in
// these units.
const earlyAccessBasisPointsWhole = 10000

// A program key: lower-case letters, digits and underscores, starting with a
// letter. Its length bound is EarlyAccessSettings.ProgramMaxLength.
var earlyAccessProgramPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Decode only the program map at the document root.
type earlyAccessYaml struct {
	Programs map[string]*earlyAccessProgramYaml `yaml:"programs"`
}

// Keep the unvalidated file values separate from the runtime settings.
type earlyAccessProgramYaml struct {
	FinalReadoutUtc *string              `yaml:"final_readout_utc"`
	Mode            string               `yaml:"mode"`
	DailyAdmit      int                  `yaml:"daily_admit"`
	RandomShareBps  int                  `yaml:"random_share_bps"`
	MaxMembers      int                  `yaml:"max_members"`
	RunAtUtc        string               `yaml:"run_at_utc"`
	Platforms       []string             `yaml:"platforms"`
	Links           earlyAccessLinksYaml `yaml:"links"`
}

// The optional member links accepted by the config reader.
type earlyAccessLinksYaml struct {
	Testflight string `yaml:"testflight"`
	Play       string `yaml:"play"`
	Desktop    string `yaml:"desktop"`
}

// A program's beta links, each an https URL or empty when the program has
// none for it.
type EarlyAccessLinks struct {
	Testflight string `json:"testflight,omitempty"`
	Play       string `json:"play,omitempty"`
	Desktop    string `json:"desktop,omitempty"`
}

// One program as the file sets it, checked. Immutable once parsed.
type EarlyAccessProgramConfig struct {
	// A zero value never authorizes retirement. Keep this event private
	// to the trusted config reader and the independent retention worker.
	finalReadoutUtc time.Time
	Program         string
	// off, dry_run or on (EarlyAccessMode*)
	Mode string
	// people the daily job admits a day; zero admits no one
	DailyAdmit int
	// the share of each day's admissions drawn at random rather than by
	// request order, in basis points of DailyAdmit (0 to 10000)
	RandomShareBps int
	// admitted members at most; the daily job stops at it, and zero admits no
	// one
	MaxMembers int
	// when the daily job runs, as the time after 00:00 UTC
	RunAtUtc time.Duration
	// the platforms with beta links, in the file's order
	Platforms []string
	Links     EarlyAccessLinks
	// SHA-256 in hex over the checked values (Digest)
	digest string
}

// Whether the program takes requests: dry run or on.
func (self *EarlyAccessProgramConfig) Open() bool {
	return self.Mode == EarlyAccessModeDryRun || self.Mode == EarlyAccessModeOn
}

// Whether the daily job admits anyone: on alone. In dry run it records counts.
func (self *EarlyAccessProgramConfig) Admits() bool {
	return self.Mode == EarlyAccessModeOn
}

// SHA-256 in hex over the program's checked values in a fixed encoding, which a
// run row records (early_access_run.config_digest), so a day's counts can be
// read against the config they ran with.
func (self *EarlyAccessProgramConfig) Digest() string {
	return self.digest
}

// Every program the file sets, checked. Immutable once parsed; the zero
// value, and the parse of an absent file, has no program.
type EarlyAccessConfig struct {
	programs map[string]*EarlyAccessProgramConfig
}

// The program's config, or nil when the file does not set it or sets it
// wrongly.
func (self *EarlyAccessConfig) Program(program string) *EarlyAccessProgramConfig {
	if self == nil {
		return nil
	}
	return self.programs[program]
}

// The programs the file sets, sorted.
func (self *EarlyAccessConfig) Programs() []string {
	if self == nil {
		return []string{}
	}
	programs := []string{}
	for program := range self.programs {
		programs = append(programs, program)
	}
	sort.Strings(programs)
	return programs
}

// Parses early_access.yml. The answer holds every program that checks out,
// and the error names each problem: the whole file when it does not decode
// (then no program), or each program left out. Empty data sets no program and
// is no error. The config repo's test of each environment's file calls this.
func ParseEarlyAccessConfig(data []byte, settings *EarlyAccessSettings) (*EarlyAccessConfig, error) {
	config := &EarlyAccessConfig{
		programs: map[string]*EarlyAccessProgramConfig{},
	}
	file := &earlyAccessYaml{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(file); err != nil {
		if errors.Is(err, io.EOF) {
			return config, nil
		}
		return config, fmt.Errorf("%s: %w", EarlyAccessConfigFileName, err)
	}
	problems := []error{}
	for _, program := range slices.Sorted(maps.Keys(file.Programs)) {
		programConfig, err := parseEarlyAccessProgram(program, file.Programs[program], settings)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: program %q: %w", EarlyAccessConfigFileName, program, err))
			continue
		}
		config.programs[program] = programConfig
	}
	if sidecar := config.Program(EarlyAccessProgramSidecar); sidecar != nil && !sidecar.finalReadoutUtc.IsZero() {
		var extra any
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			delete(config.programs, EarlyAccessProgramSidecar)
			problems = append(problems, errors.New("early access: readout requires one configuration document"))
		}
	}
	return config, errors.Join(problems...)
}

// Validate one program before computing the digest used for confirmation.
func parseEarlyAccessProgram(program string, programYaml *earlyAccessProgramYaml, settings *EarlyAccessSettings) (*EarlyAccessProgramConfig, error) {
	if !earlyAccessProgramPattern.MatchString(program) || settings.ProgramMaxLength < len(program) {
		return nil, fmt.Errorf("the key is not a lower-case identifier of at most %d characters", settings.ProgramMaxLength)
	}
	if programYaml == nil {
		return nil, errors.New("the program sets nothing")
	}
	switch programYaml.Mode {
	case EarlyAccessModeOff, EarlyAccessModeDryRun, EarlyAccessModeOn:
	default:
		return nil, fmt.Errorf("mode %q is none of off, dry_run and on", programYaml.Mode)
	}
	if programYaml.DailyAdmit < 0 {
		return nil, fmt.Errorf("daily_admit %d is negative", programYaml.DailyAdmit)
	}
	if programYaml.RandomShareBps < 0 || earlyAccessBasisPointsWhole < programYaml.RandomShareBps {
		return nil, fmt.Errorf("random_share_bps %d is outside 0 to %d", programYaml.RandomShareBps, earlyAccessBasisPointsWhole)
	}
	if programYaml.MaxMembers < 0 {
		return nil, fmt.Errorf("max_members %d is negative", programYaml.MaxMembers)
	}
	runAt, err := time.Parse("15:04", programYaml.RunAtUtc)
	if err != nil {
		return nil, fmt.Errorf("run_at_utc %q is not HH:MM", programYaml.RunAtUtc)
	}
	platforms := []string{}
	for _, platform := range programYaml.Platforms {
		switch platform {
		case EarlyAccessPlatformIos, EarlyAccessPlatformMacos, EarlyAccessPlatformAndroid, EarlyAccessPlatformWindows, EarlyAccessPlatformLinux:
		default:
			return nil, fmt.Errorf("platform %q is unknown", platform)
		}
		if slices.Contains(platforms, platform) {
			return nil, fmt.Errorf("platform %q is named twice", platform)
		}
		platforms = append(platforms, platform)
	}
	links := EarlyAccessLinks{
		Testflight: strings.TrimSpace(programYaml.Links.Testflight),
		Play:       strings.TrimSpace(programYaml.Links.Play),
		Desktop:    strings.TrimSpace(programYaml.Links.Desktop),
	}
	for _, link := range []struct{ name, value string }{
		{name: "testflight", value: links.Testflight},
		{name: "play", value: links.Play},
		{name: "desktop", value: links.Desktop},
	} {
		if link.value == "" {
			continue
		}
		parsed, err := url.Parse(link.value)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
			return nil, fmt.Errorf("links.%s is not an https URL", link.name)
		}
	}
	var readout time.Time
	if value := programYaml.FinalReadoutUtc; value != nil {
		if program != EarlyAccessProgramSidecar || programYaml.Mode != EarlyAccessModeOff {
			return nil, errors.New("final_readout_utc requires the closed sidecar beta")
		}
		parsed, err := time.Parse(time.RFC3339, *value)
		if err != nil || parsed.IsZero() || parsed.Year() < 1 || parsed.UTC().Format(time.RFC3339) != *value ||
			parsed.Add(DefaultEarlyAccessSettings().ReadoutRetention).Year() > 9999 {
			return nil, errors.New("final_readout_utc must be a UTC date and time in whole seconds ending in Z")
		}
		readout = parsed.UTC()
	}
	programConfig := &EarlyAccessProgramConfig{
		finalReadoutUtc: readout,
		Program:         program,
		Mode:            programYaml.Mode,
		DailyAdmit:      programYaml.DailyAdmit,
		RandomShareBps:  programYaml.RandomShareBps,
		MaxMembers:      programYaml.MaxMembers,
		RunAtUtc:        time.Duration(runAt.Hour())*time.Hour + time.Duration(runAt.Minute())*time.Minute,
		Platforms:       platforms,
		Links:           links,
	}
	// the digest's encoding: the checked values under fixed names, in a fixed
	// order (encoding/json writes struct fields in declaration order)
	encoded, err := json.Marshal(struct {
		Program         string           `json:"program"`
		Mode            string           `json:"mode"`
		DailyAdmit      int              `json:"daily_admit"`
		RandomShareBps  int              `json:"random_share_bps"`
		MaxMembers      int              `json:"max_members"`
		RunAtUtc        string           `json:"run_at_utc"`
		Platforms       []string         `json:"platforms"`
		Links           EarlyAccessLinks `json:"links"`
		FinalReadoutUtc *string          `json:"final_readout_utc,omitempty"`
	}{
		Program:         programConfig.Program,
		Mode:            programConfig.Mode,
		DailyAdmit:      programConfig.DailyAdmit,
		RandomShareBps:  programConfig.RandomShareBps,
		MaxMembers:      programConfig.MaxMembers,
		RunAtUtc:        runAt.Format("15:04"),
		Platforms:       programConfig.Platforms,
		Links:           programConfig.Links,
		FinalReadoutUtc: programYaml.FinalReadoutUtc,
	})
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(encoded)
	programConfig.digest = hex.EncodeToString(digest[:])
	return programConfig, nil
}

// Reads and parses the file through read, logging each problem. A file that
// cannot be read is absent: no program.
func loadEarlyAccessConfig(read func() ([]byte, error), settings *EarlyAccessSettings) *EarlyAccessConfig {
	data, err := read()
	if err != nil {
		settings.logger().Infof("[early_access] %s is absent: %v", EarlyAccessConfigFileName, err)
		return &EarlyAccessConfig{programs: map[string]*EarlyAccessProgramConfig{}}
	}
	config, err := ParseEarlyAccessConfig(data, settings)
	if err != nil {
		settings.logger().Errorf("[early_access] skipped invalid programs in %s: %v", EarlyAccessConfigFileName, err)
	}
	return config
}

// The file through the process's config resolver.
func readEarlyAccessConfigFile() ([]byte, error) {
	resource, err := server.Config.SimpleResource(EarlyAccessConfigFileName)
	if err != nil {
		return nil, err
	}
	return resource.BytesE()
}

var earlyAccessConfig = sync.OnceValue(func() *EarlyAccessConfig {
	return loadEarlyAccessConfig(readEarlyAccessConfigFile, DefaultEarlyAccessSettings())
})

var earlyAccessConfigOverride atomic.Pointer[EarlyAccessConfig]

// The parsed config, read once per process.
func EarlyAccess() *EarlyAccessConfig {
	if config := earlyAccessConfigOverride.Load(); config != nil {
		return config
	}
	return earlyAccessConfig()
}

// Makes EarlyAccess() answer config until the returned function restores the
// previous answer. For tests of the routes, plan and job, which no
// early_access.yml reaches.
func Testing_SetEarlyAccessConfig(config *EarlyAccessConfig) func() {
	previous := earlyAccessConfigOverride.Swap(config)
	return func() {
		earlyAccessConfigOverride.Store(previous)
	}
}
