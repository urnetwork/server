// `sidecarctl searchsigner migrate <env> [--check]` (CSRV-M13-01; DESIGN-COMPUTE §14.4's MG-S1, §14.2;
// compute-plan-searchsigner-migrations, QD-1375): applies MG-S1, the search signer's own migration list, to the
// signer's own database, which `bringyourctl db migrate` never reaches, since server's migrations slice never holds
// MG-S1 and its runner applies one list to one database.
//
// The command runs as the signer's own service: it takes WARP_SERVICE=searchsigner (setting it where nothing is set,
// refusing another), so server's main pool connects with the signer's own role file, pg-searchsigner.yml (QD-992), and
// it refuses to run where the env's vault holds no such file, since the pool would then fall back to the platform's
// pg.yml. server.ApplySearchSignerDbMigrations refuses a database that holds server's migration_audit as well, so a
// role file that names the platform's database applies nothing either. The operator names the env twice, as the
// compute commands ask: <env> must be the one WARP_ENV names. --check says the database's version and the head and applies
// nothing. The signer's block stays unready until its database is at the head.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/urnetwork/server"
)

// The service the command runs as, whose role file names the signer's database: identifiers.
const (
	searchSignerMigrateService      = "searchsigner"
	searchSignerMigrateRoleFileName = "pg-searchsigner.yml"
)

// The command's registration. It is the only change to the binary it needs.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "searchsigner migrate",
		usage:   "<env> [--check]",
		summary: "Apply MG-S1, the search signer's own tables, to its own database in the env WARP_ENV names (pg-searchsigner.yml), never the platform's; --check says the version and applies nothing.",
		run:     runSearchSignerMigrate,
	})
}

// How a run reaches its env. Tests replace each.
type searchSignerMigrateCommandSettings struct {
	// Bounds the whole run, every step and its lock waits: 10 minutes.
	timeout time.Duration
	// WARP_SERVICE, read and set.
	lookupEnv func(name string) (string, bool)
	setEnv    func(name string, value string) error
	// WARP_ENV's env.
	processEnv func() (string, error)
	// Whether the env's vault holds the signer's role file.
	roleFileHeld func() (bool, error)
	// Whether this binary links MG-S1, and its head.
	linked func() bool
	head   func() int
	// The database's version, and the run that brings it to the head.
	version func(ctx context.Context) (int, error)
	apply   func(ctx context.Context) (int, error)
}

// The env's own, through server's packages.
func defaultSearchSignerMigrateCommandSettings() *searchSignerMigrateCommandSettings {
	return &searchSignerMigrateCommandSettings{
		timeout:    10 * time.Minute,
		lookupEnv:  os.LookupEnv,
		setEnv:     os.Setenv,
		processEnv: sidecarctlProcessEnv,
		roleFileHeld: func() (bool, error) {
			_, err := server.Vault.SimpleResource(searchSignerMigrateRoleFileName)
			switch {
			case err == nil:
				return true, nil
			case errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable):
				return false, nil
			}
			return false, fmt.Errorf("the vault's %s could not be read: %w", searchSignerMigrateRoleFileName, err)
		},
		linked:  server.SidecarMgS1Linked,
		head:    server.SearchSignerMigrationCount,
		version: server.SearchSignerDbVersion,
		apply: func(ctx context.Context) (int, error) {
			return server.ApplySearchSignerDbMigrations(ctx, nil)
		},
	}
}

// The command as the binary runs it, on the env's own stores.
func runSearchSignerMigrate(args []string, out io.Writer) error {
	return runSearchSignerMigrateWithSettings(args, defaultSearchSignerMigrateCommandSettings(), out)
}

// The command under settings: the refusals first, each before anything is read or written, then the check or the run.
func runSearchSignerMigrateWithSettings(args []string, settings *searchSignerMigrateCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("searchsigner migrate", flag.ContinueOnError)
	check := flags.Bool("check", false, "say the version and apply nothing")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return sidecarctlUsageErrorf("searchsigner migrate takes one env")
	}
	env := positionals[0]
	if err := settings.enter(env); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()
	return sidecarctlServerCall(func() error {
		before, err := settings.version(ctx)
		if err != nil {
			return err
		}
		if *check {
			fmt.Fprintf(out, "MG-S1 in %s's signer database: version %d of %d\n", env, before, settings.head())
			return nil
		}
		after, err := settings.apply(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "MG-S1 in %s's signer database: version %d to %d of %d\n", env, before, after, settings.head())
		return nil
	})
}

// Enters env's signer database for a command: refuses, with nothing read or written, an env that isn't WARP_ENV's,
// another service's run, a vault without the signer's own role file, whose pool would reach the platform's database, and
// a binary without MG-S1.
func (self *searchSignerMigrateCommandSettings) enter(env string) error {
	processEnv, err := self.processEnv()
	if err != nil {
		return err
	}
	if env != processEnv {
		return fmt.Errorf("the env named, %s, is not the one WARP_ENV names, %s: nothing was changed", env, processEnv)
	}
	if service, ok := self.lookupEnv("WARP_SERVICE"); ok && service != "" && service != searchSignerMigrateService {
		return fmt.Errorf("WARP_SERVICE is %s, and the signer's database is reached as its own service, %s, whose role names it", service, searchSignerMigrateService)
	}
	if err := self.setEnv("WARP_SERVICE", searchSignerMigrateService); err != nil {
		return err
	}
	held, err := self.roleFileHeld()
	if err != nil {
		return err
	}
	if !held {
		return fmt.Errorf("the vault holds no %s, so the pool would connect with the platform's pg.yml and not reach the signer's own database: nothing was changed", searchSignerMigrateRoleFileName)
	}
	if !self.linked() {
		return errors.New("this binary links no MG-S1")
	}
	return nil
}
