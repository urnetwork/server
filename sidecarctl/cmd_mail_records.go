// `sidecarctl mail-records release <record> <networks>` lets the next pass of the mail records check make the repairs
// its breaker stopped (§15.9.1, §19.8). The page's log line names both, as in `repair_breaker _smtp._tls.TXT 60`: the
// record by its place in a network's zone and its type, and how many networks need it. Run it once the shared fault is
// found, since the repairs write what the set holds now. It releases one kind, for one pass and no more networks than
// it names: with more waiting than that, the fault still spreads and nothing changes.
//
// It reaches the env WARP_ENV names, as `dns restore` does, and refuses with no WARP_ENV. The root is dns.yml's when it
// lists one, and --root otherwise.

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "mail-records release",
		usage:   "<record> <networks> [--root=<root>]",
		summary: "Let the next mail records pass make the repairs its breaker stopped in the env WARP_ENV names, for one record, such as _smtp._tls.TXT, and no more networks than the page counted.",
		run:     runMailRecordsRelease,
	})
}

// One env as the command reaches it.
type mailRecordsEnv struct {
	// the env's name, for what the command prints
	env string
	// the roots dns.yml serves, canonical
	roots []string
	// releases the repairs of kind in root and returns how many networks waited for it
	release func(ctx context.Context, root string, kind string, networks int) (int, error)
}

// How a run reaches its env. Tests replace the env.
type mailRecordsSettings struct {
	// Bounds a run. Non-positive expires at once, so nothing is written.
	timeout time.Duration
	// Opens the env WARP_ENV names.
	openEnv func(ctx context.Context) (*mailRecordsEnv, error)
}

// The settings of a run. A caller changes its own copy.
func defaultMailRecordsSettings() *mailRecordsSettings {
	return &mailRecordsSettings{timeout: 30 * time.Second, openEnv: openServerMailRecordsEnv}
}

// The env as server reaches it: dns.yml through server's config, the checks and the release through model.
func openServerMailRecordsEnv(ctx context.Context) (*mailRecordsEnv, error) {
	env, err := sidecarctlProcessEnv()
	if err != nil {
		return nil, err
	}
	var opened *mailRecordsEnv
	err = sidecarctlServerCall(func() error {
		resource, err := server.Config.SimpleResource("dns.yml")
		if err != nil {
			return fmt.Errorf("dns.yml: %w", err)
		}
		data, err := resource.BytesE()
		if err != nil {
			return fmt.Errorf("dns.yml: %w", err)
		}
		settings, err := dnsservice.LoadDnsSettings(data)
		if err != nil {
			return fmt.Errorf("dns.yml: %w", err)
		}
		opened = &mailRecordsEnv{
			env: env, roots: slices.Clone(settings.Roots),
			release: func(ctx context.Context, root string, kind string, networks int) (int, error) {
				return model.ReleaseMailDnsRepairs(ctx, root, kind, networks, server.NowUtc(), model.DefaultMailDnsSettings())
			},
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return opened, nil
}

// `sidecarctl mail-records release`, against the env as server reaches it.
func runMailRecordsRelease(args []string, out io.Writer) error {
	return runMailRecordsReleaseWithSettings(args, defaultMailRecordsSettings(), out)
}

// Parses the command line and releases the repairs. A refusal changes nothing.
func runMailRecordsReleaseWithSettings(args []string, settings *mailRecordsSettings, out io.Writer) error {
	flags := flag.NewFlagSet("mail-records release", flag.ContinueOnError)
	rootFlag := flags.String("root", "", "")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) != 2 || !slices.Contains(model.MailDnsRepairKinds(), positionals[0]) {
		return sidecarctlUsageErrorf("want a record and a count of networks as the page's log line gives them, got %q", positionals)
	}
	kind := positionals[0]
	networks, err := strconv.Atoi(positionals[1])
	if err != nil || networks <= 0 {
		return sidecarctlUsageErrorf("%q is no count of networks", positionals[1])
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("the run's %v bound passed: %w", settings.timeout, err)
	}
	env, err := settings.openEnv(ctx)
	if err != nil {
		return fmt.Errorf("%s was not released: %w", kind, err)
	}
	root, err := dnsYmlRoot(env.roots, *rootFlag)
	if err != nil {
		return err
	}
	var waiting int
	if err := sidecarctlServerCall(func() error {
		var err error
		waiting, err = env.release(ctx, root, kind, networks)
		return err
	}); err != nil {
		return fmt.Errorf("%s was not released for %s in %s: %w", kind, root, env.env, err)
	}
	fmt.Fprintf(out, "%s is released for %s in %s: the next pass repairs the %d networks that wait for it, in its batches; `[maildns] repair_breaker %s` in taskworker's log means more needed it\n", kind, root, env.env, waiting, kind)
	return nil
}
