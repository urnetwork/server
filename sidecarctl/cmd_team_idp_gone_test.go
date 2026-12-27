// `sidecarctl team idp-gone` on stand-ins for the env's stores: which step each form of the command line takes, what it
// prints, and that neither a dry run nor a mistake reaches a step that changes anything. The run on the private stack is
// cmd_team_idp_gone_server_test.go's.

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The steps' stand-in: what it answers, and the steps a run took.
type teamIdpGoneTestSteps struct {
	change   *model.NetworkIdpGoneChange
	err      error
	proofErr error
	taken    []string
	args     *model.NetworkIdpGoneArgs
}

// See teamIdpGoneSteps.
func (self *teamIdpGoneTestSteps) Preview(ctx context.Context, args *model.NetworkIdpGoneArgs) (*model.NetworkIdpGoneChange, error) {
	self.taken, self.args = append(self.taken, "preview"), args
	if self.err != nil {
		return nil, self.err
	}
	return self.change, nil
}

// See teamIdpGoneSteps.
func (self *teamIdpGoneTestSteps) IssueProof(ctx context.Context, args *model.NetworkIdpGoneArgs) (*model.NetworkIdpGoneProof, error) {
	self.taken = append(self.taken, "issue")
	return &model.NetworkIdpGoneProof{
		TxtName:    model.NetworkDomainChallengeName(args.Domain),
		TxtValue:   "synthetic-value",
		ExpireTime: time.Date(2026, time.December, 26, 9, 0, 0, 0, time.UTC),
	}, nil
}

// See teamIdpGoneSteps.
func (self *teamIdpGoneTestSteps) CheckProof(ctx context.Context, args *model.NetworkIdpGoneArgs) error {
	self.taken = append(self.taken, "check")
	return self.proofErr
}

// See teamIdpGoneSteps.
func (self *teamIdpGoneTestSteps) End(ctx context.Context, args *model.NetworkIdpGoneArgs) (*model.NetworkIdpGoneChange, error) {
	self.taken = append(self.taken, "end")
	if self.proofErr != nil {
		return nil, self.proofErr
	}
	return self.change, nil
}

// Runs `team idp-gone` with args under settings: its exit code, its output and its errors.
func runTestTeamIdpGone(settings *teamIdpGoneCommandSettings, args ...string) (int, string, string) {
	commands := newSidecarctlCommandSet()
	registered, _ := sidecarctlCommands.find([]string{"team", "idp-gone"})
	command := *registered
	command.run = func(args []string, out io.Writer) error { return runTeamIdpGoneWithSettings(args, settings, out) }
	commands.add(&command)
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	code := commands.run(append([]string{"team", "idp-gone"}, args...), stdout, stderr)
	return code, stdout.String(), stderr.String()
}

// Runs the command on the stand-in, in the env canary.
func (self *teamIdpGoneTestSteps) run(args ...string) (int, string, string) {
	settings := defaultTeamIdpGoneCommandSettings()
	settings.processEnv = func() (string, error) { return "canary", nil }
	settings.steps = func() teamIdpGoneSteps { return self }
	return runTestTeamIdpGone(settings, args...)
}

// Each form of the command line: the steps it takes, and what the operator reads.
func TestTeamIdpGoneTakesTheStepAsked(t *testing.T) {
	networkId, freed, kept := server.NewId(), server.NewId(), server.NewId()
	whole := &model.NetworkIdpGoneChange{EndsSsoRequired: true, FreedMemberIds: []server.Id{freed}, KeptMemberIds: []server.Id{kept}}
	for _, c := range []struct {
		change   *model.NetworkIdpGoneChange
		err      error
		proofErr error
		args     []string
		code     int
		taken    []string
		says     []string
		never    []string
	}{
		{change: whole, taken: []string{"preview", "issue"}, says: []string{"Once the team has proved its domain, this will:", "end the rule", freed.String(), "left out", kept.String(), "_urnetwork-challenge.team.example", "synthetic-value", "2026-12-26T09:00:00Z"}},
		{change: whole, args: []string{"--dry-run"}, taken: []string{"preview"}, says: []string{"Dry run: no value was made."}, never: []string{"synthetic-value"}},
		{change: whole, args: []string{"--verify"}, taken: []string{"preview", "end"}, says: []string{"Done:", "end the rule", freed.String(), "used up"}},
		{change: whole, args: []string{"--verify", "--dry-run"}, taken: []string{"preview", "check"}, says: []string{"This would:", "Dry run: nothing was changed."}, never: []string{"Done"}},
		{change: whole, proofErr: model.ErrNetworkIdpGoneNotFound, args: []string{"--verify"}, code: 1, taken: []string{"preview", "end"}, says: []string{"do not hold the value", "nothing was changed"}, never: []string{"Done"}},
		{change: whole, proofErr: model.ErrNetworkIdpGoneNoProof, args: []string{"--verify", "--dry-run"}, code: 1, taken: []string{"preview", "check"}, says: []string{"without --verify"}, never: []string{"This would"}},
		{change: &model.NetworkIdpGoneChange{KeptMemberIds: []server.Id{kept}}, taken: []string{"preview"}, says: []string{"Nothing to change", kept.String()}, never: []string{"synthetic-value"}},
		{change: &model.NetworkIdpGoneChange{}, args: []string{"--verify"}, taken: []string{"preview"}, says: []string{"Nothing to change"}, never: []string{"Done", "left out"}},
		{err: model.ErrNetworkIdpGoneDomain, code: 1, taken: []string{"preview"}, says: []string{"no such verified domain", "nothing was changed"}},
	} {
		steps := &teamIdpGoneTestSteps{change: c.change, err: c.err, proofErr: c.proofErr}
		code, out, errOut := steps.run(append([]string{"canary", networkId.String(), "team.example"}, c.args...)...)
		if code != c.code || !slices.Equal(steps.taken, c.taken) {
			t.Errorf("%q: exit %d after %q, want %d after %q\n%s%s", c.args, code, steps.taken, c.code, c.taken, out, errOut)
		}
		if steps.args == nil || steps.args.NetworkId != networkId || steps.args.Domain != "team.example" || steps.args.OwnerMemberId != nil {
			t.Errorf("%q asked for %+v", c.args, steps.args)
		}
		for _, text := range c.says {
			if !strings.Contains(out+errOut, text) {
				t.Errorf("%q does not say %q:\n%s%s", c.args, text, out, errOut)
			}
		}
		for _, text := range c.never {
			if strings.Contains(out+errOut, text) {
				t.Errorf("%q says %q:\n%s%s", c.args, text, out, errOut)
			}
		}
	}

	steps := &teamIdpGoneTestSteps{change: whole}
	if code, _, errOut := steps.run("canary", networkId.String(), "team.example", "--owner="+kept.String()); code != 0 || steps.args.OwnerMemberId == nil || *steps.args.OwnerMemberId != kept {
		t.Errorf("--owner: exit %d, asked for %+v %s", code, steps.args, errOut)
	}
}

// A mistaken command line, another env and no env reach no step.
func TestTeamIdpGoneRefusesBeforeAnyStep(t *testing.T) {
	networkId := server.NewId().String()
	for _, c := range []struct {
		args []string
		code int
	}{
		{args: []string{"canary", networkId}, code: 2},
		{args: []string{"canary", "team", "team.example"}, code: 2},
		{args: []string{"canary", networkId, "team.example", "--owner=ana"}, code: 2},
		{args: []string{"canary", networkId, "team.example", "--force"}, code: 2},
		{args: []string{"main", networkId, "team.example"}, code: 1},
	} {
		steps := &teamIdpGoneTestSteps{}
		if code, out, errOut := steps.run(c.args...); code != c.code || len(steps.taken) != 0 || out != "" {
			t.Errorf("%q: exit %d after %q, want %d: %s%s", c.args, code, steps.taken, c.code, out, errOut)
		}
	}
	settings := defaultTeamIdpGoneCommandSettings()
	settings.processEnv = func() (string, error) { return "", errors.New("WARP_ENV is not set") }
	settings.steps = func() teamIdpGoneSteps {
		t.Error("reached the stores with no env")
		return nil
	}
	if code, _, _ := runTestTeamIdpGone(settings, "canary", networkId, "team.example"); code != 1 {
		t.Errorf("no env: exit %d", code)
	}
}
