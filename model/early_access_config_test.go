package model

// The early_access.yml reader (early_access_config.go): absent, off, dry run
// and on, each refusal, the digest, and the read through the config resolver.

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A file in handoff §4.2's shape with mode set, its links synthetic.
func earlyAccessTestConfigYaml(mode string) string {
	return `
programs:
  sidecar:
    mode: ` + mode + `
    daily_admit: 25
    random_share_bps: 1000
    max_members: 9000
    run_at_utc: "15:00"
    platforms: [ios, macos, android]
    links:
      testflight: https://testflight.example/join/synthetic
      play: https://play.example/apps/testing/synthetic
`
}

// Without the file there is no program, so nothing is open and nothing admits.
func TestEarlyAccessConfigAbsentHasNoProgram(t *testing.T) {
	config := loadEarlyAccessConfig(func() ([]byte, error) {
		return nil, fs.ErrNotExist
	}, DefaultEarlyAccessSettings())
	connect.AssertEqual(t, config.Programs(), []string{})
	if config.Program(EarlyAccessProgramSidecar) != nil {
		t.Fatal("an absent file set the sidecar program")
	}
	var unset *EarlyAccessConfig
	if unset.Program(EarlyAccessProgramSidecar) != nil || len(unset.Programs()) != 0 {
		t.Fatal("the nil config set a program")
	}
	// an empty file is no program and no problem
	config, err := ParseEarlyAccessConfig([]byte{}, DefaultEarlyAccessSettings())
	if err != nil || len(config.Programs()) != 0 {
		t.Fatalf("an empty file = %v, %v", config.Programs(), err)
	}
}

// Off sets the program but takes no request; dry run takes requests and
// admits no one; on admits. Every figure is the file's.
func TestEarlyAccessConfigModes(t *testing.T) {
	for _, c := range []struct {
		mode   string
		open   bool
		admits bool
	}{
		{mode: EarlyAccessModeOff, open: false, admits: false},
		{mode: EarlyAccessModeDryRun, open: true, admits: false},
		{mode: EarlyAccessModeOn, open: true, admits: true},
	} {
		config, err := ParseEarlyAccessConfig([]byte(earlyAccessTestConfigYaml(c.mode)), DefaultEarlyAccessSettings())
		if err != nil {
			t.Fatalf("mode %s: %v", c.mode, err)
		}
		program := config.Program(EarlyAccessProgramSidecar)
		if program == nil {
			t.Fatalf("mode %s set no program", c.mode)
		}
		connect.AssertEqual(t, program.Program, EarlyAccessProgramSidecar)
		connect.AssertEqual(t, program.Mode, c.mode)
		connect.AssertEqual(t, program.Open(), c.open)
		connect.AssertEqual(t, program.Admits(), c.admits)
		connect.AssertEqual(t, program.DailyAdmit, 25)
		connect.AssertEqual(t, program.RandomShareBps, 1000)
		connect.AssertEqual(t, program.MaxMembers, 9000)
		connect.AssertEqual(t, program.RunAtUtc, 15*time.Hour)
		connect.AssertEqual(t, program.Platforms, []string{EarlyAccessPlatformIos, EarlyAccessPlatformMacos, EarlyAccessPlatformAndroid})
		connect.AssertEqual(t, program.Links, EarlyAccessLinks{
			Testflight: "https://testflight.example/join/synthetic",
			Play:       "https://play.example/apps/testing/synthetic",
		})
		connect.AssertEqual(t, config.Programs(), []string{EarlyAccessProgramSidecar})
		if len(program.Digest()) != 64 {
			t.Fatalf("mode %s digest %q is not SHA-256 in hex", c.mode, program.Digest())
		}
	}
}

// The digest is the same for the same values however the file is laid out,
// and changes with any value.
func TestEarlyAccessConfigDigestFollowsTheValues(t *testing.T) {
	parse := func(text string) string {
		config, err := ParseEarlyAccessConfig([]byte(text), DefaultEarlyAccessSettings())
		if err != nil {
			t.Fatal(err)
		}
		return config.Program(EarlyAccessProgramSidecar).Digest()
	}
	base := parse(earlyAccessTestConfigYaml(EarlyAccessModeDryRun))
	reordered := parse(`
programs:
  sidecar:
    links: {play: "https://play.example/apps/testing/synthetic", testflight: "https://testflight.example/join/synthetic"}
    run_at_utc: "15:00"
    max_members: 9000
    random_share_bps: 1000
    daily_admit: 25
    platforms: [ios, macos, android]
    mode: dry_run
`)
	connect.AssertEqual(t, reordered, base)
	for _, change := range []struct{ from, to string }{
		{from: "mode: dry_run", to: "mode: on"},
		{from: "daily_admit: 25", to: "daily_admit: 26"},
		{from: "random_share_bps: 1000", to: "random_share_bps: 999"},
		{from: "max_members: 9000", to: "max_members: 8999"},
		{from: `"15:00"`, to: `"15:01"`},
		{from: "[ios, macos, android]", to: "[ios, android]"},
		{from: "join/synthetic", to: "join/other"},
	} {
		changed := parse(strings.Replace(earlyAccessTestConfigYaml(EarlyAccessModeDryRun), change.from, change.to, 1))
		if changed == base {
			t.Errorf("%q to %q left the digest as it was", change.from, change.to)
		}
	}
}

// A program set wrongly is absent and named in the error; the others stand.
// A key the file does not know leaves every program absent.
func TestEarlyAccessConfigRefusesWhatItDoesNotKnow(t *testing.T) {
	settings := DefaultEarlyAccessSettings()
	base := earlyAccessTestConfigYaml(EarlyAccessModeDryRun)
	for _, change := range []struct{ name, from, to string }{
		{name: "unknown mode", from: "mode: dry_run", to: "mode: open"},
		{name: "no mode", from: "mode: dry_run", to: ""},
		{name: "negative daily_admit", from: "daily_admit: 25", to: "daily_admit: -1"},
		{name: "random share past the whole", from: "random_share_bps: 1000", to: "random_share_bps: 10001"},
		{name: "negative random share", from: "random_share_bps: 1000", to: "random_share_bps: -1"},
		{name: "negative max_members", from: "max_members: 9000", to: "max_members: -1"},
		{name: "run time not HH:MM", from: `"15:00"`, to: `"3pm"`},
		{name: "run time past the day", from: `"15:00"`, to: `"24:00"`},
		{name: "unknown platform", from: "[ios, macos, android]", to: "[ios, tvos]"},
		{name: "platform named twice", from: "[ios, macos, android]", to: "[ios, ios]"},
		{name: "link not https", from: "https://testflight.example", to: "http://testflight.example"},
		{name: "link with a user", from: "https://play.example", to: "https://user@play.example"},
		{name: "program key not an identifier", from: "  sidecar:", to: "  Sidecar:"},
		{name: "program key too long", from: "  sidecar:", to: "  " + strings.Repeat("s", settings.ProgramMaxLength+1) + ":"},
	} {
		text := strings.Replace(base, change.from, change.to, 1)
		if text == base {
			t.Fatalf("%s: the change did not apply", change.name)
		}
		text += `
  other:
    mode: off
    run_at_utc: "00:00"
`
		config, err := ParseEarlyAccessConfig([]byte(text), settings)
		if err == nil {
			t.Errorf("%s: no error", change.name)
		}
		if config.Program(EarlyAccessProgramSidecar) != nil {
			t.Errorf("%s: the program stands", change.name)
		}
		if config.Program("other") == nil {
			t.Errorf("%s: the program set rightly was dropped too", change.name)
		}
	}
	for _, text := range []string{
		strings.Replace(base, "daily_admit: 25", "daily_admits: 25", 1),
		base + "unknown_top_level: true\n",
		"programs: [sidecar]\n",
		"programs:\n  sidecar: {mode: on\n",
	} {
		config, err := ParseEarlyAccessConfig([]byte(text), settings)
		if err == nil || len(config.Programs()) != 0 {
			t.Errorf("%q = %v, %v; want no program and an error", text, config.Programs(), err)
		}
	}
}

// The process's reader goes through the config resolver, and a file that is
// read and set wrongly opens nothing.
func TestEarlyAccessConfigReadsThroughTheResolver(t *testing.T) {
	pop := server.Config.PushSimpleResource(EarlyAccessConfigFileName, []byte(earlyAccessTestConfigYaml(EarlyAccessModeOn)))
	config := loadEarlyAccessConfig(readEarlyAccessConfigFile, DefaultEarlyAccessSettings())
	pop()
	program := config.Program(EarlyAccessProgramSidecar)
	if program == nil || !program.Admits() {
		t.Fatalf("the pushed file read as %+v", program)
	}

	pop = server.Config.PushSimpleResource(EarlyAccessConfigFileName, []byte("programs: [\n"))
	config = loadEarlyAccessConfig(readEarlyAccessConfigFile, DefaultEarlyAccessSettings())
	pop()
	connect.AssertEqual(t, config.Programs(), []string{})

	config = loadEarlyAccessConfig(func() ([]byte, error) {
		return nil, errors.New("synthetic read failure")
	}, DefaultEarlyAccessSettings())
	connect.AssertEqual(t, config.Programs(), []string{})
}

// The test override answers until it is restored.
func TestEarlyAccessConfigTestOverride(t *testing.T) {
	config, err := ParseEarlyAccessConfig([]byte(earlyAccessTestConfigYaml(EarlyAccessModeDryRun)), DefaultEarlyAccessSettings())
	if err != nil {
		t.Fatal(err)
	}
	restore := Testing_SetEarlyAccessConfig(config)
	if EarlyAccess() != config {
		t.Fatal("the override did not answer")
	}
	restore()
	if EarlyAccess() == config {
		t.Fatal("the override outlived its restore")
	}
}
