package main

// `monitor check-burn --service=<svc>` reads one sidecar service's SLO burn now (SIGNALS.md §30.1;
// OPS-M3-02, D-OPS-9), for build/all's warp_rollout_gate before each rollout wave. It prints a line for each
// objective, or for the dns canary where the service is dns or connect, whose blocks run dnsedge (Q-OPS-5; owner
// decision 808), then the service's state, and exits 0 only when that is clear: burning, and unknown (an objective
// with no budget, a service whose row has not joined monitor.yml's sidecar_services, or settings that do not load),
// exit 1, which stops the step as a burn does (plan-OPS-small-readings #11). An operator overrides a stop by naming
// the service in the rollout's ROLLOUT_STOP_OVERRIDE, never here.
//
// With --service=connect, --expected-version=<V> and a --status-url for each connect block to read, the private
// /status of every block behind the NS addresses, it is the dns rollout's stop rule (owner decision 810; QD-1458's
// twelfth answer), which build/all's dns_rollout_stop_check runs before each connect wave after the first and before
// each NS host's signer while DNSEDGE_ROLLOUT=1: every listed block reads ready as connect, at least one of them at
// V; every NS answers over TCP and UDP at one serial, each exchange's fresh signed denial confirmed by some listed
// block; the canary reads clear; and after it the same again, with each exchange's canary TXT fresh and confirmed.
// Only then does it print "connect serving V tcp+udp dns-canary clear", the line the build waits for.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	servermonitor "github.com/urnetwork/server/monitor"
)

// The check behind the command; tests replace it.
type checkBurnFunction func(ctx context.Context, settings servermonitor.SignalSettings, service string) (*servermonitor.SloBurnCheck, error)

// Runs the command on args, which follow check-burn.
func runCheckBurnCommand(ctx context.Context, args []string, stdout io.Writer, loadSettings func() (servermonitor.SignalSettings, error), check checkBurnFunction) error {
	flags := flag.NewFlagSet("check-burn", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	service := flags.String("service", "", "the service whose burn to read, as warp names it")
	expected := flags.String("expected-version", "", "the Warp version some listed connect block must be serving")
	statusUrls := []string{}
	flags.Func("status-url", "the private /status URL of a connect block behind the NS addresses, once for each", func(value string) error {
		if value == "" {
			return errors.New("an empty status URL")
		}
		statusUrls = append(statusUrls, value)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("usage: monitor check-burn --service=<svc>: %w", err)
	}
	rollout := *expected != ""
	if *service == "" || flags.NArg() != 0 || rollout != (0 < len(statusUrls)) || (rollout && *service != dnsRolloutService) {
		return errors.New("usage: monitor check-burn --service=<svc>, or --service=connect --expected-version=<version> --status-url=<url>...")
	}
	settings, err := loadSettings()
	if err != nil {
		fmt.Fprintf(stdout, "%s: %s\n", *service, servermonitor.SloBurnUnknown)
		return fmt.Errorf("%s: %s: the monitor's settings did not load: %w", *service, servermonitor.SloBurnUnknown, err)
	}
	if rollout {
		if err := checkDnsEdgeServing(ctx, settings.DnsCanary, statusUrls, *expected, false); err != nil {
			return err
		}
	}
	result, err := check(ctx, settings, *service)
	if err != nil {
		fmt.Fprintf(stdout, "%s: %s\n", *service, servermonitor.SloBurnUnknown)
		return fmt.Errorf("%s: %s: %w", *service, servermonitor.SloBurnUnknown, err)
	}
	// A drain or rollback during the canary invalidates its evidence.
	if rollout && result.State == servermonitor.SloBurnClear {
		if err := checkDnsEdgeServing(ctx, settings.DnsCanary, statusUrls, *expected, true); err != nil {
			return err
		}
	}
	for _, line := range result.Lines {
		fmt.Fprintf(stdout, "%s %s\n", *service, line)
	}
	fmt.Fprintf(stdout, "%s: %s\n", *service, result.State)
	if result.State != servermonitor.SloBurnClear {
		return fmt.Errorf("%s: %s", *service, result.State)
	}
	if rollout {
		fmt.Fprintf(stdout, "%s serving %s tcp+udp dns-canary clear\n", dnsRolloutService, *expected)
	}
	return nil
}
