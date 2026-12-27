// Emergency payment control (QD-1738, QD-1739). Setting and reading the stop do not depend on the
// public operator roster. For a clear, save the challenge printed by status, then sign its exact
// bytes with ssh-keygen -Y sign -n ur-release and ur-sign sign. Only public files reach this command.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

// Register each action separately so conventional sidecarctl help shows its arguments.
func init() {
	for _, command := range []struct{ action, usage, summary string }{
		{action: "stop", usage: "<env> --by=<operator> --reason=<reason>", summary: "Stop new paid compute and chain signatures. Keep any active incident."},
		{action: "status", usage: "<env> [--challenge-for=<operator>]", summary: "Show the current stop, the signer answer and whether two people can start payments again, or print one operator's file to sign."},
		{action: "clear", usage: "<env> --challenge=<file> --ssh=<file> --mldsa=<file>", summary: "Submit one signed clear. Two different configured operators must sign the same incident."},
	} {
		registerSidecarctlCommand(&sidecarctlCommand{words: "compute chains " + command.action, usage: command.usage, summary: command.summary, run: func(args []string, out io.Writer) error {
			return sidecarctlServerCall(func() error {
				return runComputeChains(command.action, args, defaultComputeChainsSettings(), out)
			})
		}})
	}
}

// Tests supply their own store and public roster. Neither is consulted before argument validation.
type computeChainsSettings struct {
	timeout time.Duration
	now     func() time.Time
	open    func(env string) (*computeservice.ComputeChainStop, error)
	roster  func() (*computeservice.ComputeChainOperators, error)
}

// The process environment alone selects the operator roster and primary database.
func defaultComputeChainsSettings() *computeChainsSettings {
	return &computeChainsSettings{timeout: 30 * time.Second, now: time.Now, open: openComputeChainStop, roster: readComputeChainOperators}
}

// Access the same environment the broker uses, only where this build has the stop.
func openComputeChainStop(envName string) (*computeservice.ComputeChainStop, error) {
	process, err := sidecarctlProcessEnv()
	if err != nil {
		return nil, err
	}
	if process != envName || !server.SidecarMgC2Linked() {
		return nil, errors.New("payment stop requires the named WARP_ENV and MG-C2")
	}
	env, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
	if err != nil {
		return nil, err
	}
	db, err := env.Db()
	if err != nil {
		return nil, err
	}
	return computeservice.NewComputeChainStop(db), nil
}

// The configuration contains only operator names and their two public keys.
func readComputeChainOperators() (*computeservice.ComputeChainOperators, error) {
	resource, err := server.Config.SimpleResource("compute_chain_stop.yml")
	if err != nil {
		return nil, err
	}
	data, err := resource.BytesE()
	if err != nil {
		return nil, err
	}
	return computeservice.ParseComputeChainOperators(data)
}

// Require exactly the canonical challenge from this environment. This catches truncated and mixed files.
func readComputeChainClear(env string, challenge string, signature string, mldsa string) (*computeservice.ComputeChainClear, error) {
	maxBytes := computeservice.DefaultGammaTreasurySettings().ConfigMaxByteCount
	text, err := readComputePolicyFile(challenge, "clear challenge", maxBytes)
	if err != nil {
		return nil, err
	}
	clear := &computeservice.ComputeChainClear{}
	var signed string
	n, err := fmt.Sscanf(string(text), "urnetwork compute chains clear 1\nenv=%q\nincident=%q\nby=%q\nsigned=%s\n", &clear.Env, &clear.IncidentId, &clear.By, &signed)
	if err != nil || n != 4 || clear.Env != env {
		return nil, errors.New("expected this environment's clear challenge")
	}
	clear.Signed, err = time.Parse(time.RFC3339Nano, signed)
	if err != nil || !bytes.Equal(text, clear.Message()) {
		return nil, errors.New("expected the exact clear challenge")
	}
	clear.SshSignature, err = readComputePolicyFile(signature, "SSH signature", maxBytes)
	if err != nil {
		return nil, err
	}
	clear.MldsaSignature, err = readComputePolicyFile(mldsa, "ML-DSA signature", maxBytes)
	if err != nil {
		return nil, err
	}
	return clear, nil
}

// Validate the complete action before opening the primary. No signature or private key is printed.
func runComputeChains(action string, args []string, settings *computeChainsSettings, out io.Writer) error {
	flags := flag.NewFlagSet("compute chains "+action, flag.ContinueOnError)
	var by, reason, challengeFor, challenge, signature, mldsa string
	switch action {
	case "stop":
		flags.StringVar(&by, "by", "", "operator")
		flags.StringVar(&reason, "reason", "", "reason")
	case "status":
		flags.StringVar(&challengeFor, "challenge-for", "", "operator preparing a clear")
	case "clear":
		flags.StringVar(&challenge, "challenge", "", "file from status")
		flags.StringVar(&signature, "ssh", "", "SSH signature")
		flags.StringVar(&mldsa, "mldsa", "", "ML-DSA signature")
	default:
		return sidecarctlUsageErrorf("unknown payment stop command")
	}
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	env, _, err := computeProviderPositionals(positionals, 1)
	if err != nil {
		return err
	}
	bound := computeservice.DefaultGammaTreasurySettings().RecordTextMaxByteCount
	if action == "stop" && (!model.ComputeTreasuryTextValid(by, bound) || !model.ComputeTreasuryTextValid(reason, bound)) {
		return sidecarctlUsageErrorf("give --by and --reason")
	}
	if challengeFor != "" && !model.ComputeTreasuryTextValid(challengeFor, bound) {
		return sidecarctlUsageErrorf("invalid operator")
	}
	var clear *computeservice.ComputeChainClear
	var roster *computeservice.ComputeChainOperators
	if action == "clear" {
		if challenge == "" || signature == "" || mldsa == "" {
			return sidecarctlUsageErrorf("give --challenge, --ssh and --mldsa")
		}
		clear, err = readComputeChainClear(env, challenge, signature, mldsa)
		if err != nil {
			return err
		}
		roster, err = settings.roster()
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()
	stop, err := settings.open(env)
	if err != nil {
		return err
	}
	var state *model.ComputeChainStopState
	switch action {
	case "stop":
		state, err = stop.Set(ctx, by, reason)
	case "status":
		state, err = stop.Status(ctx)
	case "clear":
		state, err = stop.Clear(ctx, roster, clear)
	}
	if err != nil {
		return err
	}
	if challengeFor != "" {
		if state.Revision%2 == 0 {
			return errors.New("no active payment stop")
		}
		request := &computeservice.ComputeChainClear{Env: env, By: challengeFor, IncidentId: state.IncidentId, Signed: settings.now().UTC()}
		_, err = out.Write(request.Message())
		return err
	}
	if err := writeComputeChainsStatus(out, state); err != nil || action != "status" {
		return err
	}
	return writeComputeChainsRestarters(out, env, settings.roster)
}

// Says on every status, not only after a stop, whether two people could start payments again. A roster that is missing or
// names one of them is no failure of the status, which is read in an emergency.
func writeComputeChainsRestarters(out io.Writer, env string, roster func() (*computeservice.ComputeChainOperators, error)) error {
	line := "Two people can start payments again after a stop."
	if _, err := roster(); err != nil {
		line = fmt.Sprintf("NOBODY can start payments again after a stop: config/%s/compute_chain_stop.yml has to name two people with both their public keys (%v).", env, err)
	}
	_, err := fmt.Fprintln(out, line)
	return err
}

// Distinguish the primary decision from the last operator revision acknowledged by the isolated signer.
func writeComputeChainsStatus(out io.Writer, state *model.ComputeChainStopState) error {
	label := func(revision int64) string {
		if revision < 0 {
			return "unknown"
		}
		if revision%2 != 0 {
			return "stopped"
		}
		return "running"
	}
	stamp := func(at *time.Time) string {
		if at == nil {
			return "-"
		}
		return at.UTC().Format(time.RFC3339Nano)
	}
	_, err := fmt.Fprintf(out, "platform=%s revision=%d incident=%s by=%q at=%s reason=%q\nfirst=%q at=%s second=%q at=%s\nsearch_signer_operator_stop=%s revision=%d acknowledgment_pending=%t\nSignatures already made remain valid.\n",
		label(state.Revision), state.Revision, state.IncidentId, state.RecordedBy, stamp(state.SetTime), state.Reason, state.FirstBy, stamp(state.FirstTime), state.SecondBy, stamp(state.SecondTime), label(state.SignerRevision), state.SignerRevision, state.Revision != state.SignerRevision)
	return err
}
