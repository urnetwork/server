//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-26: ur doctor beside data that only a command of the person's may touch.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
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
			on.RequireWordsOffered(t, on.SignedIn)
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

		// a repair of a path is his command alone. Nobody wrote against a folder's rules here, so it has nothing to do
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
	self.awaitMirrored(ctx, t)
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

// Waits until the computer, designated for its person's network, keeps whole the two repos that a mirror is for: the
// network's config and the person's vault.
func (self *userOffComputer) awaitMirrored(ctx context.Context, t testing.TB) {
	t.Helper()
	self.awaitStatus(ctx, t, "it mirrors all of its network", func(screen string) bool {
		kept := slices.DeleteFunc(strings.Split(screen, "\n"), func(line string) bool { return !strings.HasPrefix(line, "coverage: ") })
		return len(kept) == 2 && !slices.ContainsFunc(kept, func(line string) bool { return !strings.HasSuffix(line, " full") }) &&
			!strings.Contains(screen, "unmirrored: ")
	})
}

// What ur evs repair says once it wrote one path back.
var userDocRepaired = regexp.MustCompile(`^1 repair push\(es\), [1-9][0-9]* bytes; 1 journal unit\(s\) settled\n$`)

// INST-26's path that waits for its repair. Dana lets her first device change files in one folder alone, and a program on
// it that keeps to no rule writes over her note, which is in none. Claude Code on the laptop reads the note: it gets
// Dana's text, and the laptop journals the version it passed over as ignored. A mirror keeps her network's config and her
// vault and no repo of her files (DESIGN.md 11.13), so it is the read that finds it. ur doctor names the path with its
// command and leaves it, and ur evs repair writes Dana's note back.
func TestE2eUserInst26Repair(t *testing.T) {
	const against = "a text written against the rules"
	unshown := map[string]string{against: "no device of Dana's shows a version that her folder rules don't allow"}
	runUserDoc(t, &userDocCase{Name: "INST-26-repair", Host: 135, Variants: []string{"default"}, Unshown: unshown, Act: func(ctx context.Context, t testing.TB, world *userDocWorld, privacy *userVariantPrivacy) {
		laptop := world.NewRecorded(ctx, t, "laptop", "claude")
		world.Enroll(ctx, t, laptop, "claude")
		record := world.Record(ctx, t, laptop)
		note, phone := world.files[0], world.Phone.app.Core()
		repo := note.repoId.String()
		// with her network mirrored, the path is all that ur doctor has to name
		laptop.At(ctx, t, 0, []string{"ur", "indexer", "add", "--network=" + world.NetworkId().String()}, userOffAnswer{"[y/N] ", "yes"})
		world.statements = append(world.statements, "indexer_set by "+laptop.Name)
		laptop.awaitMirrored(ctx, t)
		// the lines of ur status about paths that wait
		waits := func(screen string) []string {
			return slices.DeleteFunc(strings.Split(screen, "\n"), func(line string) bool { return !strings.HasPrefix(line, "prefix: ") })
		}

		// 1. The rule, from Dana's phone, which made the repo.
		folders, err := phone.RepoFolders(ctx, &sidecar.RepoFoldersArgs{RepoId: note.repoId})
		if err != nil || !folders.Admin {
			t.Fatalf("the phone may not say who changes files in the note's repo: %+v, %v", folders, err)
		}
		first := world.Owner.Sidecar().Identity().SidecarId
		if err := phone.ChangeRepoFolders(ctx, &sidecar.RepoFoldersChangeArgs{RepoId: note.repoId, Change: sidecar.RepoFoldersSave, At: folders.At,
			Subject: first, Folders: []string{"drafts"}, Confirmed: true}); err != nil {
			t.Fatalf("the rule for Dana's first device: %v", err)
		}
		world.statements = append(world.statements, "repo_prefix_rules by "+userDocPhone)

		// 2. Her first device keeps to the rule by itself. The program on it doesn't, and evs, which knows of no rule, takes it.
		text := privacy.Canary(against)
		breachUserDocRules(ctx, t, world.Owner, note, text)
		note.later = append(note.later, &caseFileWrite{deviceName: userDocFirst, byteCount: len(text)})
		if err := world.closing.Surprises().Expect("a device that reads the note past the version against the rules says who wrote it",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventEvsAlarm)+" "+string(sidecar.SidecarEvsAlarmPrefixRule)+caseAlarmEnd, 1, 3); err != nil {
			t.Fatal(err)
		}
		// Dana's phone still shows her note
		var shown bytes.Buffer
		if _, err := phone.EvsClient().Repo(note.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: note.path, Fresh: true}, &shown); err != nil || shown.String() != note.text {
			t.Fatalf("the phone shows %q for the note, %v", shown.String(), err)
		}
		// and Claude Code on the laptop, which holds the rule by now, gets Dana's text
		laptop.awaitPosition(ctx, t, world.Owner.Follower().Client().Pin().GetVersion())
		script := userDocScript(privacy, "a prompt about the note")
		script.Tool, script.Args = "evs_read", map[string]any{"repo": repo, "path": note.path}
		read := string(laptop.Session(ctx, t, "claude", script).Result)
		world.Ran(script)
		if !strings.Contains(read, note.text) || strings.Contains(read, text) {
			t.Fatalf("Claude Code on the laptop reads for the note: %s", read)
		}
		userDocShowed(laptop, "the note as Claude Code reads it", read, note.text)
		record.AwaitRun(ctx, t, "claude", script)
		screen := laptop.awaitStatus(ctx, t, "a path waits for its repair", func(screen string) bool { return 0 < len(waits(screen)) })
		waiting := waits(screen)
		if len(waiting) != 1 || !strings.HasPrefix(waiting[0], "prefix:     repo "+repo+" ref ") ||
			!strings.HasSuffix(waiting[0], " "+note.path+": version 2 (write) ignored, signed by "+first.String()+"; waits for its repair") {
			t.Fatalf("ur status names %q", waiting)
		}

		// 3. ur doctor names the path with its command, which is no failure, and leaves it.
		screen = laptop.DoctorIdle(ctx, t, 0)
		requireUserDocFails(t, laptop, screen)
		if data, want := userDocData(screen), []string{"A path waits for its repair in repo " + repo + ". Data, not doctor's: ur evs repair " + repo}; !slices.Equal(data, want) {
			t.Errorf("ur doctor names the data %q, want %q", data, want)
		}
		if after := waits(laptop.Do(ctx, t, 0, "ur", "status")); !slices.Equal(after, waiting) {
			t.Errorf("after ur doctor ur status names %q, and before it %q", after, waiting)
		}

		// 4. The command that it names writes the note back, and the line is gone.
		if words := laptop.Do(ctx, t, 0, "ur", "evs", "repair", repo); !userDocRepaired.MatchString(words) {
			t.Fatalf("ur evs repair says %q", words)
		}
		note.later = append(note.later, &caseFileWrite{deviceName: laptop.Name, byteCount: len(note.text)})
		screen = laptop.DoctorIdle(ctx, t, 0)
		requireUserDocFails(t, laptop, screen)
		if data := userDocData(screen); len(data) != 0 {
			t.Errorf("after the repair ur doctor names the data %q", data)
		}
		if after := waits(laptop.Do(ctx, t, 0, "ur", "status")); len(after) != 0 {
			t.Errorf("after the repair ur status names %q", after)
		}
	}})
}

// Writes text over file from device, once it holds the folder rules of the file's repo, without asking them: what a
// program sends that keeps to none. The device asks them again after.
func breachUserDocRules(ctx context.Context, t testing.TB, device *sidecart3.T3Device, file *userDocFile, text string) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		if state := device.Follower().VerifiedState(); state == nil || len(state.Repo(file.repoId).GetPrefixRules()) == 0 {
			return errors.New("it holds no rules of the repo")
		}
		return nil
	}); err != nil {
		t.Fatalf("Dana's first device never hears of the rules: %v", err)
	}
	client, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	defer client.EnablePrefixRules(device.Sidecar().EvsPrefixRulesArgs())
	rules := device.Sidecar().EvsPrefixRulesArgs()
	write := func() error {
		_, err := client.Repo(file.repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: file.path, Content: strings.NewReader(text), Size: int64(len(text))})
		return err
	}
	var refused *sidecar.EvsPrefixRuleError
	if err := write(); !errors.As(err, &refused) || refused.Detail != sidecar.EvsPrefixDetailRefused {
		t.Fatalf("Dana's first device writes the note against her rule: %v", err)
	}
	rules.AllowWrite = func(*sidecar.AclPrefixWrite) sidecar.AclPrefixWriteDecision {
		return sidecar.AclPrefixWriteDecision{AclDecision: sidecar.AclDecision{Allowed: true}}
	}
	client.EnablePrefixRules(rules)
	if err := write(); err != nil {
		t.Fatalf("the program's write: %v", err)
	}
}
