//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-10: who may update ur. An agent's shell, root and a job with no terminal are each told no, or go on only where the
// person allowed it (user_upd_computer_test.go).

package sidecare2e

import (
	"context"
	_ "embed"
	"io"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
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

//go:embed testdata/upd/codex.py
var upd10Codex []byte

// Puts Codex's program where its installer put its own, in a Codex ur is not set up in, and answers its path.
func upd10PlaceCodex(t testing.TB, on *userOffComputer) string {
	t.Helper()
	const link = "/npm-prefix/bin/codex"
	program, err := on.Resolve(on.Home() + link)
	if err != nil {
		t.Fatal(err)
	}
	if err := on.WriteFile(program, upd10Codex, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"/.codex/config.toml", "/.codex/hooks.json"} {
		if data, err := on.ReadFile(on.Home() + file); err == nil && strings.Contains(string(data), updLink) {
			t.Fatalf("%s: ur is set up in Codex:\n%s", on.Name, data)
		}
	}
	return on.Home() + link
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

// UPD-10. On two computers of Dana's, one whose sudo asks her password and one whose does not, Claude Code's agent, an
// agent of Codex's, which ur is not set up in, and root are refused an update, and a job of cron's gets one only where
// her sudo needs no password. The computer that asked for one is updated by her own yes at a terminal.
func TestE2eUserUpd10(t *testing.T) {
	run := newUserVariantRun(t, "UPD-10", "default")
	closing := newCaseClose(t, "UPD-10", nil)
	kit := newReleaseKit(t, 130)
	pair := kit.pair(t, 1)
	old, next := updMake(t, kit, pair, updRelease2, nil, nil), updMake(t, kit, pair, updRelease3, nil, nil)
	runUpd(t, run, closing, kit, old, DefaultUserVariantSettings(userVariantHosted), func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		world.privacy.Capture.AddSecret("dana's password", []byte(updPassword))

		for i, test := range []struct {
			name string
			sudo computer.SudoPolicy
		}{{name: "debian", sudo: computer.SudoPassword}, {name: "debian without a password", sudo: computer.SudoFree}} {
			asks := test.sudo == computer.SudoPassword
			world.release = kit.promote(t, old)
			// Codex is on the computer too, and ur is in Claude Code alone
			on := world.LayOut(tb, test.name, computetest.FakeInstallByScript, &computer.Args{Sudo: test.sudo, Password: updPassword}, "claude", "codex")
			updInstall(ctx, tb, on, test.sudo)
			updJoin(ctx, tb, world, on)
			if _, made := world.vault(ctx, tb); !made {
				// her yes on her first computer makes the vault its sessions are recorded in
				world.statements = append(world.statements, "repo_create(vault) by "+on.Name)
			}
			on.Do(ctx, tb, 0, "ur", "install", "--yes", "claude")
			// so that every request from here on is one somebody made
			on.Do(ctx, tb, 0, "ur", "update", "--daily", "off")
			kit.promote(t, next)
			updLosesFile(ctx, tb, world, on, uint64(i), 2, updReads(updRelease3)...)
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
			// how often GitHub was asked for the newest statement, and what else was asked for, since a request
			statements := func(from int) (int, []string) {
				count, others := 0, []string{}
				for _, request := range kit.Site.RequestsSince(from) {
					if request.Address() == computetest.FakeReleaseStatementUrl {
						count += 1
					} else {
						others = append(others, request.Address())
					}
				}
				return count, others
			}

			held := func(what string, exit int, words string) {
				tb.Helper()
				tb.Logf("%s: %s: exit %d\n%s", on.Name, what, exit, words)
				if exit != 1 {
					tb.Errorf("%s: %s ended with exit %d, want 1", on.Name, what, exit)
				}
				updSays(tb, what, words, upd10Harness)
				updSaysNot(tb, what, words, userOffNoQuestion)
				userDocShowed(on, what, words, upd10Harness)
				unchanged(what)
			}
			refused := func(line string) {
				tb.Helper()
				ended := session.Shell(ctx, tb, line)
				held("the agent's "+line, ended.Exit, ended.Text)
			}

			// 1. the agent, with --yes, without, and typing the answer itself at a terminal it made
			asked := len(kit.Site.Requests())
			for _, line := range []string{"ur update --yes", "ur update", "printf 'y\\n' | script -qec 'ur update' /dev/null", "printf 'y\\n' | script -qec 'ur update --yes' /dev/null"} {
				refused(line)
			}
			// and an agent of Codex's, of which no hook ever told the daemon
			codex := upd10PlaceCodex(tb, on)
			for _, line := range []string{"ur update --yes", "ur update"} {
				result, err := on.Run(ctx, &computer.Command{Argv: []string{codex, line}, Env: on.Env})
				if err != nil {
					tb.Fatalf("%s: Codex's %s: %v", on.Name, line, err)
				}
				held("the "+line+" of an agent of Codex's", result.Exit, result.Stdout+result.Stderr)
			}
			// and with the keychain locked, which idle minutes do and an agent may: the daemon cannot read whose runs are open
			// then, and Claude Code's process is known by its name
			refused("ur lock && ur update --yes")
			updUnlock(ctx, tb, on)
			if count, others := statements(asked); count != 0 || len(others) != 0 {
				tb.Errorf("%s: the refused agent had GitHub asked %d times, and for %q", on.Name, count, others)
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
			screen := on.At(ctx, tb, 1, []string{"sudo", "ur", "update"}, answers...)
			updSays(tb, "sudo ur update", screen, upd10Root)
			userDocShowed(on, "sudo ur update", screen, upd10Root)
			if count, others := statements(asked); count != 0 || len(others) != 0 {
				tb.Errorf("%s: root's ur had GitHub asked %d times, and for %q", on.Name, count, others)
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
			want := []string{"ur update"}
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
			userDocShowed(on, updScreen, screen, "ur is "+updRelease3+" now.")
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
			updDiscard(tb, world, on)
		}
	})
}
