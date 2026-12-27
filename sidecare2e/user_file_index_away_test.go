//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FILE-1's repo that grew while no computer kept its index: Dana's other computer saves past both bounds of what one
// find reads of a repo's own log, 256 saves and 4,096 changed names, and her laptop's daemon was off all that time. Her
// phone's find says the repo is being indexed and never answers a short list as if it were whole. Then the laptop's
// daemon runs again, and by its own timer, with no hand on it, brings the names up; the phone finds the first file and
// the last, and so does ur find on the laptop.

package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How much sooner than a person's the laptop's daemon looks: it waits a minute after its start, looks every hour, and
// leaves a save 10 minutes to the device that made it. The loop and all it does are the daemon's.
func quickenUserFileIndexes(_ string, device *sidecar.SidecarSettings) {
	settings := sidecar.DefaultRepoIndexSettings()
	settings.StartWait, settings.TickInterval, settings.LookInterval = time.Second, time.Second, 5*time.Second
	settings.Backfill.BackfillAge = 5 * time.Second
	device.RepoIndex = settings
	// ur daemon's own setting: the computer keeps the indexes of what it may write
	device.Search.RemoteServe = true
}

// FILE-1 after a long time away: what this file's head tells.
func TestE2eUserFile1IndexedAfterLongAway(t *testing.T) {
	fixture := defaultUserFileSettings()
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-1", name: "dana-returns",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckOnce:   "the case only finds; the files it finds are its fixture's and are counted where it makes them",
			sidecartest.CaseCheckRecord: "the case reads the agent's signed session on the phone",
		},
		configure: func(world *userToolWorldSettings) {
			world.ComputerCount, world.Timeout, world.ConfigureComputer = 2, 9*time.Minute, quickenUserFileIndexes
		},
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		notes := reach.addRepo(ctx, t, "notes")
		// hundreds of saves in a row are more than one drive's writes pay for
		reach.World.AllotWrites(t, worldWriteBudgetOf(fixture.NotesDriveCount))

		// the other computer keeps no index of what it saves
		studio, err := reach.network.Devices()[1].EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultT3(t, ctx, "the other computer's format-2 admission", func(context.Context) (bool, error) {
			return studio.Format2Admitted(), nil
		})
		bounds := sidecar.DefaultEvsSettings()
		saveCount := bounds.NamePushCount + 4
		fileCount := bounds.NameChangeCount/saveCount + 1
		path := func(save, file int) string { return fmt.Sprintf("day-%03d/page-%02d.md", save, file) }
		repo, started := studio.Repo(notes.id), time.Now()
		for save := range saveCount {
			writes := []*sidecar.EvsPathWrite{}
			for file := range fileCount {
				writes = append(writes, &sidecar.EvsPathWrite{Path: path(save, file), Content: strings.NewReader(fmt.Sprintf("Page %d of day %d.\n", file, save))})
			}
			if _, err := repo.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: writes}); err != nil {
				t.Fatalf("save %d of %d on the other computer: %v", save+1, saveCount, err)
			}
		}
		t.Logf("made %d saves of %d files in %v", saveCount, fileCount, time.Since(started).Round(time.Millisecond))

		phone, closing := reach.phone.app, reach.closing
		first, last := reach.phoneUrl(ctx, t, notes, path(0, 0)), reach.phoneUrl(ctx, t, notes, path(saveCount-1, fileCount-1))
		// all that the phone's last find shows: its files, then what it did not search
		phoneShows := ""
		find := func(url string) (found bool, coverage []string) {
			result := findUserFiles(t, phone, map[string]any{"pattern": "**/" + url[strings.LastIndex(url, "/day-")+1:]})
			phoneShows = strings.Join(slices.Concat(result.Lines(), result.Coverage), "\n")
			return slices.Contains(userFoundPaths(result), url), result.Coverage
		}
		indexing := func(coverage []string) bool {
			return slices.ContainsFunc(coverage, func(line string) bool { return strings.Contains(line, "indexing") })
		}

		// with the laptop off, the phone doesn't take what it can read for all there is
		awaitPassiveVaultWithinT3(t, ctx, time.Minute, "the phone to say the repo is being indexed", func(context.Context) (bool, error) {
			foundFirst, coverage := find(first)
			if foundFirst && !indexing(coverage) {
				return false, fmt.Errorf("a find past its bounds gives %s and says %q", first, coverage)
			}
			return indexing(coverage), nil
		})
		closing.Screens().Showed("phone", "a find while the laptop was off", phoneShows)
		closing.Screens().Says("phone", "a find while the laptop was off", "indexing")

		// the laptop's daemon is back, and does the rest by itself
		reach.desk.core.KeepRepoIndexesForTest(t, reach.writer)
		returned := time.Now()
		var coverage []string
		awaitPassiveVaultWithinT3(t, ctx, 3*time.Minute, "the phone to find the repo's first file and its last", func(context.Context) (bool, error) {
			foundFirst, after := find(first)
			foundLast, _ := find(last)
			coverage = after
			return foundFirst && foundLast && !indexing(after), nil
		})
		t.Logf("the phone found all of it %v after the laptop came back: %q", time.Since(returned).Round(time.Millisecond), coverage)

		// each day's page is there under its own name, and one more save after it is found too
		for _, save := range []int{1, saveCount / 2, saveCount - 2} {
			url := reach.phoneUrl(ctx, t, notes, path(save, 0))
			if found, coverage := find(url); !found {
				t.Errorf("the phone does not find %s, and says %q", path(save, 0), coverage)
			}
		}
		const todayPage = "day-999/page-00.md"
		if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: todayPage, Content: strings.NewReader("Today.\n"), Size: 7}); err != nil {
			t.Fatal(err)
		}
		today := reach.phoneUrl(ctx, t, notes, todayPage)
		awaitPassiveVaultT3(t, ctx, "the phone to find today's page", func(context.Context) (bool, error) {
			found, coverage := find(today)
			return found && !indexing(coverage), nil
		})

		// the laptop's agent finds the last page too
		const ask, answer = "Find the last page of the notes.", "It is there."
		desk, page := reach.desk, path(saveCount-1, fileCount-1)
		agent := desk.newAgent(ctx, "dana-returns", userBot1Tools()...)
		desk.script(
			userFileStep(&computetest.ScriptedMatch{UserText: ask}, userToolScriptedCall(t, "page", "find", map[string]any{"pattern": "**/" + page, "path": notes.remote})),
			userFileSays(userFileAfter("page"), answer))
		if rows := userFileRows(t, desk.prompt(ctx, agent, ask), "page"); !strings.HasPrefix(rows[0], notes.url(page)) || strings.Contains(strings.Join(rows, "\n"), "indexing") {
			t.Errorf("the agent's find of the last page printed %v", rows)
		}
		closing.Screens().Showed("laptop", "the app's view of the runs", desk.events.shown())
		closing.Screens().Says("laptop", "the app's view of the runs", notes.url(page), answer)

		// in the end her phone and her laptop's terminal each show the first page, the last and today's, and call none of it
		// unsearched
		for _, name := range []string{path(0, 0), page, todayPage} {
			closing.Plant(closing.currentCapture(), "a file's name", name)
			url := reach.phoneUrl(ctx, t, notes, name)
			if found, coverage := find(url); !found || indexing(coverage) {
				t.Errorf("in the end the phone's find of %s shows %q", name, phoneShows)
			}
			closing.Screens().Showed("phone", "a find once the laptop was back", phoneShows)
			closing.Screens().Says("phone", "a find once the laptop was back", url)
			if rows, beside := reach.urFind(ctx, t, "**/"+name, "--path="+notes.remote); !strings.HasPrefix(rows[0], notes.url(name)) || beside != "" {
				t.Errorf("in the end ur find of %s printed %v, and beside it %q", name, rows, beside)
			}
			closing.Screens().Says("laptop", "ur find", notes.url(name))
		}
		closing.Plant(closing.currentCapture(), "a file's text", "Page 0 of day 0.")
		closing.settings.Privacy.UnshownKindReasons["a file's text"] = "the case finds files by name and opens none"
	})
}
