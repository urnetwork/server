// Runs the root-owned real-host qualification broker. It never accepts a
// caller's successful evaluation, source approval, or readiness claim.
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

// Strict parsing precedes configuration and credential access. Signals cancel
// the bounded evaluator and join its process-group cleanup before returning.
func run() error {
	flags := flag.NewFlagSet("competitionqualify", flag.ContinueOnError)
	configPath := os.Getenv("SIM_LATENCY_QUALIFICATION_CONFIG")
	if configPath == "" {
		configPath = "/etc/urnetwork/competition-qualification.json"
	}
	flags.StringVar(&configPath, "config", configPath, "root-owned qualification configuration")
	if err := flags.Parse(os.Args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("qualification accepts only --config and a strict preparation request on stdin")
	}
	request, err := controller.DecodeCompetitionPreparationRequest(os.Stdin)
	if err != nil {
		return err
	}
	config, err := controller.LoadCompetitionHostQualificationConfig(configPath)
	if err != nil {
		return err
	}
	settings, err := controller.LoadSettings()
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	result, err := controller.RunCompetitionHostQualification(ctx, settings, *config, *request)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

// Errors never include the private request body, source-promoter token, or
// evaluator stderr. Failed evidence remains in the restricted host directory.
// stdout is the result the supervisor reads, written exactly; stderr goes
// through the services' scrubber, so an error that names an id or an address
// is logged hashed and scrubbed (owner, 2026-12-08: "Make no logs true - logs
// should not include unhashed ids").
func main() {
	logs := server.ScrubCommandStderr()
	defer logs.Flush()
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "competition host qualification:", err)
		logs.Exit(1)
	}
}
