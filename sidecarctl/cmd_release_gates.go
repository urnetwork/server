// `sidecarctl release gates` reads the prepared config of an env beside its vault and says in plain words which gates are
// open, what each one still needs and from whom, and why the files may not be sent. It writes the two files that the
// release sends from the prepared one. It reaches no host, sends nothing, and of the vault it opens services.yml alone.

package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/releasegates"
)

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "release gates",
		usage:   "<env> [--live=<sidecar.yml that runs>] [--file=<sidecar.yml>] [--networks=<id>,<id> | --since=<time>] [--close-unmet] [--out=<file>] [--brakes] [--config=<dir>] [--server=<dir>]",
		summary: "Say which of the release's gates are open, what each still needs and from whom, and whether the config may be sent. With --networks it checks the same config for those networks alone, with --since for everybody, since is when ur.io's limited sign-in was on every host, and with --close-unmet without the gates whose need isn't there; --out writes that sidecar.yml. Sends nothing.",
		run:     runReleaseGates,
	})
}

// Reads the flags, and does what releaseGates says.
func runReleaseGates(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("release gates", flag.ContinueOnError)
	places := &releasegates.Places{Now: server.NowUtc()}
	flags.StringVar(&places.LivePath, "live", "", "")
	flags.StringVar(&places.NextPath, "file", "", "")
	flags.StringVar(&places.ConfigHome, "config", "", "")
	serverHome := flags.String("server", ".", "")
	networks := flags.String("networks", "", "")
	closeUnmet := flags.Bool("close-unmet", false, "")
	outPath := flags.String("out", "", "")
	sinceText := flags.String("since", "", "")
	brakes := flags.Bool("brakes", false, "")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return sidecarctlUsageErrorf("want one env")
	}
	places.Env = positionals[0]
	networkIds := []server.Id{}
	for _, text := range strings.Split(*networks, ",") {
		if text = strings.TrimSpace(text); text == "" {
			continue
		}
		networkId, err := server.ParseId(text)
		if err != nil {
			return sidecarctlUsageErrorf("%q is no network id", text)
		}
		networkIds = append(networkIds, networkId)
	}
	if places.VaultHome, err = findWarpVaultHome(); err != nil {
		return err
	}
	if places.ConfigHome == "" {
		places.ConfigHome = filepath.Join(filepath.Dir(places.VaultHome), "config")
	}
	since := time.Time{}
	if *sinceText != "" {
		if since, err = time.Parse(time.RFC3339, *sinceText); err != nil {
			return sidecarctlUsageErrorf("--since is a time like 2027-01-31T12:00:00Z")
		}
		if places.Now.Before(since) || 0 < len(networkIds) {
			return sidecarctlUsageErrorf("--since is a time that has passed, and opens enrollment for everybody, so it goes without --networks")
		}
	}
	places.EnrollmentPath = filepath.Join(*serverHome, "cli", "api", "enrollment.mk")
	return releaseGates(places, networkIds, since, *closeUnmet, *outPath, *brakes, out)
}

// Checks the config as it would be sent, and writes it to outPath, a new file, only where it may be.
func releaseGates(places *releasegates.Places, networkIds []server.Id, since time.Time, closeUnmet bool, outPath string, brakes bool, out io.Writer) error {
	facts, err := releasegates.ReadFacts(places)
	if err != nil {
		return err
	}
	path := places.NextPath
	if path == "" {
		path = filepath.Join(places.ConfigHome, places.Env, releasegates.SidecarFile)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := string(data)
	// the facts with another sidecar.yml in the place of the file's own
	reread := func() error {
		next, err := releasegates.ParseSidecar([]byte(text))
		if err != nil {
			return err
		}
		facts.Next, facts.Percents, facts.Keys, facts.FileClusters, facts.Previewed = next.Next, next.Percents, next.Keys, next.FileClusters, next.Previewed
		return nil
	}
	if 0 < len(networkIds) {
		if text, err = releasegates.ForNetworks(text, networkIds); err != nil {
			return err
		}
		if err := reread(); err != nil {
			return err
		}
	}
	if text, err = releasegates.Fill(text, facts, since); err != nil {
		return err
	}
	if err := reread(); err != nil {
		return err
	}
	if closeUnmet {
		closed := []string{}
		if text, closed, err = releasegates.CloseUnmet(text, facts); err != nil {
			return err
		}
		if err := reread(); err != nil {
			return err
		}
		if 0 < len(closed) {
			fmt.Fprintf(out, "Closed until its need is there: %s\n\n", strings.Join(closed, ", "))
		}
	}
	report := releasegates.Check(facts)
	report.Write(out, facts, brakes)
	if 0 < len(report.Refused) {
		return fmt.Errorf("%d things stand against sending this config", len(report.Refused))
	}
	if outPath == "" {
		return nil
	}
	file, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(text); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	fmt.Fprintf(out, "Wrote %s at %s. Nothing is sent.\n", outPath, places.Now.Format(time.RFC3339))
	return nil
}
