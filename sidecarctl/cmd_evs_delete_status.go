// `sidecarctl evs delete-status <env>` says for each file cluster whether replaced and dropped content is really deleted
// from it, and if not, why (owner decisions 1585 and 1586): what sidecar.yml's `format2` line asks for, and
// server.FileCluster.DeletesWithheld's reason, which the services log and publish too (server/file_cluster_deletes.go).
// It exits 0 when every cluster deletes, and 1 when one withholds or when nothing asks for deletion, so that the release
// step that records the storage's build can end on it.
//
// It reaches the clusters as taskworker does (vault's file-clusters-taskworker.yml through server.LoadFileClusters), in the
// env WARP_ENV names, and refuses an <env> that is not it before reading anything, as `evs purge-turn-on` does. It only
// reads.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/urnetwork/server"
)

// Bounds the whole run: one check of every cluster.
const evsDeleteStatusTimeout = 2 * time.Minute

// The command's registration. It is the only change to the binary this command needs.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "evs delete-status",
		usage:   "<env>",
		summary: "Print for each file cluster of the env WARP_ENV names whether replaced and dropped content is really deleted from it, and why not. Exits 1 while a cluster withholds its deletes, or purge or drop does not read on.",
		run:     runEvsDeleteStatus,
	})
}

// One cluster as the status prints it.
type evsDeleteStatusCluster struct {
	id   string
	kind string
	// server.FileCluster.DeletesWithheld's reason, empty when it deletes
	withheld string
}

// An env's format2 modes and clusters, as its services read them.
type evsDeleteStatusReading struct {
	purge    string
	drop     string
	clusters []*evsDeleteStatusCluster
}

// The env this process runs as, which must be the one named, its clusters checked once.
func readServerEvsDeleteStatus(ctx context.Context, env string) (*evsDeleteStatusReading, error) {
	processEnv, err := sidecarctlProcessEnv()
	if err != nil {
		return nil, err
	}
	if processEnv != env {
		return nil, fmt.Errorf("this process runs as WARP_ENV=%s and was asked for %s; run it with WARP_ENV=%s", processEnv, env, env)
	}
	clusters, err := server.LoadFileClusters(ctx, evsObserveReportFileClustersService, nil)
	if err != nil {
		return nil, fmt.Errorf("the env's file clusters did not open: %w", err)
	}
	defer clusters.Close()
	clusters.Check(ctx)
	format2 := server.CurrentSidecarConfig().Format2()
	reading := &evsDeleteStatusReading{purge: string(format2.Purge()), drop: string(format2.Drop())}
	for _, clusterId := range clusters.ClusterIds() {
		reading.clusters = append(reading.clusters, &evsDeleteStatusCluster{
			id: clusterId, kind: clusters.ClusterKind(clusterId), withheld: clusters.DeletesWithheld(clusterId),
		})
	}
	return reading, nil
}

// `sidecarctl evs delete-status <env>`, against the env as server reaches it, ending early on SIGINT or SIGTERM.
func runEvsDeleteStatus(args []string, out io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, evsDeleteStatusTimeout)
	defer cancel()
	return runEvsDeleteStatusOn(ctx, args, readServerEvsDeleteStatus, out)
}

// Parses the command line and prints what read finds.
func runEvsDeleteStatusOn(ctx context.Context, args []string, read func(ctx context.Context, env string) (*evsDeleteStatusReading, error), out io.Writer) error {
	positionals, err := parseSidecarctlArgs(flag.NewFlagSet("evs delete-status", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return sidecarctlUsageErrorf("want <env>, got %q", positionals)
	}
	env := positionals[0]
	if !evsPurgeTurnOnEnvRegex.MatchString(env) {
		return sidecarctlUsageErrorf("%q is not an env's name, one directory under config/", env)
	}
	reading, err := read(ctx, env)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "format2 in %s's sidecar.yml: purge %s, drop %s\n", env, reading.purge, reading.drop)
	withheldCount := 0
	for _, cluster := range reading.clusters {
		if cluster.withheld == "" {
			fmt.Fprintf(out, "%s (%s): deletes\n", cluster.id, cluster.kind)
			continue
		}
		withheldCount += 1
		fmt.Fprintf(out, "%s (%s): DELETES NOTHING: %s\n", cluster.id, cluster.kind, cluster.withheld)
	}
	switch {
	case reading.purge != string(server.SidecarFormat2On) || reading.drop != string(server.SidecarFormat2On):
		return errors.New("purge or drop does not read on, so what it covers stays stored")
	case len(reading.clusters) == 0:
		return errors.New("the env has no file cluster")
	case 0 < withheldCount:
		return fmt.Errorf("%d of %d clusters delete nothing", withheldCount, len(reading.clusters))
	}
	return nil
}
