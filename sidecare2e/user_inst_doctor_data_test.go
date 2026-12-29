//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-26: ur doctor beside data that only a command of the person's may touch.

package sidecare2e

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What of <state> a fix of ur doctor's may differ in: the harness's own seal and its record of the skills, which are the
// fix, and what the daemon writes while it runs: how far it has read a repo's log among it, since ur doctor asks it for
// the sessions of the person's record, and that it leases a repo's changes, which it does for the person's record once a
// computer that just joined a store holds its key (RecordEvsStreams.leaseRepo). requireUserDocWrote holds, by each write
// of each process, that ur doctor itself wrote none of these. The case holds the repo with the person's own file to no
// change at all.
var userDocStateChange = regexp.MustCompile(`^changed harness/([a-z]+/)?claude\.json$|^(gone|changed|new) support-log/[0-9-]+\.seg$|^(gone|changed|new) log/ur\.log(\.[0-9])?$|` +
	`^(changed|new) net/[0-9a-f-]+/subprotocol/push-versions$|^(gone|changed|new) bridge/[0-9a-f-]+(-network-[0-9a-f]+)?/(posture|state-[0-9]+)$|` +
	`^(changed|new) net/[0-9a-f-]+/(evs/(pins|subscriptions)|record/read)/[0-9a-f-]+$`)

// The notes of a report that leave data to a command of its own.
func userDocData(screen string) []string {
	return slices.DeleteFunc(userDocLines(screen, "·"), func(line string) bool { return !strings.Contains(line, "Data, not doctor's") })
}

// Sam's laptop holds data that waits for a command of his, and Claude Code's entry was edited. ur doctor names both,
// one yes writes the entry back, and the data is byte for byte as it was, with no command of it run.
//
// store: the laptop had an island with a repo and then joined the desktop's store, which brought the repo along by the
// same yes (owner decision 1593), so no store of the laptop's must move any more. island: the laptop's island is the store
// in use, and nothing of it waits.
func TestE2eUserInst26(t *testing.T) {
	runUserDoc(t, &userDocCase{Name: "INST-26", Host: 126, Variants: []string{userVariantStore, userVariantIsland}, Act: func(ctx context.Context, t testing.TB, world *userDocWorld, privacy *userVariantPrivacy) {
		island := func(name string) *userOffComputer {
			on := world.NewComputer(ctx, t, name, computetest.FakeInstallByScript, nil, "claude")
			on.SignIn(ctx, t)
			on.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
			world.names[on.Binding.SidecarId] = name
			on.Do(ctx, t, 0, "ur", "install", "--yes", "claude")
			return on
		}
		laptop := island("laptop")
		text := privacy.Canary("a file of the repo") + "\n"
		address := world.Push(ctx, t, laptop, text)
		clone := laptop.Home() + "/again"
		laptop.Do(ctx, t, 0, "git", "clone", "--quiet", address, clone)
		data, err := laptop.ReadFile(clone + "/plan.txt")
		if err != nil {
			t.Fatal(err)
		}
		userDocShowed(laptop, "a clone's plan.txt", string(data), text)
		network := world.NetworkId().String()
		// a network has no indexer until somebody makes a device one, so nothing of it is mirrored
		unmirrored := "No indexer mirrors all of network " + network + ". Data, not doctor's: ur indexer add --network=" + network
		// the computer whose store it is keeps no mirror of it
		holds := unmirrored + " on another computer"
		waits := []string{holds}
		repoId := address[strings.LastIndex(address, ":")+1:]
		if world.Settings.Variant == userVariantIsland {
			requireUserDocFails(t, laptop, laptop.DoctorIdle(ctx, t, 0))
		} else {
			desktop := island("desktop")
			desktop.At(ctx, t, 0, []string{"ur", "indexer", "add", "--store"}, userOffAnswer{"[y/N] ", "yes"})
			desktop.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
			if data := userDocData(laptop.DoctorIdle(ctx, t, 0)); !slices.Equal(data, waits) {
				t.Errorf("before it joins, ur doctor names the laptop's data %q, want %q", data, waits)
			}
			if shown := laptop.Join(ctx, t, desktop); !strings.Contains(shown, "Comes along: 1 repository, ") || !strings.Contains(shown, "Everything is in your network's storage.") {
				t.Fatalf("the laptop's join does not bring its repo along:\n%s", shown)
			}
			waits = []string{unmirrored}
			// the desktop holds the store everybody uses, and no store of its waits
			screen := desktop.DoctorIdle(ctx, t, 0)
			requireUserDocFails(t, desktop, screen)
			requireUserDocSays(t, desktop, screen, "✓ Sign-in and keys")
			if data := userDocData(screen); !slices.Equal(data, []string{holds}) {
				t.Errorf("ur doctor names the desktop's data %q, want %q", data, holds)
			}
		}

		laptop.DoctorWithoutHost(ctx, t, world.run)

		// 1. The harness entry fails with its fix, and the data is named with its command, which is no failure.
		healthy := userDocHarnessFiles(t, laptop)
		laptop.Edit(t, ".claude.json", `"command": "`+userDocUr+`"`, `"command": "`+laptop.Home()+`/bin/my-ur"`)
		before := userOffFiles(t, laptop, laptop.State(), nil)
		daemons, writes, started := laptop.daemons(t), len(laptop.Writes()), len(laptop.Execs())

		// 2. One preview of the one fix, which deletes nothing, and one yes.
		screen := laptop.Doctor(ctx, t, 0, userOffAnswer{"Apply this fix? [y/N] ", "y"})
		requireUserDocFails(t, laptop, screen, "claude: ur's entries or skills changed")
		requireUserDocSays(t, laptop, screen, "✓ Fixed claude: ur's entries or skills changed")
		if data := userDocData(screen); !slices.Equal(data, waits) {
			t.Errorf("ur doctor names the data %q, want %q", data, waits)
		}
		fixes := userDocSection(screen, userDocProposed)
		if len(fixes) == 0 || fixes[0] != "Restore claude from ur install's template and check the seal." || userDocSection(screen, userDocForYou) != nil {
			t.Errorf("the preview is %q:\n%s", fixes, screen)
		}
		// of the diff, the one line that is not ur install's goes
		gone := slices.DeleteFunc(slices.Clone(fixes), func(line string) bool { return !strings.HasPrefix(line, "-") || strings.HasPrefix(line, "--- ") })
		if len(gone) != 1 || !strings.Contains(gone[0], laptop.Home()+"/bin/my-ur") {
			t.Errorf("the preview takes out %q", gone)
		}
		requireUserDocWrote(t, laptop, daemons, writes)
		if ran := laptop.UrRan(started); len(ran) != 1 || !strings.HasSuffix(ran[0], "ur doctor") {
			t.Errorf("ur doctor ran %q", ran)
		}
		if changes := userOffChanges(healthy, userDocHarnessFiles(t, laptop)); len(changes) != 0 {
			t.Errorf("the entry is not as ur install wrote it: %q", changes)
		}

		// 3. The store, the journal and everything else of <state> are as they were.
		relative := func(files map[string]string) map[string]string {
			named := map[string]string{}
			for name, file := range files {
				named[strings.TrimPrefix(name, laptop.State()+"/")] = file
			}
			return named
		}
		for _, change := range userOffChanges(relative(before), relative(userOffFiles(t, laptop, laptop.State(), nil))) {
			if !userDocStateChange.MatchString(change) || strings.Contains(strings.ReplaceAll(change, "-", ""), strings.ReplaceAll(repoId, "-", "")) {
				t.Errorf("ur doctor's fix changed the data: %s", change)
			}
		}
		screen = laptop.DoctorIdle(ctx, t, 0)
		requireUserDocFails(t, laptop, screen)
		if data := userDocData(screen); !slices.Equal(data, waits) {
			t.Errorf("after the fix ur doctor names the data %q, want %q", data, waits)
		}

		// what the laptop's daemon said is there to read, and nothing of his file is in it
		if said, err := laptop.ReadFile(laptop.State() + "/log/ur.log"); err != nil || !strings.Contains(string(said), "the daemon started") || strings.Contains(string(said), strings.TrimSpace(text)) {
			t.Errorf("the daemon's own log (%v): %s", err, said)
		}

		// a repair of the repo is his command alone, and there is nothing in it to put back
		if words := laptop.Do(ctx, t, 0, "ur", "evs", "repair", repoId); words != "0 repair push(es), 0 bytes; 0 journal unit(s) settled\n" {
			t.Errorf("ur evs repair says %q", words)
		}
		if world.Settings.Variant == userVariantStore {
			laptop.Mirror(ctx, t, network, unmirrored)
		}
		laptop.AwaitListed(ctx, t, true)
	}})
}

// The command ur doctor names for a network no indexer mirrors is the person's to run. It clears that line alone, once
// the device keeps whole what a mirror is for, the network's config and the person's vault, and the line comes back with
// the designation retired.
func (self *userOffComputer) Mirror(ctx context.Context, t testing.TB, network string, unmirrored string) {
	t.Helper()
	others := slices.DeleteFunc(userDocData(self.DoctorIdle(ctx, t, 0)), func(line string) bool { return line == unmirrored })
	alone := "unmirrored: network " + network + ": no indexer is designated for mirror"
	self.awaitStatus(ctx, t, "no indexer mirrors its network", func(screen string) bool { return strings.Contains(screen, alone) })
	named := strings.Fields(unmirrored[strings.Index(unmirrored, "ur indexer add"):])
	self.At(ctx, t, 0, named, userOffAnswer{"[y/N] ", "yes"})
	self.awaitStatus(ctx, t, "it mirrors all of its network", func(screen string) bool {
		kept := slices.DeleteFunc(strings.Split(screen, "\n"), func(line string) bool { return !strings.HasPrefix(line, "coverage: ") })
		return len(kept) == 2 && !slices.ContainsFunc(kept, func(line string) bool { return !strings.HasSuffix(line, " full") }) &&
			!strings.Contains(screen, "unmirrored: ")
	})
	if data := userDocData(self.DoctorIdle(ctx, t, 0)); !slices.Equal(data, others) {
		t.Errorf("with its network mirrored, ur doctor names the data %q, want %q", data, others)
	}
	self.At(ctx, t, 0, []string{"ur", "indexer", "rm", "--network=" + network}, userOffAnswer{"[y/N] ", "yes"})
	self.awaitStatus(ctx, t, "its designation is retired", func(screen string) bool {
		return strings.Contains(screen, alone) && !strings.Contains(screen, "coverage:   repo ")
	})
	if data := userDocData(self.DoctorIdle(ctx, t, 0)); !slices.Equal(data, append(slices.Clone(others), unmirrored)) {
		t.Errorf("with no indexer left, ur doctor names the data %q, want %q and %q", data, others, unmirrored)
	}
}

// INST-26's note no daemon can come to at launch: a path its mirror journalled as ignored, and ur evs repair clearing it.
func TestE2eUserInst26Repair(t *testing.T) {
	t.Skip("no path is ever ignored: only a prefix write rule makes a mirror journal one, and those rules are off past launch " +
		"(owner decision 586, QD-1032), so ur doctor has no path to name and ur evs repair turns every repair down")
}
