//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WASM-15 (INTEGRATION.md 10.10; DESIGN-COMPUTE.md §58.5.1): a Go app on Dana's laptop follows a folder that her desktop
// writes to, and has the new content of each file within the case's five seconds. Stopped and started again, it gets what
// it missed. Its own writes, 10,000 of them at once and a permission taken back are the core's go_app_watch_test.go and
// go_app_many_test.go.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	userWasm15Name = "menus"
	// the folder that it may use, with the one that it follows and one beside that
	userWasm15Folder = "kept"
	// from a push that stands to the program that has read the new content
	userWasm15ServedTimeout = 5 * time.Second
)

// The scenario's source: it prints each change of the menu with the file's content, and keeps how far it came.
const userWasm15Source = `// Follows the menu, whoever writes it.
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"

	ur "github.com/urnetwork/sidecar/ur"
)

const (
	menuPath = "/` + userWasm15Folder + `/menu"
	lastPath = "/` + userWasm15Folder + `/last"
)

func main() {
	last, version, err := ur.ReadFile(lastPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Fatal("no storage: ", err)
	}
	options := []ur.WatchOption{}
	if err == nil {
		options = append(options, ur.Since(ur.Version(last)))
	}
	watcher, err := ur.Watch(menuPath, options...)
	if err != nil {
		log.Fatal("no menu: ", err)
	}
	fmt.Println("follows the menu")
	for event := range watcher.Events {
		content := []byte{}
		if event.Op == ur.Created || event.Op == ur.Written {
			if content, _, err = ur.ReadFile(event.Path); err != nil {
				log.Fatal("no dish: ", err)
			}
		}
		fmt.Printf("%s %s: %s.\n", event.Op, event.Path, content)
		if version, err = ur.WriteFile(lastPath, []byte(event.Version), version); err != nil {
			log.Fatal("not noted: ", err)
		}
		fmt.Printf("noted %s\n", event.Path)
	}
	log.Fatal(watcher.Err())
}
`

// A followed folder on two computers. With chaos the storage restarts under the program that follows.
func TestE2eUserWasm15(t *testing.T) {
	git := requireUserGoCompiler(t)
	settings := defaultUserWeb1Settings()
	// ur go run has the terminal for as long as the Go app runs
	settings.TerminalTimeout = settings.CaseTimeout
	runUserWebWorld(t, newUserVariantRun(t, "WASM-15", userVariantHosted), settings, func(ctx context.Context, t testing.TB, world *userWeb1World) {
		journey, folder := world.pushUserGoApp(ctx, t, git, userWasm15Name, userWasm15Source)
		desktop := world.AddNative(ctx, t, "desktop")
		world.closing.joined(world, desktop)
		desktop.AwaitConfig(ctx, t, world.Phone.app.Core().ConfigFollower().Client().Pin().GetVersion())
		journey.awaitRepo(ctx, t, desktop)
		kitchen := &userWasm15Kitchen{clone: journey.clone(ctx, t, desktop)}
		// what lies beside the menu, which the program is told nothing of
		beside := world.privacy.Canary("beside-the-menu")

		terminal := world.Laptop.Terminal(ctx, t, "go", "run", folder)
		terminal.Await("Run it? [y/N] ")
		terminal.Answer("yes")
		if question := terminal.Await(", or Enter to stop] "); !strings.Contains(question, userWasm15Name+" wants to use the folder /"+userWasm15Folder+".") {
			t.Fatalf("the Go app asks for something else than its folder: %s", question)
		}
		terminal.Answer("Read and write")
		terminal.Await("follows the menu")
		world.userGoAppJoined(ctx, t, world.Laptop)

		soup, stew := world.privacy.Canary("soup"), world.privacy.Canary("stew")
		pushed := kitchen.pushes(ctx, t, map[string]string{"menu/first.md": soup, "list.md": beside})
		kitchen.told(ctx, t, terminal, pushed, "created", "first.md", soup)
		pushed = kitchen.pushes(ctx, t, map[string]string{"menu/first.md": stew, "menu/deep/second.md": soup})
		if world.run.Chaos {
			if err := world.World.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			world.run.AddFaults(1)
			// the storage was away, so its five seconds don't hold for this push
			pushed = time.Time{}
		}
		kitchen.told(ctx, t, terminal, pushed, "written", "first.md", stew)
		kitchen.told(ctx, t, terminal, pushed, "created", "deep/second.md", soup)
		pushed = kitchen.pushes(ctx, t, map[string]string{"menu/first.md": ""})
		kitchen.told(ctx, t, terminal, pushed, "removed", "first.md", "")

		if output, err := world.Laptop.run(ctx, "go", "stop", userWasm15Name); err != nil {
			t.Fatalf("stop the Go app: %v\n%s", err, output)
		}
		terminal.Finish()
		world.userGoAppLeft(ctx, t, world.Laptop)
		before := terminal.screen()
		salad, bread := world.privacy.Canary("salad"), world.privacy.Canary("bread")
		kitchen.pushes(ctx, t, map[string]string{"menu/third.md": salad, "list.md": beside + " again"})
		kitchen.pushes(ctx, t, map[string]string{"menu/deep/second.md": bread})
		terminal = world.Laptop.Terminal(ctx, t, "go", "run", folder)
		terminal.Await("follows the menu")
		again := userGoAppOn(world.Laptop) + ", started again"
		world.userGoAppJoinedAs(ctx, t, world.Laptop, again)
		// what it missed waits for it, however long it was away
		kitchen.told(ctx, t, terminal, time.Time{}, "created", "third.md", salad)
		kitchen.told(ctx, t, terminal, time.Time{}, "written", "deep/second.md", bread)
		pushed = kitchen.pushes(ctx, t, map[string]string{"menu/last.md": stew})
		kitchen.told(ctx, t, terminal, pushed, "created", "last.md", stew)
		if output, err := world.Laptop.run(ctx, "go", "stop", userWasm15Name); err != nil {
			t.Fatalf("stop the Go app: %v\n%s", err, output)
		}
		terminal.Finish()
		world.userGoAppLeftAs(ctx, t, world.Laptop, again)
		shown := before + terminal.screen()
		if told := userWasm15Told(shown); !slices.Equal(told, kitchen.want) {
			t.Errorf("the program was told\n%s\nwant\n%s", strings.Join(told, "\n"), strings.Join(kitchen.want, "\n"))
		}
		if strings.Contains(shown, beside) {
			t.Errorf("the program was told of the file beside the menu:\n%s", shown)
		}
		world.closing.Screens().Showed(world.Laptop.Name, "the Go app's changes", shown)
		world.closing.Screens().Says(world.Laptop.Name, "the Go app's changes", kitchen.want...)
		list := kitchen.clone.run(ctx, t, "show", "HEAD:"+userWasm15Folder+"/list.md")
		world.closing.Screens().Showed(desktop.Name, "the list beside the menu", list)
		world.closing.Screens().Says(desktop.Name, "the list beside the menu", beside+" again")
	})
}

// Who writes the menu, on the desktop.
type userWasm15Kitchen struct {
	clone *userStore1Clone
	// every line that the program is to print, sorted
	want []string
}

// Writes files into the program's folder by name, takes away those that are to be empty, and pushes them as one. Answers
// when the push stood.
func (self *userWasm15Kitchen) pushes(ctx context.Context, t testing.TB, nameContents map[string]string) time.Time {
	t.Helper()
	for name, content := range nameContents {
		path := filepath.Join(self.clone.dir, userWasm15Folder, filepath.FromSlash(name))
		if content == "" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(content), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	self.clone.run(ctx, t, "add", "--all", "--", userWasm15Folder)
	self.clone.run(ctx, t, "commit", "--quiet", "-m", "Today's menu")
	if err := self.clone.land(ctx); err != nil {
		t.Fatalf("%v\n%s", err, self.clone.native.recentLogs())
	}
	return time.Now()
}

// The program at terminal prints the change of the menu's file name with its content, within the case's five seconds of
// pushed where that is given, and then that it noted it. The files of one push come in any order.
func (self *userWasm15Kitchen) told(ctx context.Context, t testing.TB, terminal *userVariantTerminal, pushed time.Time, op string, name string, content string) {
	t.Helper()
	path := "/" + userWasm15Folder + "/menu/" + name
	line := fmt.Sprintf("%s %s: %s.", op, path, content)
	var served time.Duration
	for {
		screen := terminal.screen()
		at := strings.Index(screen, line)
		if 0 <= at && served == 0 {
			served = time.Since(pushed)
		}
		if 0 <= at && strings.Contains(screen[at:], "noted "+path) {
			break
		}
		select {
		case <-terminal.changed:
		case <-terminal.done:
			t.Fatalf("the program ended before it noted %q\n%s\n%s", line, terminal.screen(), terminal.native.recentLogs())
		case <-ctx.Done():
			t.Fatalf("the program didn't note %q: %v\n%s\n%s", line, ctx.Err(), terminal.screen(), terminal.native.recentLogs())
		}
	}
	if !pushed.IsZero() && userWasm15ServedTimeout < served {
		t.Errorf("the program had %s %s after its push", path, served.Round(time.Millisecond))
	}
	self.want = append(self.want, line)
	slices.Sort(self.want)
}

// The changes that the program printed, sorted.
func userWasm15Told(screen string) []string {
	told := []string{}
	for _, line := range strings.Split(screen, "\n") {
		line = strings.TrimSpace(line)
		for _, op := range []string{"created ", "written ", "removed ", "rescan "} {
			if strings.HasPrefix(line, op) {
				told = append(told, line)
			}
		}
	}
	slices.Sort(told)
	return told
}
