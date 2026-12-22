//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-10: who may update ur. An agent's shell, root and a job with no terminal are each told no, or go on only where the
// person allowed it (user_upd_computer_test.go).

package sidecare2e

import (
	"context"
	"io"
	"path"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/computer"
)

// What ur update answers the ones who may not run it.
const (
	upd10Harness    = "ur update installs only at the person's own act, never under a harness process (an agent's shell); ur update --check and --dry-run change nothing and run anywhere"
	upd10Root       = "Run ur update as yourself. It asks sudo for the steps that need root."
	upd10NoTerminal = "No terminal to ask on, so nothing changed: run ur update at a terminal, or ur update --yes where sudo -n needs no password.\n"
	upd10Password   = "refused: with no terminal, ur update --yes goes on only where sudo -n needs no password, and here sudo asks for one"
)

// The agent runs a command line in its own shell, and reads how it ended.
func (self *updSession) Shell(ctx context.Context, t testing.TB, command string) *updSessionLine {
	t.Helper()
	self.calls += 1
	if _, err := io.WriteString(self.person, "!"+command+"\n"); err != nil {
		t.Fatal(err)
	}
	return self.await(ctx, t, "the end of "+command, func(lines []*updSessionLine) *updSessionLine {
		answers := slices.DeleteFunc(lines, func(line *updSessionLine) bool { return line.Tool == "" })
		if len(answers) < self.calls {
			return nil
		}
		return answers[self.calls-1]
	})
}

// What an entry of Dana's crontab runs, as cron starts it: a shell with no terminal and the few names cron sets.
func upd10Cron(ctx context.Context, t testing.TB, on *userOffComputer, exit int, line string) string {
	t.Helper()
	result, err := on.Run(ctx, &computer.Command{Argv: []string{"/bin/sh", "-c", line},
		Env: []string{"HOME=" + on.Home(), "LOGNAME=dana", "SHELL=/bin/sh", "PATH=/usr/bin:/bin"}})
	if err != nil || result.Exit != exit {
		t.Fatalf("%s: cron's %s: %v and exit %d, want %d\n%s\n%s", on.Name, line, err, result.Exit, exit, result.Stdout, result.Stderr)
	}
	return result.Stdout + result.Stderr
}

// UPD-10. On two computers of Dana's, one whose sudo asks her password and one whose does not, Claude Code's agent and
// root are refused an update, and a job of cron's gets one only where her sudo needs no password. The computer that
// asked for one is updated by her own yes at a terminal.
func TestE2eUserUpd10(t *testing.T) {
	run := newUserVariantRun(t, "UPD-10", "default")
	kit := newReleaseKit(t, 130)
	pair := kit.pair(t, 1)
	old, next := updMake(t, kit, pair, updRelease2, nil, nil), updMake(t, kit, pair, updRelease3, nil, nil)
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, old, DefaultUserVariantSettings(userVariantHosted))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))
		privacy.Capture.AddSecret("dana's password", []byte(updPassword))

		for _, test := range []struct {
			name string
			sudo computer.SudoPolicy
		}{{name: "debian", sudo: computer.SudoPassword}, {name: "debian without a password", sudo: computer.SudoFree}} {
			asks := test.sudo == computer.SudoPassword
			world.release = kit.promote(t, old)
			on := updSetUp(ctx, tb, world, test.name, &computer.Args{Sudo: test.sudo, Password: updPassword}, "claude")
			// so that every request from here on is one somebody made
			on.Do(ctx, tb, 0, "ur", "update", "--daily", "off")
			kit.promote(t, next)
			session := openUpdSession(ctx, tb, on)
			installed, steps, execs, writes := releaseKitInstalled(t, on.FakeReleaseComputer), len(on.RootSteps()), len(on.Execs()), len(on.Writes())
			unchanged := func(what string) {
				tb.Helper()
				if changes := userOffChanges(installed, releaseKitInstalled(t, on.FakeReleaseComputer)); len(changes) != 0 {
					tb.Errorf("%s: %s changed %q", on.Name, what, changes)
				}
				for name := range releaseKitCached(t, on.FakeReleaseComputer) {
					tb.Errorf("%s: %s left %s", on.Name, what, name)
				}
			}
			// how often ur.io was asked for its statement, and what else was asked for, since a request
			statements := func(from int) (int, []string) {
				count, others := 0, []string{}
				for _, request := range kit.Site.RequestsSince(from) {
					if path.Base(request.Path) == "latest.json" {
						count += 1
					} else {
						others = append(others, request.Address())
					}
				}
				return count, others
			}

			refused := func(line string) {
				tb.Helper()
				ended := session.Shell(ctx, tb, line)
				tb.Logf("%s: the agent's %s: exit %d\n%s", on.Name, line, ended.Exit, ended.Text)
				if ended.Exit != 1 {
					tb.Errorf("%s: the agent's %s ended with exit %d, want 1", on.Name, line, ended.Exit)
				}
				updSays(tb, "the agent's "+line, ended.Text, upd10Harness)
				updSaysNot(tb, "the agent's "+line, ended.Text, userOffNoQuestion)
				unchanged("the agent's " + line)
			}

			// 1. the agent, with --yes, without, and typing the answer itself at a terminal it made
			asked := len(kit.Site.Requests())
			for _, line := range []string{"ur update --yes", "ur update", "printf 'y\\n' | script -qec 'ur update' /dev/null", "printf 'y\\n' | script -qec 'ur update --yes' /dev/null"} {
				refused(line)
			}
			// and with the keychain locked, which idle minutes do and an agent may: the daemon cannot read whose runs are open
			// then, and Claude Code's process is known by its name
			refused("ur lock && ur update --yes")
			updUnlock(ctx, tb, on)
			if count, others := statements(asked); count != 0 || len(others) != 0 {
				tb.Errorf("%s: the refused agent had ur.io asked %d times, and for %q", on.Name, count, others)
			}
			if ran := on.Ran(execs, func(exec *computer.Exec) bool { return exec.Root || path.Base(exec.Path) == "sudo" }); len(ran) != 0 {
				tb.Errorf("%s: for the agent %q ran", on.Name, ran)
			}
			if checked := session.Shell(ctx, tb, "ur update --check"); checked.Exit != 2 {
				tb.Errorf("%s: the agent's check ended with exit %d, want 2:\n%s", on.Name, checked.Exit, checked.Text)
			} else {
				updSays(tb, "the agent's check", checked.Text, "ur "+updRelease3+" is out (this is "+updRelease2+")")
			}
			unchanged("the agent's check")

			// 2. root, at her terminal
			answers := []userOffAnswer{}
			if asks {
				on.Do(ctx, tb, 0, "sudo", "-k")
				answers = append(answers, userOffAnswer{Asked: updPasswordPrompt, Typed: updPassword})
			}
			asked = len(kit.Site.Requests())
			updSays(tb, "sudo ur update", on.At(ctx, tb, 1, []string{"sudo", "ur", "update"}, answers...), upd10Root)
			if count, others := statements(asked); count != 0 || len(others) != 0 {
				tb.Errorf("%s: root's ur had ur.io asked %d times, and for %q", on.Name, count, others)
			}
			for _, write := range on.Writes()[writes:] {
				if write.Root {
					tb.Errorf("%s: root's ur asked for %s %s", on.Name, write.Kind, write.Path)
				}
			}
			unchanged("sudo ur update")

			// also: no terminal and no --yes. The agent's session is still open, and this one is none of its own
			if asks {
				on.Do(ctx, tb, 0, "sudo", "-k")
			}
			asked = len(kit.Site.Requests())
			words := upd10Cron(ctx, tb, on, 0, updLink+" update")
			updSays(tb, "cron's ur update", words, "Update ur "+updRelease2+" to "+updRelease3+"\n", upd10NoTerminal)
			if count, _ := statements(asked); count != 1 {
				tb.Errorf("%s: cron's ur update checked %d times, want once", on.Name, count)
			}
			unchanged("cron's ur update")
			session.Close(ctx, tb)

			// 3. cron's --yes: only where sudo asks nothing
			want, screen := []string{"ur update"}, ""
			if asks {
				updSays(tb, "cron's ur update --yes", upd10Cron(ctx, tb, on, 1, updLink+" update --yes"), upd10Password)
				unchanged("cron's ur update --yes")
				screen = on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease2, updRelease3), Typed: "y"}, answers[0])
			} else {
				screen = upd10Cron(ctx, tb, on, 0, updLink+" update --yes")
				// whether sudo needs a password
				want = append(want, "true")
			}
			updSays(tb, "the update", screen, "ur is "+updRelease3+" now.")
			updRuns(ctx, tb, on, updRelease3)
			updKeeps(tb, on, updRelease2, updRelease3)

			// what ran as root over all of it: her sudo ur update, which refused, and the one update's own steps
			want = append(want, updPreviewOf(tb, screen, updRelease2, updRelease3).Steps...)
			if ran := on.RootSteps()[steps:]; !slices.Equal(ran, want) {
				tb.Errorf("%s: sudo ran %q, want %q", on.Name, ran, want)
			}
			if ran := on.Ran(0, func(exec *computer.Exec) bool { return exec.Root && path.Base(exec.Path) == "ur" }); !slices.Equal(ran, []string{"ur update"}) {
				tb.Errorf("%s: as root ur ran as %q, want her own sudo ur update alone", on.Name, ran)
			}

			// the computer is still hers
			world.release = next
			updRestart(ctx, tb, on)
			updUnlock(ctx, tb, on)
			on.AwaitListed(ctx, tb, true)
			on.RequireLive(tb)
			// each holds two releases, and the worker's disk is small
			releaseKitDiscard(t, on.FakeReleaseComputer)
		}
		privacy.Check(ctx, tb)
		run.Complete()
	})
}
