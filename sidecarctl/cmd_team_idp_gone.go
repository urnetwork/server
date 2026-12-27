// `sidecarctl team idp-gone <env> <network_id> <domain> [--verify] [--owner=<member_id>] [--dry-run]` (DESIGN.md §7.6):
// the way out for a team whose own sign-in service, its IdP, is gone for good. Its members' access lasts 7 days past
// their last sign-in there, so its Owners are shut out of the team within a week, and no route of the api ends that
// without one of them. It takes two runs, with the team's DNS change between them:
//
//	first     prints what the run would change and a fresh value, which the team publishes as a second TXT record at
//	          its verified domain's _urnetwork-challenge name. Run again, it prints the value that stands
//	--verify  looks the record up. Found, it ends the rule that the team signs in only through its IdP and clears the
//	          Owners' deadlines, with admin events and the notice to Owners and Admins, and the value is used up
//
// There is no way round the record: whoever asks for a team by mail or phone may not be of it, and a verified domain is
// the one thing of the team's that its people hold without signing in. An Owner past its deadline may be a person the
// IdP had ended, so while another Owner stands it stays out, and the run names it; --owner=<member_id> lets that one in
// too, once the team has said who it is. --dry-run changes nothing in either run: the first makes no value, and with
// --verify the record is looked up and the change only said. A team with nothing to change, as after a run that
// finished, is told so with exit 0.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The command's registration. It is the only change to the binary it needs.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "team idp-gone",
		usage:   "<env> <network_id> <domain> [--verify] [--owner=<member_id>] [--dry-run]",
		summary: "Let a team's Owners sign in again whose IdP is gone for good: print a fresh TXT value for one of its verified domains, then with --verify find it there, end the IdP-only rule and clear the Owners' sign-in deadlines.",
		run:     runTeamIdpGone,
	})
}

// The way out as the command uses it, which model.NetworkIdpGone is.
type teamIdpGoneSteps interface {
	// Checks the args and answers what an end would change.
	Preview(ctx context.Context, args *model.NetworkIdpGoneArgs) (*model.NetworkIdpGoneChange, error)
	// The record that stands, or a new one.
	IssueProof(ctx context.Context, args *model.NetworkIdpGoneArgs) (*model.NetworkIdpGoneProof, error)
	// Looks the record up.
	CheckProof(ctx context.Context, args *model.NetworkIdpGoneArgs) error
	// Looks the record up and makes the change.
	End(ctx context.Context, args *model.NetworkIdpGoneArgs) (*model.NetworkIdpGoneChange, error)
}

// How a run reaches its env. Tests replace the steps.
type teamIdpGoneCommandSettings struct {
	// Bounds the whole run, the DNS lookup included: 2 minutes.
	timeout time.Duration
	// WARP_ENV's env.
	processEnv func() (string, error)
	steps      func() teamIdpGoneSteps
}

// The env's own, through server's packages.
func defaultTeamIdpGoneCommandSettings() *teamIdpGoneCommandSettings {
	return &teamIdpGoneCommandSettings{
		timeout:    2 * time.Minute,
		processEnv: sidecarctlProcessEnv,
		steps: func() teamIdpGoneSteps {
			return model.NewNetworkIdpGone(model.DefaultNetworkIdpGoneSettings())
		},
	}
}

// The command as the binary runs it, on the env's own stores.
func runTeamIdpGone(args []string, out io.Writer) error {
	return runTeamIdpGoneWithSettings(args, defaultTeamIdpGoneCommandSettings(), out)
}

// The command under settings: the refusals first, then what it would change, then the value or the change.
func runTeamIdpGoneWithSettings(args []string, settings *teamIdpGoneCommandSettings, out io.Writer) error {
	flags := flag.NewFlagSet("team idp-gone", flag.ContinueOnError)
	verify := flags.Bool("verify", false, "look the value up and make the change")
	owner := flags.String("owner", "", "an Owner past its deadline to let in too")
	dryRun := flags.Bool("dry-run", false, "change nothing")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) != 3 {
		return sidecarctlUsageErrorf("team idp-gone takes an env, a network id and a domain")
	}
	env := positionals[0]
	networkId, err := server.ParseId(positionals[1])
	if err != nil {
		return sidecarctlUsageErrorf("%q is not a network id", positionals[1])
	}
	goneArgs := &model.NetworkIdpGoneArgs{NetworkId: networkId, Domain: positionals[2]}
	if *owner != "" {
		memberId, err := server.ParseId(*owner)
		if err != nil {
			return sidecarctlUsageErrorf("%q is not a member id", *owner)
		}
		goneArgs.OwnerMemberId = &memberId
	}
	processEnv, err := settings.processEnv()
	if err != nil {
		return err
	}
	if env != processEnv {
		return fmt.Errorf("the env named, %s, is not the one WARP_ENV names, %s: nothing was changed", env, processEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()
	return sidecarctlServerCall(func() error {
		steps := settings.steps()
		change, err := steps.Preview(ctx, goneArgs)
		if err != nil {
			return fmt.Errorf("%w: nothing was changed", err)
		}
		if !change.Changes() {
			printTeamIdpGoneNothing(change, out)
			return nil
		}
		if !*verify {
			printTeamIdpGoneChange("Once the team has proved its domain, this will:", change, out)
			if *dryRun {
				fmt.Fprintln(out, "Dry run: no value was made.")
				return nil
			}
			proof, err := steps.IssueProof(ctx, goneArgs)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "Ask the team to add this TXT record beside the one that is there, which has to stay:\n  name   %s\n  value  %s\n", proof.TxtName, proof.TxtValue)
			fmt.Fprintf(out, "It is good until %s. Then run this again with --verify.\n", proof.ExpireTime.UTC().Format(time.RFC3339))
			return nil
		}
		if *dryRun {
			if err := steps.CheckProof(ctx, goneArgs); err != nil {
				return teamIdpGoneProofError(err)
			}
			printTeamIdpGoneChange("The team has proved its domain. This would:", change, out)
			fmt.Fprintln(out, "Dry run: nothing was changed.")
			return nil
		}
		change, err = steps.End(ctx, goneArgs)
		switch {
		case change == nil:
		case !change.Changes():
			// another run ended first
			printTeamIdpGoneNothing(change, out)
		default:
			printTeamIdpGoneChange("The team proved its domain. Done:", change, out)
			if err == nil {
				fmt.Fprintln(out, "The value is used up; the team may take its TXT record away and keep the other.")
			}
		}
		return teamIdpGoneProofError(err)
	})
}

// A failed proof with what the operator does next; any other error as it is.
func teamIdpGoneProofError(err error) error {
	switch {
	case errors.Is(err, model.ErrNetworkIdpGoneNoProof):
		return fmt.Errorf("%w; nothing was changed. Run this without --verify for a value", err)
	case errors.Is(err, model.ErrNetworkIdpGoneNotFound):
		return fmt.Errorf("%w; nothing was changed. A DNS change can take a while to appear", err)
	}
	return err
}

// What an end changes, a line each, by ids alone.
func printTeamIdpGoneChange(heading string, change *model.NetworkIdpGoneChange, out io.Writer) {
	fmt.Fprintln(out, heading)
	if change.EndsSsoRequired {
		fmt.Fprintln(out, "  end the rule that the team signs in only through its IdP")
	}
	for _, memberId := range change.FreedMemberIds {
		fmt.Fprintf(out, "  clear the sign-in deadline of Owner %s\n", memberId)
	}
	printTeamIdpGoneKept(change, out)
}

// A team with nothing to let it out of.
func printTeamIdpGoneNothing(change *model.NetworkIdpGoneChange, out io.Writer) {
	fmt.Fprintln(out, "Nothing to change: the team does not require its IdP, and no Owner who can sign in has a deadline to.")
	printTeamIdpGoneKept(change, out)
}

// The Owners who stay out, and how to let one in.
func printTeamIdpGoneKept(change *model.NetworkIdpGoneChange, out io.Writer) {
	if len(change.KeptMemberIds) == 0 {
		return
	}
	memberIds := []string{}
	for _, memberId := range change.KeptMemberIds {
		memberIds = append(memberIds, memberId.String())
	}
	fmt.Fprintf(out, "Past their deadline and left out, since another Owner stands and the IdP may have ended them: %s. --owner=<member_id> lets one in.\n", strings.Join(memberIds, ", "))
}
