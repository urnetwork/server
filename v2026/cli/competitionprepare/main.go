// Runs only the trusted fenced preparation protocol. Configuration and tokens
// remain on the control plane; no candidate command or environment is accepted.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
)

// The supervisor invokes this executable without arguments and supplies one
// strict request on stdin. A private inventory can be selected explicitly.
func main() {
	// stdout is the result the supervisor reads, written exactly; stderr, where
	// everything is logged and a failure panics, goes through the services'
	// scrubber (owner, 2026-12-08: "Make no logs true - logs should not include
	// unhashed ids").
	logs := server.ScrubCommandStderr()
	defer logs.Flush()
	// The flag package would exit by itself on -help or a bad flag, past the
	// scrubber's pipe, and the usage it wrote would be lost.
	flag.CommandLine.Init(os.Args[0], flag.ContinueOnError)
	defaultConfig := os.Getenv("SIM_LATENCY_PREPARATION_CONFIG")
	if defaultConfig == "" {
		defaultConfig = "/etc/urnetwork/competition-preparation.json"
	}
	configPath := flag.String("config", defaultConfig, "private preparation inventory JSON")
	if err := flag.CommandLine.Parse(os.Args[1:]); err != nil {
		// the flag package has written the error or the help
		if errors.Is(err, flag.ErrHelp) {
			logs.Exit(0)
		}
		logs.Exit(2)
	}
	if flag.NArg() != 0 {
		panic("competitionprepare accepts no positional arguments")
	}
	request, err := controller.DecodeCompetitionPreparationRequest(os.Stdin)
	if err != nil {
		panic(err)
	}
	config, err := controller.LoadCompetitionPreparationConfig(*configPath)
	if err != nil {
		panic(err)
	}
	settings, err := controller.LoadSettings()
	if err != nil {
		panic(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
	defer stop()
	result, err := controller.RunCompetitionPreparation(ctx, settings, *config, *request)
	if err != nil {
		panic(fmt.Errorf("competition source preparation: %w", err))
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		panic(err)
	}
}
