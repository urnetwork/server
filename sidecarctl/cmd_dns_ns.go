// `sidecarctl dns ns stop <ns>` and `sidecarctl dns ns start <ns>` are §12.6's runbook for an NS edge, or its
// address, lost for good (owner decisions 418, 808, 810), the NS names staying ns1 and ns2:
//
//  1. `dns ns stop` that NS, so GET /dns/ready and a restore's end stop waiting on it: dns_ns marks it stopped,
//     with a reason, operator by default, and its stopped time (model.SetDnsNameServerStopped);
//  2. name another edge's address in dns.yml, on another host and gateway block than the surviving NS's, once
//     the monitor's lag check reads that edge's blocks current; the dns API block writes that NS's A and AAAA in
//     one journal write at its next start, every block answering the zone already, so nothing moves on the edges;
//  3. `dns ns start` it, which refuses unless every connect block behind that NS's address serves at or above
//     the root's restore_serial, as the blocks' own reports say (dnsservice.NewDnsReportedSoaReader), so an NS
//     leaves stopped only once it serves the zone a restore left (owner decision 418); while the root is
//     restoring it refuses too, since the restore step starts its NS itself once they serve its serial;
//  4. change its glue at the registrar.
//
// Both reach the env WARP_ENV names, as `dns restore` does, and refuse with no WARP_ENV. dns_ns is MG5's: a
// binary that does not link the group refuses with model.ErrDnsUnlinked, changing nothing. The root is dns.yml's
// when it lists one, and --root otherwise; the NS is one dns.yml lists.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/dnshost"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

// The two commands' registrations.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "dns ns stop",
		usage:   "<ns> [--root=<root>] [--reason=<reason>]",
		summary: "Mark an NS dns.yml lists stopped in the env WARP_ENV names (§12.6's runbook for a lost NS): GET /dns/ready and a restore's end stop waiting on it.",
		run:     runDnsNsStop,
	})
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "dns ns start",
		usage:   "<ns> [--root=<root>]",
		summary: "Mark a stopped NS running again in the env WARP_ENV names, once every connect block behind its address serves at or above the root's restore serial.",
		run:     runDnsNsStart,
	})
}

// The reason `dns ns stop` writes when --reason names none.
const dnsNsStopReasonOperator = "operator"

// One env as the commands reach it.
type dnsNsEnv struct {
	// the env's name, for what the commands print
	env string
	// the roots dns.yml serves, canonical, and the NS labels it lists
	roots []string
	ns    []string
	// marks ns of root stopped for reason
	stop func(ctx context.Context, root string, ns string, reason string) error
	// marks ns of root running
	start func(ctx context.Context, root string, ns string) error
	// root's dns_root row
	rootState func(ctx context.Context, root string) (*dnsservice.DnsRootState, error)
	// the least serial every block behind ns serves, or dnsservice.ErrDnsNsSilent
	servedSerial func(ctx context.Context, root string, ns string) (uint64, error)
	// releases what the env holds
	close func()
}

// How a run reaches its env. Tests replace the env.
type dnsNsSettings struct {
	// Bounds a run: a row's write and a hash's read. Non-positive expires at once, so nothing is written.
	timeout time.Duration
	// Opens the env WARP_ENV names.
	openEnv func(ctx context.Context) (*dnsNsEnv, error)
}

// The settings of a run. A caller changes its own copy.
func defaultDnsNsSettings() *dnsNsSettings {
	return &dnsNsSettings{
		timeout: 30 * time.Second,
		openEnv: openServerDnsNsEnv,
	}
}

// The env as server reaches it: dns.yml through server's config, dns_ns and dns_root through model on the env's
// Postgres, and the blocks' reports on its Redis.
func openServerDnsNsEnv(ctx context.Context) (*dnsNsEnv, error) {
	env, err := sidecarctlProcessEnv()
	if err != nil {
		return nil, err
	}
	var opened *dnsNsEnv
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
		reports, err := dnshost.NewEdgeReports(sidecarhost.NewRedis(nil))
		if err != nil {
			return err
		}
		reader := dnsservice.NewDnsReportedSoaReader(reports, settings, nil)
		opened = &dnsNsEnv{
			env:   env,
			roots: slices.Clone(settings.Roots),
			ns:    slices.Clone(settings.Ns),
			stop: func(ctx context.Context, root string, ns string, reason string) error {
				return model.SetDnsNameServerStopped(ctx, root, ns, reason, server.NowUtc())
			},
			start: func(ctx context.Context, root string, ns string) error {
				return model.SetDnsNameServerStopped(ctx, root, ns, "", server.NowUtc())
			},
			rootState:    model.GetDnsRootState,
			servedSerial: reader.ServedSerial,
			close:        func() {},
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return opened, nil
}

// `sidecarctl dns ns stop`, against the env as server reaches it.
func runDnsNsStop(args []string, out io.Writer) error {
	return runDnsNsStopWithSettings(args, defaultDnsNsSettings(), out)
}

// `sidecarctl dns ns start`, against the env as server reaches it.
func runDnsNsStart(args []string, out io.Writer) error {
	return runDnsNsStartWithSettings(args, defaultDnsNsSettings(), out)
}

// Parses an NS command's line: one NS, --root, and --reason where reason is non-nil.
func parseDnsNsArgs(words string, args []string, reason *string) (ns string, rootFlag string, err error) {
	flags := flag.NewFlagSet(words, flag.ContinueOnError)
	rootValue := flags.String("root", "", "")
	if reason != nil {
		flags.StringVar(reason, "reason", dnsNsStopReasonOperator, "")
	}
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return "", "", err
	}
	if len(positionals) != 1 || positionals[0] == "" {
		return "", "", sidecarctlUsageErrorf("want one NS label, got %q", positionals)
	}
	return positionals[0], *rootValue, nil
}

// Opens the env under settings' bound and chooses the root and NS the line names. The caller closes the env.
func openDnsNsEnv(ctx context.Context, settings *dnsNsSettings, ns string, rootFlag string) (*dnsNsEnv, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", fmt.Errorf("the run's %v bound passed: %w", settings.timeout, err)
	}
	env, err := settings.openEnv(ctx)
	if err != nil {
		return nil, "", err
	}
	root, err := dnsYmlRoot(env.roots, rootFlag)
	if err != nil {
		env.close()
		return nil, "", err
	}
	if !slices.Contains(env.ns, ns) {
		env.close()
		return nil, "", sidecarctlUsageErrorf("%s is not an NS dns.yml lists, which are %q", ns, env.ns)
	}
	return env, root, nil
}

// Parses the command line and marks the NS stopped. Only a write the store took prints anything.
func runDnsNsStopWithSettings(args []string, settings *dnsNsSettings, out io.Writer) error {
	reason := ""
	ns, rootFlag, err := parseDnsNsArgs("dns ns stop", args, &reason)
	if err != nil {
		return err
	}
	if reason == "" {
		return sidecarctlUsageErrorf("--reason names no reason")
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()
	env, root, err := openDnsNsEnv(ctx, settings, ns, rootFlag)
	if err != nil {
		var usageErr *sidecarctlUsageError
		if errors.As(err, &usageErr) {
			return err
		}
		return fmt.Errorf("%s was not stopped: %w", ns, err)
	}
	defer env.close()
	if err := sidecarctlServerCall(func() error { return env.stop(ctx, root, ns, reason) }); err != nil {
		return fmt.Errorf("%s was not stopped for %s in %s: %w", ns, root, env.env, err)
	}
	fmt.Fprintf(out, "%s is stopped for %s in %s (%s): GET /dns/ready and a restore's end no longer wait on it; name another edge's address as its glue in dns.yml, then `sidecarctl dns ns start %s` once every block behind that address serves the zone\n", ns, root, env.env, reason, ns)
	return nil
}

// Parses the command line and marks the NS running, once every block behind it serves at or above
// restore_serial. A refusal changes nothing.
func runDnsNsStartWithSettings(args []string, settings *dnsNsSettings, out io.Writer) error {
	ns, rootFlag, err := parseDnsNsArgs("dns ns start", args, nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()
	env, root, err := openDnsNsEnv(ctx, settings, ns, rootFlag)
	if err != nil {
		var usageErr *sidecarctlUsageError
		if errors.As(err, &usageErr) {
			return err
		}
		return fmt.Errorf("%s was not started: %w", ns, err)
	}
	defer env.close()
	var state *dnsservice.DnsRootState
	if err := sidecarctlServerCall(func() error {
		var err error
		state, err = env.rootState(ctx, root)
		return err
	}); err != nil {
		return fmt.Errorf("%s was not started for %s in %s: the root's state did not read: %w", ns, root, env.env, err)
	}
	if state.Restoring {
		return fmt.Errorf("%s was not started for %s in %s: the root is restoring, and the restore step starts its NS once they serve its serial", ns, root, env.env)
	}
	var served uint64
	if err := sidecarctlServerCall(func() error {
		var err error
		served, err = env.servedSerial(ctx, root, ns)
		return err
	}); err != nil {
		return fmt.Errorf("%s was not started for %s in %s: %w", ns, root, env.env, err)
	}
	if served < state.RestoreSerial {
		return fmt.Errorf("%s was not started for %s in %s: a block behind it serves %d, below the restore serial %d", ns, root, env.env, served, state.RestoreSerial)
	}
	if err := sidecarctlServerCall(func() error { return env.start(ctx, root, ns) }); err != nil {
		return fmt.Errorf("%s was not started for %s in %s: %w", ns, root, env.env, err)
	}
	fmt.Fprintf(out, "%s runs for %s in %s: every block behind it serves %d or above, and GET /dns/ready waits on it again; change its glue at the registrar\n", ns, root, env.env, served)
	return nil
}
