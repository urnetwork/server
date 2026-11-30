// `sidecarctl searchsigner migrate` (CSRV-M13-01) on stand-ins for the env: it applies MG-S1 only as the signer's own
// service, with the signer's own role file in the vault, in a binary that links MG-S1, to the env WARP_ENV names, and
// --check applies nothing. The run on the private stack is cmd_searchsigner_migrate_server_test.go's.

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// A run's stand-ins and what they saw.
type searchSignerMigrateTestEnv struct {
	service   string
	serviceOk bool
	roleFile  bool
	linked    bool
	version   int
	applied   int
}

// The command's settings over the stand-ins.
func (self *searchSignerMigrateTestEnv) settings() *searchSignerMigrateCommandSettings {
	settings := defaultSearchSignerMigrateCommandSettings()
	settings.lookupEnv = func(name string) (string, bool) {
		if name != "WARP_SERVICE" {
			return "", false
		}
		return self.service, self.serviceOk
	}
	settings.setEnv = func(name string, value string) error {
		if name != "WARP_SERVICE" {
			return errors.New("set another variable")
		}
		self.service, self.serviceOk = value, true
		return nil
	}
	settings.processEnv = func() (string, error) { return "canary", nil }
	settings.roleFileHeld = func() (bool, error) { return self.roleFile, nil }
	settings.linked = func() bool { return self.linked }
	settings.head = func() int { return 10 }
	settings.version = func(ctx context.Context) (int, error) { return self.version, nil }
	settings.apply = func(ctx context.Context) (int, error) {
		self.applied += 1
		self.version = 10
		return 10, nil
	}
	return settings
}

// Runs the command line on the stand-ins: its exit code, its output and its errors.
func (self *searchSignerMigrateTestEnv) run(args ...string) (int, string, string) {
	settings := self.settings()
	commands := newSidecarctlCommandSet()
	registered, _ := sidecarctlCommands.find([]string{"searchsigner", "migrate"})
	command := *registered
	command.run = func(args []string, out io.Writer) error {
		return runSearchSignerMigrateWithSettings(args, settings, out)
	}
	commands.add(&command)
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	code := commands.run(args, stdout, stderr)
	return code, stdout.String(), stderr.String()
}

// The signer's role file, MG-S1 linked, the env named twice: MG-S1 brought to its head, as the signer's service.
func TestSearchSignerMigrateAppliesAsTheSignersService(t *testing.T) {
	env := &searchSignerMigrateTestEnv{roleFile: true, linked: true, version: 3}
	code, out, errOut := env.run("searchsigner", "migrate", "canary")
	if code != 0 || env.applied != 1 || !strings.Contains(out, "version 3 to 10 of 10") {
		t.Fatalf("exit %d, applied %d, %q %q", code, env.applied, out, errOut)
	}
	if env.service != "searchsigner" {
		t.Fatalf("ran as %q", env.service)
	}
	// already searchsigner: the same
	again := &searchSignerMigrateTestEnv{service: "searchsigner", serviceOk: true, roleFile: true, linked: true}
	if code, _, errOut := again.run("searchsigner", "migrate", "canary"); code != 0 || again.applied != 1 {
		t.Fatalf("as searchsigner already: exit %d %q", code, errOut)
	}
}

// --check says the version and the head and applies nothing.
func TestSearchSignerMigrateCheckAppliesNothing(t *testing.T) {
	env := &searchSignerMigrateTestEnv{roleFile: true, linked: true, version: 7}
	code, out, errOut := env.run("searchsigner", "migrate", "canary", "--check")
	if code != 0 || env.applied != 0 || !strings.Contains(out, "version 7 of 10") {
		t.Fatalf("exit %d, applied %d, %q %q", code, env.applied, out, errOut)
	}
}

// Every refusal applies nothing: another env than WARP_ENV's, another service, no role file of the signer's (the pool
// would read the platform's pg.yml), a binary that links no MG-S1; and a command line it cannot take exits 2.
func TestSearchSignerMigrateRefusesWithNothingApplied(t *testing.T) {
	for _, refused := range []struct {
		name string
		env  *searchSignerMigrateTestEnv
		args []string
		code int
		says string
	}{
		{name: "another env", env: &searchSignerMigrateTestEnv{roleFile: true, linked: true}, args: []string{"main"}, code: 1, says: "WARP_ENV"},
		{name: "another service", env: &searchSignerMigrateTestEnv{service: "api", serviceOk: true, roleFile: true, linked: true}, args: []string{"canary"}, code: 1, says: "WARP_SERVICE is api"},
		{name: "no role file", env: &searchSignerMigrateTestEnv{linked: true}, args: []string{"canary"}, code: 1, says: "pg-searchsigner.yml"},
		{name: "no MG-S1", env: &searchSignerMigrateTestEnv{roleFile: true}, args: []string{"canary"}, code: 1, says: "links no MG-S1"},
		{name: "no env", env: &searchSignerMigrateTestEnv{roleFile: true, linked: true}, args: []string{}, code: 2, says: "one env"},
		{name: "two envs", env: &searchSignerMigrateTestEnv{roleFile: true, linked: true}, args: []string{"canary", "main"}, code: 2, says: "one env"},
	} {
		code, _, errOut := refused.env.run(append([]string{"searchsigner", "migrate"}, refused.args...)...)
		if code != refused.code || refused.env.applied != 0 || !strings.Contains(errOut, refused.says) {
			t.Errorf("%s: exit %d, applied %d, %q", refused.name, code, refused.env.applied, errOut)
		}
	}
}
