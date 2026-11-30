//go:build sidecar_pending

// `sidecarctl searchsigner migrate` against the env as server reaches it (CSRV-M13-01): the private test stack's
// Postgres, where this binary links MG-S1, through .stack/server-test.sh (server's TestEnv, under its WARP_ENV). The
// signer's role file names a database of the test's own that holds no server migration, as the signer's own holds
// none, while the platform's pg.yml names a database that does not exist: the command, run as the signer's service,
// brings MG-S1 to its head through the role file and never reaches pg.yml.

package main

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server"
)

// The run brings the signer's own database to MG-S1's head through its role file, the check then says the head, and
// a run for another env is refused.
func TestSearchSignerMigrateReachesTheSignersOwnDatabase(t *testing.T) {
	if !server.SidecarMgS1Linked() {
		t.Fatal("this binary links no MG-S1: build it under sidecar_pending")
	}
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(tb testing.TB) {
		ctx := context.Background()
		env, err := server.Env()
		if err != nil {
			tb.Fatal(err)
		}
		// the signer's role, naming the test's own database, as the env's vault names the signer's
		role, err := server.Vault.RequireSimpleResource(server.DefaultPgVaultResourceName).BytesE()
		if err != nil {
			tb.Fatal(err)
		}
		popRole := server.Vault.PushSimpleResource(searchSignerMigrateRoleFileName, role)
		// the platform's role, naming a database that does not exist, so a run that read it fails
		platform := map[string]any{}
		if err := yaml.Unmarshal(role, &platform); err != nil {
			tb.Fatal(err)
		}
		platform["db"] = "no_such_platform_database"
		platformYaml, err := yaml.Marshal(platform)
		if err != nil {
			tb.Fatal(err)
		}
		popPlatform := server.Vault.PushSimpleResource(server.DefaultPgVaultResourceName, platformYaml)
		defer func() {
			popPlatform()
			popRole()
			server.PgReset()
		}()
		tb.Setenv("WARP_SERVICE", "")
		server.PgReset()
		settings := defaultSearchSignerMigrateCommandSettings()
		settings.setEnv = func(name string, value string) error {
			tb.Setenv(name, value)
			// the process's pools resolve their role file again, as a fresh sidecarctl process would at its start
			server.PgReset()
			return nil
		}
		run := func(args ...string) (string, error) {
			out := &bytes.Buffer{}
			err := runSearchSignerMigrateWithSettings(args, settings, out)
			return out.String(), err
		}
		head := server.SearchSignerMigrationCount()
		out, err := run(env)
		if err != nil || !strings.Contains(out, "version 0 to "+strconv.Itoa(head)+" of "+strconv.Itoa(head)) {
			tb.Fatalf("the run: %q %v", out, err)
		}
		if version, err := server.SearchSignerDbVersion(ctx); err != nil || version != head {
			tb.Fatalf("the signer's database is at %d of %d: %v", version, head, err)
		}
		out, err = run(env, "--check")
		if err != nil || !strings.Contains(out, "version "+strconv.Itoa(head)+" of "+strconv.Itoa(head)) {
			tb.Fatalf("the check: %q %v", out, err)
		}
		// another env than WARP_ENV's changes nothing
		if _, err := run(env + "-other"); err == nil {
			tb.Fatal("a run for another env was not refused")
		}
	})
}
