//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-8: thirty days of the daily check on a computer two people share, whose time the case lets pass, and what each
// request says of who made it: nothing (user_upd_computer_test.go).

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How UPD-8 lets its thirty days pass.
const (
	// A day of the computer's.
	upd8Day = 24 * time.Hour
	// The whole days a person's checks are counted over.
	upd8DayCount = 30
	// How long before a drawn minute time stops passing at once, so a check before its minute is seen.
	upd8Lead = time.Second
	// How far the clock a daemon waits by and the computer's own may be apart, within that lead.
	upd8ClockSkew = 100 * time.Millisecond
	// How near a check may be while the case does something else.
	upd8Room = 10 * time.Minute
	// Of thirty minutes drawn from a day's 1440 this many differ, but once in a hundred thousand runs.
	upd8MinuteCount = 25
	// The day the newer release comes out, and the one she updates on. Her sign-in lasts seven days and the services' own
	// clocks stand, so the update is within them and her daemon is on the network until past it.
	upd8OutDay    = 3
	upd8UpdateDay = 5
)

// The hosts of the list this world's ur has that no service here answers for. `ur status` tries each host of its list once,
// with a handshake that sends nothing after it (DESIGN.md §18.9).
var upd8Unserved = []string{"api-certspotter-com.store-five.example:10443", "compute.store-five.example:10443", "crt-sh.store-five.example:10443", "ur-io.store-five.example:10443"}

// One of the computer's people, and their daemons.
type upd8Person struct {
	// Empty is Dana.
	name      string
	id        int
	instances []string
	// Whether HTTPS_PROXY names a proxy for GitHub in this person's daemons.
	proxied bool
	// The minutes drawn for the checks the case waited for, by the computer's clock.
	due []time.Time
	// How many of those each daemon made, by its process.
	made map[int]int
}

// The person's name.
func (self *upd8Person) String() string {
	if self.name == "" {
		return "dana"
	}
	return self.name
}

// What the unit of an instance keeps: its process id as pid, all it said as log.
func (self *upd8Person) service(on *userOffComputer, instance string, kind string) string {
	data, _ := os.ReadFile(on.Host(fmt.Sprintf("/run/user/%d/units/ur@%s.service.%s", self.id, instance, kind)))
	return strings.TrimSpace(string(data))
}

// The processes of this person's daemons, each of which must run.
func (self *upd8Person) daemons(t testing.TB, on *userOffComputer) []int {
	t.Helper()
	pids := []int{}
	for _, instance := range self.instances {
		pid, err := strconv.Atoi(self.service(on, instance, "pid"))
		if err != nil {
			t.Fatalf("%s's daemon %s does not run: %v\n%s", self, instance, err, self.service(on, instance, "log"))
		}
		pids = append(pids, pid)
	}
	return pids
}

// The computer's time over the case: how far its clock was from the machine's, from each moment of the machine's on.
type upd8Clock struct {
	from    []time.Time
	offsets []time.Duration
}

// Notes that time has passed on the computer.
func (self *upd8Clock) moved(on *userOffComputer) {
	now := time.Now()
	self.from, self.offsets = append(self.from, now), append(self.offsets, on.Now().Sub(now))
}

// What the computer's clock showed at a moment of the machine's.
func (self *upd8Clock) at(machine time.Time) time.Time {
	offset := time.Duration(0)
	for i, from := range self.from {
		if !machine.Before(from) {
			offset = self.offsets[i]
		}
	}
	return machine.Add(offset).UTC()
}

// Everything URnetwork's services were sent by the computer.
type upd8Sent struct {
	stateLock sync.Mutex
	sent      bytes.Buffer
	count     int
}

// Keeps a request of the computer's; the phone's are not its.
func (self *upd8Sent) add(device string, head []byte, body []byte) {
	if device == userVariantPhone {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.sent.Write(head)
	self.sent.Write(body)
	self.sent.WriteByte('\n')
	self.count += 1
}

// Holds that none of words is in what was sent so far, by its bytes or in hex.
func (self *upd8Sent) require(t testing.TB, when string, words ...string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.count == 0 {
		t.Fatalf("%s: the services were sent nothing, so nothing was looked at", when)
	}
	for _, word := range words {
		if at := bytes.Index(self.sent.Bytes(), []byte(word)); 0 <= at {
			t.Errorf("%s: URnetwork's services were sent %q, in %q", when, word, self.sent.Bytes()[max(0, at-200):min(self.sent.Len(), at+200)])
		}
	}
}

// Lets the computer's time pass to until, through each check that falls due, and on while one is near.
func upd8Through(ctx context.Context, t testing.TB, on *userOffComputer, clock *upd8Clock, people []*upd8Person, until time.Time) {
	t.Helper()
	for {
		var person *upd8Person
		var due time.Time
		for _, each := range people {
			next := updStateOf(t, on, each.name).NextCheckAt
			if next.IsZero() {
				t.Fatalf("no minute is drawn for %s's next check:\n%s", each, each.service(on, each.instances[0], "log"))
			}
			if person == nil || next.Before(due) {
				person, due = each, next
			}
		}
		if due.After(until) && upd8Room < due.Sub(on.Now()) {
			return
		}
		daemons, writes := person.daemons(t, on), len(on.Writes())
		if err := on.Elapse(max(0, due.Sub(on.Now())-upd8Lead)); err != nil {
			t.Fatal(err)
		}
		clock.moved(on)
		var state *updState
		updPass(ctx, t, on, 0, func() error {
			// the daemon waits by a clock that only goes forward and notes the check by the computer's own, milliseconds apart
			if state = updStateOf(t, on, person.name); state.CheckedAt.Before(due.Add(-upd8ClockSkew)) || !state.NextCheckAt.After(due) {
				return fmt.Errorf("%s's check, due at %s, has not run: the last was at %s", person, due, state.CheckedAt)
			}
			return nil
		})
		person.due = append(person.due, due.UTC())
		if state.Result != "up to date" && !strings.HasPrefix(state.Result, "newer ") {
			t.Errorf("%s's check due at %s says %q", person, due, state.Result)
		}
		// the one daemon that kept the check's result
		makers := []int{}
		for _, write := range on.Writes()[writes:] {
			if write.Kind == "rename" && write.Path == on.HomeOf(person.name)+"/.local/state/ur/update.json" {
				makers = append(makers, write.Pid)
			}
		}
		if len(makers) != 1 || !slices.Contains(daemons, makers[0]) {
			t.Errorf("%s's check due at %s was kept by the processes %d, want one of the daemons %d", person, due, makers, daemons)
			continue
		}
		person.made[makers[0]] += 1
	}
}

// UPD-8. Dana has two daemons on the computer and sam one. For thirty days each person's daemons ask GitHub once a day, at
// a minute drawn anew, whether a release is out; Dana updates once. No request names who asks, and URnetwork's services
// hear of none of it. Sam's daemon has HTTPS_PROXY, and Dana's model calls leave by an exit of her network, which her
// checks do not.
func TestE2eUserUpd8(t *testing.T) {
	run := newUserVariantRun(t, "UPD-8", "default")
	closing := newCaseClose(t, "UPD-8", nil)
	kit := newReleaseKit(t, 128)
	pair := kit.pair(t, 1)
	old := kit.promote(t, updMake(t, kit, pair, updRelease2, nil, nil))
	next := updMake(t, kit, pair, updRelease3, nil, nil)
	sent := &upd8Sent{}
	settings := DefaultUserVariantSettings(userVariantHosted)
	settings.Ingress.CertificateLifetime = 2 * upd8DayCount * upd8Day
	settings.Ingress.Tee = sent.add
	runUpd(t, run, closing, kit, old, settings, func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		dana := &upd8Person{id: 1000, instances: []string{"default", "work"}, made: map[int]int{}}
		sam := &upd8Person{name: "sam", id: 1001, instances: []string{"default"}, proxied: true, made: map[int]int{}}
		people := []*upd8Person{dana, sam}

		on := world.LayOut(tb, "debian", computetest.FakeInstallByScript, &computer.Args{Others: []string{"sam"}, ClockMoves: true})
		updInstall(ctx, tb, on, computer.SudoFree)
		clock, asked := &upd8Clock{}, len(kit.Site.Requests())
		updJoinAhead(ctx, tb, world, on)
		on.Do(ctx, tb, 0, "ur", "--instance=work", "install-daemon")
		// also: her model calls leave by her network's exit home, and by nothing else
		if _, made := world.vault(ctx, tb); !made {
			// her yes is the first change of her harnesses' settings, which are kept in her own vault: it makes the vault where
			// her phone has not
			world.statements = append(world.statements, "repo_create(vault) by "+on.Name)
		}
		screen := on.At(ctx, tb, 0, []string{"ur", "models", "set", "--egress=exit:home"}, userOffAnswer{Asked: "set the models key?", Typed: "y"})
		updSays(tb, "ur models set", screen, "egress default: unset -> exit:home")
		// also: HTTPS_PROXY is set for sam, whose daemon is signed in to nothing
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
		for _, person := range people {
			if err := s5Wait(ctx, func() error {
				if updStateOf(tb, on, person.name).NextCheckAt.IsZero() {
					return errors.New("no minute is drawn")
				}
				return nil
			}); err != nil {
				tb.Fatalf("%s's first check: %v\n%s", person, err, person.service(on, "default", "log"))
			}
		}

		// 1. three days with nothing new, and two in which each learns of 0.4.3
		start, began := on.Now(), len(kit.Site.Requests())
		daemons := [][]int{dana.daemons(tb, on), sam.daemons(tb, on)}
		upd8Through(ctx, tb, on, clock, people, start.Add(upd8OutDay*upd8Day))
		kit.promote(t, next)
		upd8Through(ctx, tb, on, clock, people, start.Add(upd8UpdateDay*upd8Day))
		if now := [][]int{dana.daemons(tb, on), sam.daemons(tb, on)}; !slices.EqualFunc(now, daemons, slices.Equal[[]int]) {
			tb.Errorf("the daemons were the processes %d, and are %d", daemons, now)
		}
		out := "update:     ur " + updRelease3 + " is out (this is " + updRelease2 + "): ur update\n"
		updSays(tb, "ur status", on.Do(ctx, tb, 0, "ur", "status"), out)
		updSays(tb, "the other instance's ur status", on.Do(ctx, tb, 0, "ur", "--instance=work", "status"), out)
		updSays(tb, "sam's ur status", updAs(ctx, tb, on, "sam", 0, "ur", "status"), out)
		const statusCount = 3
		// what only a check could have told the computer
		sent.require(tb, "before the update", updRelease3, computetest.FakeReleaseBinaryVersion(updRelease3))

		// 2. she updates once, at a computer left alone, whose keychain is locked as ten idle minutes lock it: ur knows her
		// for the person still
		on.Do(ctx, tb, 0, "ur", "lock")
		losing, archive := len(kit.Site.Requests()), releaseKitArchive(updRelease3)
		lost := updLosesFile(ctx, tb, world, on, 0, 1, updReads(updRelease3)...)
		updating := len(kit.Site.Requests())
		screen = on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease2, updRelease3), Typed: "y"})
		updSays(tb, "ur update", screen, "ur is "+updRelease3+" now.")
		userDocShowed(on, updScreen, screen, "ur is "+updRelease3+" now.")
		updated := len(kit.Site.Requests())
		downloaded := func(from int, to int) []string {
			addresses := []string{}
			for _, request := range kit.Site.Requests()[from:to] {
				if path.Base(request.Path) == archive {
					addresses = append(addresses, request.Address())
				}
			}
			return addresses
		}
		downloads := []string{computetest.FakeReleaseArtifactUrl + "/v" + updRelease3 + "/" + archive, computetest.FakeReleaseObjectUrl + "/v" + updRelease3 + "/" + archive}
		if read := downloaded(updating, updated); !slices.Equal(read, downloads) {
			tb.Errorf("her update downloaded %q, want %q", read, downloads)
		}
		// the archive is the last file an update reads, so the one that lost a file asked for it only where it lost that
		tried := []string{}
		if lost == archive {
			tried = downloads
		}
		if read := downloaded(losing, updating); !slices.Equal(read, tried) {
			tb.Errorf("her update that lost %q downloaded %q, want %q", lost, read, tried)
		}
		// each daemon takes it at its idle minute
		updPass(ctx, tb, on, 2*time.Minute, func() error {
			for i, person := range people {
				for j, instance := range person.instances {
					if now := person.service(on, instance, "pid"); now == "" || now == strconv.Itoa(daemons[i][j]) {
						return fmt.Errorf("%s's daemon %s is process %q", person, instance, now)
					}
				}
			}
			return nil
		})
		clock.moved(on)
		world.release = next
		updUnlock(ctx, tb, on)
		func() {
			ctx, cancel := userOffStep(ctx)
			defer cancel()
			on.AwaitListed(ctx, tb, true)
		}()
		on.RequireLive(tb)

		// 1. the rest of the thirty days, whose first may have had its check before the case looked
		upd8Through(ctx, tb, on, clock, people, start.Add((upd8DayCount+1)*upd8Day))

		// each person once a day, on every day from the first, at the minute drawn, which differs from day to day
		requests := kit.Site.Requests()
		days := map[*upd8Person]map[string]int{dana: {}, sam: {}}
		for i, request := range requests[asked:] {
			index := asked + i
			person := dana
			if request.Proxied {
				person = sam
			}
			if losing <= index && index < updated || request.Address() != computetest.FakeReleaseStatementUrl {
				if request.Proxied && losing <= index && index < updated {
					tb.Errorf("Dana's update went through sam's proxy: %s", request.Address())
				}
				continue
			}
			at := clock.at(request.At)
			days[person][at.Format(time.DateOnly)] += 1
			if began <= index && !slices.ContainsFunc(person.due, func(due time.Time) bool {
				return !at.Before(due.Add(-upd8ClockSkew)) && at.Before(due.Add(time.Minute))
			}) {
				tb.Errorf("%s's daemon asked for the statement at %s, which is no minute it drew", person, at)
			}
		}
		for _, person := range people {
			checked := slices.Sorted(maps.Keys(days[person]))
			for i, day := range checked {
				first, err := time.Parse(time.DateOnly, checked[0])
				if err != nil {
					tb.Fatal(err)
				}
				if want := first.Add(time.Duration(i) * upd8Day).Format(time.DateOnly); day != want || days[person][day] != 1 {
					tb.Errorf("%s's day %d of checks is %s with %d, want %s with one", person, i, day, days[person][day], want)
				}
			}
			minutes := map[int]bool{}
			for _, due := range person.due[max(0, len(person.due)-upd8DayCount):] {
				minutes[due.Hour()*60+due.Minute()] = true
			}
			if len(checked) < upd8DayCount || len(minutes) < upd8MinuteCount {
				tb.Errorf("%s's daemons checked on %d days, at %d different minutes: %v", person, len(checked), len(minutes), person.due)
			}
			tb.Logf("%s: checks on %d days, at %d different minutes, by the processes %v", person, len(checked), len(minutes), person.made)
		}
		// GitHub, and the host it sends every download to
		if hosts, want := slices.Compact(slices.Sorted(slices.Values(kit.Site.Connects()))), []string{"github.com:443", "release-assets.example:443"}; !slices.Equal(hosts, want) {
			tb.Errorf("sam's proxy was asked for %q, want %q", hosts, want)
		}

		// each request names a public file and no one: not the asker's person, computer, network or release
		name, err := os.Hostname()
		if err != nil {
			tb.Fatal(err)
		}
		if err := kit.Site.CheckAnonymous(asked, "dana", "sam", "debian", name, on.Binding.SidecarId.String(), on.Binding.ClientId.String(), world.Network.NetworkId.String()); err != nil {
			tb.Error(err)
		}
		public := []string{computetest.FakeReleaseStatementUrl}
		for _, release := range []*computetest.FakeRelease{old, next} {
			for _, file := range updReads(release.Version)[:4] {
				public = append(public, computetest.FakeReleaseArtifactUrl+"/v"+release.Version+"/"+file, computetest.FakeReleaseObjectUrl+"/v"+release.Version+"/"+file)
			}
		}
		for i, request := range requests[asked:] {
			index := asked + i
			// the archive is for her own ur update alone, the one that lost a file among them
			if !slices.Contains(public, request.Address()) && !(losing <= index && index < updated && slices.Contains(downloads, request.Address())) {
				tb.Errorf("a daemon or her update read %s", request.Address())
			}
			for header, values := range request.Header {
				if header != "Referer" && strings.Contains(strings.Join(values, " "), "2026.4.") {
					tb.Errorf("%s: %s names a version: %q", request.Address(), header, values)
				}
			}
		}

		// URnetwork's services heard of no check, no statement and no download, by the requests they got and in what they
		// keep, and nobody else was asked anything, but whether they are there by each ur status
		digest := sha256.Sum256(next.Statement)
		traces := map[string]string{"the statement's name": computetest.FakeReleaseStatementName, "the sums' name": "SHA256SUMS", "the update's archive": archive,
			"the first archive": releaseKitArchive(updRelease2), "the statement's digest": hex.EncodeToString(digest[:]), "the statement's digest as it is": string(digest[:])}
		sent.require(tb, "over the thirty days", slices.Collect(maps.Values(traces))...)
		for kind, trace := range traces {
			world.privacy.Capture.Forbid(kind, []byte(trace))
		}
		others, want := map[string]int{}, map[string]int{}
		for _, call := range world.Ingress.Calls("debian", "", "") {
			if call.Service == "" {
				others[call.Origin] += 1
			}
		}
		for _, host := range upd8Unserved {
			want[host] = statusCount
		}
		if !maps.Equal(others, want) {
			tb.Errorf("the computer asked for the hosts %v beside the services, want %v", others, want)
		}
		updSays(tb, "ur status at the end", on.Do(ctx, tb, 0, "ur", "status"), "version:    "+updRelease3+"\n")
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
	})
}
