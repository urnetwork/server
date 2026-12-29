//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-9: the daily checks a person or an administrator turned off, on a computer two people share, whose time the case
// lets pass (user_upd_daily_test.go).

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The administrator's settings of ur update, and how long the case leaves the checks off.
const (
	upd9Administrators = "/etc/ur/update.json"
	// The whole days Dana's checks are off alone, and then everyone's.
	upd9DayCount    = 7
	upd9AllDayCount = 3
	// The day after which her computer is looked for on her phone. The services keep the machine's time while the
	// computer's passes, so its sign-in, seven days long, is not renewed and ends with the seventh.
	upd9LiveDay = 5
)

// Nil once each of a person's daemons has opened their update state's lock since the writes at from, as every look at
// the schedule does first, also one that finds the checks off.
func upd9Looked(t testing.TB, on *userOffComputer, person *upd8Person, from int) error {
	t.Helper()
	writes := on.Writes()[from:]
	for _, pid := range person.daemons(t, on) {
		if !slices.ContainsFunc(writes, func(write computer.Write) bool {
			return write.Pid == pid && write.Path == on.HomeOf(person.name)+"/.local/state/ur/update.lock"
		}) {
			return fmt.Errorf("%s's daemon %d has not looked at the update state", person, pid)
		}
	}
	return nil
}

// UPD-9. Dana turns her daily checks off: for seven days neither of her daemons asks GitHub anything, while sam's asks once
// a day. An administrator's file then stops sam's too, and wins over his own setting; her own ur update still checks. With
// the file gone and hers on again, a check comes within the day.
func TestE2eUserUpd9(t *testing.T) {
	run := newUserVariantRun(t, "UPD-9", "default")
	closing := newCaseClose(t, "UPD-9", nil)
	kit := newReleaseKit(t, 129)
	pair := kit.pair(t, 1)
	old := kit.promote(t, updMake(t, kit, pair, updRelease2, nil, nil))
	// only its statement and sums are read
	next := updMake(t, kit, pair, updRelease3, computetest.FakeReleaseStub(&computetest.FakeReleaseStubArgs{Version: updRelease3}), nil)
	settings := DefaultUserVariantSettings(userVariantHosted)
	settings.Ingress.CertificateLifetime = 2 * upd8DayCount * upd8Day
	runUpd(t, run, closing, kit, old, settings, func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		dana := &upd8Person{id: 1000, instances: []string{"default", "work"}, made: map[int]int{}}
		// his daemon's requests come through a proxy of the site's, so each is known for his
		sam := &upd8Person{name: "sam", id: 1001, instances: []string{"default"}, proxied: true, made: map[int]int{}}

		on := world.LayOut(tb, "debian", computetest.FakeInstallByScript, &computer.Args{Others: []string{"sam"}, ClockMoves: true})
		updInstall(ctx, tb, on, computer.SudoFree)
		clock, installed := &upd8Clock{}, len(kit.Site.Requests())
		clock.moved(on)
		updJoinAhead(ctx, tb, world, on)
		on.Do(ctx, tb, 0, "ur", "--instance=work", "install-daemon")
		proxy, err := kit.Site.Proxy("127.0.0.1:0")
		if err != nil {
			tb.Fatal(err)
		}
		environ := slices.DeleteFunc(updEnviron(on, "sam"), func(pair string) bool {
			return strings.HasPrefix(pair, "HTTPS_PROXY=") || strings.HasPrefix(pair, "NO_PROXY=")
		})
		if result, err := on.Run(ctx, &computer.Command{Argv: []string{"ur", "install-daemon"}, Person: "sam", Env: append(environ, "HTTPS_PROXY="+proxy)}); err != nil || result.Exit != 0 {
			tb.Fatalf("sam's ur install-daemon: %v\n%+v", err, result)
		}
		drawn := func(person *upd8Person, after time.Time) error {
			if next := updStateOf(tb, on, person.name).NextCheckAt; !next.After(after) {
				return fmt.Errorf("the minute drawn for %s's next check is %s:\n%s", person, next, person.service(on, "default", "log"))
			}
			return nil
		}
		// the first check of each comes within the hour, and finds nothing new
		started := on.Now()
		updPass(ctx, tb, on, 2*time.Minute, func() error { return errors.Join(drawn(dana, time.Time{}), drawn(sam, time.Time{})) })
		upd8Through(ctx, tb, on, clock, []*upd8Person{dana, sam}, started.Add(time.Hour+upd8Room))
		for _, person := range []*upd8Person{dana, sam} {
			if state := updStateOf(tb, on, person.name); state.Result != "up to date" {
				tb.Fatalf("%s's first check says %+v", person, state)
			}
		}

		kept := func(person *upd8Person) string {
			tb.Helper()
			data, err := on.ReadFile(on.HomeOf(person.name) + "/.local/state/ur/update.json")
			if err != nil {
				tb.Fatal(err)
			}
			return string(data)
		}
		// the checks among the requests from one index on, each by its question for the newest statement, by whether they came through sam's proxy
		checks := func(from int, proxied bool) []*computetest.FakeFileRequest {
			return slices.DeleteFunc(kit.Site.RequestsSince(from), func(request *computetest.FakeFileRequest) bool {
				return request.Address() != computetest.FakeReleaseStatementUrl || request.Proxied != proxied
			})
		}

		// 1. 0.4.3 comes out, and hers are off
		kit.promote(t, next)
		words := on.Do(ctx, tb, 0, "ur", "update", "--daily", "off")
		updSays(tb, "ur update --daily off", words, "ur no longer checks for updates by itself. ur update still checks when you run it.\n")
		userDocShowed(on, "ur update --daily off", words, "ur no longer checks for updates by itself.")
		off, start, before, hers := len(kit.Site.Requests()), on.Now(), len(sam.due), kept(dana)
		for day := range upd9DayCount {
			end := start.Add(time.Duration(day+1) * upd8Day)
			upd8Through(ctx, tb, on, clock, []*upd8Person{sam}, end)
			writes := len(on.Writes())
			updPass(ctx, tb, on, max(0, end.Sub(on.Now())), func() error { return upd9Looked(tb, on, dana, writes) })
			clock.moved(on)
			if day+1 == upd9LiveDay {
				updUnlock(ctx, tb, on)
				func() {
					ctx, cancel := userOffStep(ctx)
					defer cancel()
					on.AwaitListed(ctx, tb, true)
				}()
			}
		}
		for _, request := range kit.Site.RequestsSince(off) {
			if !request.Proxied {
				tb.Errorf("with Dana's checks off, %s was asked for beside sam's proxy, at %s", request.Address(), clock.at(request.At))
			}
		}
		if now := kept(dana); now != hers {
			tb.Errorf("with Dana's checks off her update state was\n%s\nand is\n%s", hers, now)
		}
		days := []string{}
		for _, request := range checks(off, true) {
			days = append(days, clock.at(request.At).Format(time.DateOnly))
		}
		// of the days between the first and the last, which are cut, each has its one check
		whole := []string{}
		for day := start.UTC().Truncate(upd8Day).Add(upd8Day); !day.Add(upd8Day).After(start.Add(upd9DayCount * upd8Day)); day = day.Add(upd8Day) {
			whole = append(whole, day.Format(time.DateOnly))
		}
		if len(whole) < upd9DayCount-1 {
			tb.Fatalf("the case passed only the days %q whole", whole)
		}
		for _, day := range whole {
			if count := len(slices.DeleteFunc(slices.Clone(days), func(each string) bool { return each != day })); count != 1 {
				tb.Errorf("sam's daemon checked %d times on %s, want once: %q", count, day, days)
			}
		}
		if made := len(sam.due) - before; made != len(days) {
			tb.Errorf("sam's daemon was due %d times and asked %d times", made, len(days))
		}
		out := "update:     ur " + updRelease3 + " is out (this is " + updRelease2 + "): ur update\n"
		updSays(tb, "sam's ur status", updAs(ctx, tb, on, "sam", 0, "ur", "status"), out)
		updSaysNot(tb, "Dana's ur status", on.Do(ctx, tb, 0, "ur", "status"), updRelease3)

		// 2. the administrator's file stops everyone's, whatever each set
		if err := on.WriteFile(upd9Administrators, []byte("{\"daily\": \"off\"}\n"), 0o644); err != nil {
			tb.Fatal(err)
		}
		stopped, his := len(kit.Site.Requests()), kept(sam)
		words = updAs(ctx, tb, on, "sam", 1, "ur", "update", "--daily", "on")
		updSays(tb, "sam's ur update --daily on", words, "refused: daily checks stay off: "+upd9Administrators+", which an administrator writes, turns daily checks off for everyone on this computer, and it wins")
		for range upd9AllDayCount {
			writes := len(on.Writes())
			updPass(ctx, tb, on, upd8Day, func() error {
				return errors.Join(upd9Looked(tb, on, dana, writes), upd9Looked(tb, on, sam, writes))
			})
			clock.moved(on)
		}
		for _, request := range kit.Site.RequestsSince(stopped) {
			tb.Errorf("with everyone's checks off, %s was asked for at %s, through sam's proxy %t", request.Address(), clock.at(request.At), request.Proxied)
		}
		for _, each := range []struct {
			person *upd8Person
			state  string
		}{{person: dana, state: hers}, {person: sam, state: his}} {
			if now := kept(each.person); now != each.state {
				tb.Errorf("with everyone's checks off %s's update state was\n%s\nand is\n%s", each.person, each.state, now)
			}
		}

		// 3. she asks herself
		updLosesFile(ctx, tb, world, on, 0, 1, updReads(updRelease3)...)
		asked := len(kit.Site.Requests())
		words = on.Do(ctx, tb, 2, "ur", "update", "--check")
		updSays(tb, "Dana's ur update --check", words, "ur "+updRelease3+" is out (this is "+updRelease2+")")
		userDocShowed(on, "ur update --check", words, "ur "+updRelease3+" is out (this is "+updRelease2+")")
		if own, others := checks(asked, false), checks(asked, true); len(own) != 1 || len(others) != 0 {
			tb.Errorf("her check asked for the statement %d times, and sam's daemon %d times", len(own), len(others))
		}

		// also: the file gone and hers on again, a check of hers comes within the day. The computer was left alone for days, and
		// ur knows her for the person still
		if err := os.Remove(on.Host(upd9Administrators)); err != nil {
			tb.Fatal(err)
		}
		again, turned := len(kit.Site.Requests()), on.Now()
		updSays(tb, "ur update --daily on", on.Do(ctx, tb, 0, "ur", "update", "--daily", "on"), "ur checks for updates once a day: the next check comes within the day.\n")
		updPass(ctx, tb, on, 2*time.Minute, func() error { return errors.Join(drawn(dana, turned), drawn(sam, turned)) })
		clock.moved(on)
		upd8Through(ctx, tb, on, clock, []*upd8Person{dana, sam}, turned.Add(upd8Day+upd8Room))
		if own := checks(again, false); len(own) == 0 || clock.at(own[0].At).After(turned.Add(upd8Day+upd8Room)) {
			tb.Errorf("her checks were turned on at %s, and her daemons asked for the statement %d times by %s", turned, len(own), on.Now())
		}
		updSays(tb, "Dana's ur status", on.Do(ctx, tb, 0, "ur", "status"), out)

		if err := kit.Site.CheckAnonymous(installed, "dana", "sam", "debian", on.Binding.SidecarId.String(), on.Binding.ClientId.String()); err != nil {
			tb.Error(err)
		}
		on.RequireLive(tb)
		tb.Logf("the end of Dana's daemon's log:\n%s", dana.service(on, "default", "log"))
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
	})
}
