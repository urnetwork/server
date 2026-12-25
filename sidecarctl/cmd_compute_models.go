// `sidecarctl compute models check <env> [--config=<dir>]` (DESIGN-COMPUTE §6.5, §14.3; owner, 1278): what the api of an
// env would serve of the model files its config holds, read and checked as the api does at its start
// (server.ComputeModelConfigStore), before the config is deployed or on a host that has it.
//
// It prints a line a file: served, with the version it comes from, or why it is not. It exits 1 where a file is not
// served and where config lacks a file that a release of ur or an app pinned (sidecar.InferReleasedModelFiles), since
// people who have that release ask for it. It reads the whole of every file, gigabytes, and changes nothing.
//
// --config names a config checkout's root, the directory that holds <env>/ and all/; without it the files are the ones
// this process's own env resolves, so <env> must then be the one WARP_ENV names.

package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"text/tabwriter"
	"time"

	"github.com/urnetwork/server"
)

// An env's name: one directory under config/, as warp lays it out.
var computeModelsEnvRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// How long the files' check may take: an hour, 6 GB at under 2 MB a second.
const computeModelsCheckTimeout = time.Hour

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute models check",
		usage:   "<env> [--config=<dir>]",
		summary: "Check every model file the env's config holds as the api does at its start, and that no file a release asks for is missing.",
		run: func(args []string, out io.Writer) error {
			return runComputeModelsCheck(args, nil, out)
		},
	})
}

// A nil storeSettings takes the api's own.
func runComputeModelsCheck(args []string, storeSettings *server.ComputeModelConfigStoreSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute models check", flag.ContinueOnError)
	configRoot := flags.String("config", "", "a config checkout's root")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) != 1 || !computeModelsEnvRegex.MatchString(positionals[0]) {
		return sidecarctlUsageErrorf("name one env")
	}
	env := positionals[0]
	resourcePaths := server.Config.ResourcePaths
	if *configRoot != "" {
		root, err := filepath.Abs(*configRoot)
		if err != nil {
			return err
		}
		resourcePaths = func(relPath string) ([]string, error) {
			return server.ResolveResourcePaths(root, env, relPath)
		}
	} else if processEnv, err := server.Env(); err != nil || processEnv != env {
		return fmt.Errorf("this process does not run as %s; run it with WARP_ENV=%s, or name a checkout with --config", env, env)
	}

	ctx, cancel := context.WithTimeout(context.Background(), computeModelsCheckTimeout)
	defer cancel()
	files, missing, err := server.NewComputeModelConfigStore(resourcePaths, storeSettings).Files(ctx)
	if err != nil {
		return fmt.Errorf("%s's config does not read: %w", env, err)
	}
	table := &bytes.Buffer{}
	writer := tabwriter.NewWriter(table, 0, 0, 2, ' ', 0)
	fmt.Fprintln(writer, "STATE\tSHA256\tBYTES\tVERSION\tFILE")
	failedCount := 0
	for _, file := range files {
		state := "served"
		if file.Err != nil {
			state = "refused"
			failedCount += 1
		}
		fmt.Fprintf(writer, "%s\t%s\t%d\t%s\t%s\n", state, file.Sha256, file.ByteCount, file.Version, file.Name)
	}
	for _, file := range missing {
		failedCount += 1
		fmt.Fprintf(writer, "missing\t%s\t%d\t-\t%s\n", file.Sha256, file.ByteCount, file.Name)
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	for _, file := range files {
		if file.Err != nil {
			fmt.Fprintf(table, "%s (version %s): %s\n", file.Name, file.Version, file.Err)
		}
	}
	if _, err := out.Write(table.Bytes()); err != nil {
		return err
	}
	if 0 < failedCount {
		return fmt.Errorf("%d model files of %s are not served", failedCount, env)
	}
	return nil
}
