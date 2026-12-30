// `sidecarctl searchsigner status|resume|facilitator` (cmd_searchsigner_operator.go) on stand-ins for the env and the
// signer's database. What the store does on Postgres is computet3's.

package main

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/searchsigner"
)

// A signer's database in memory.
type searchSignerOperatorTestStore struct {
	state   *searchsigner.SearchSignerOperatorState
	changes int
	// another stop is raised between a command's reading and its change
	moved bool
}

// The state as the test set it and the commands changed it.
func (self *searchSignerOperatorTestStore) State(ctx context.Context) (*searchsigner.SearchSignerOperatorState, error) {
	return self.state, nil
}

// Clears the stop only where it is still the one named, as the real store does.
func (self *searchSignerOperatorTestStore) ClearWatcherStop(ctx context.Context, stop string, block uint64) (bool, error) {
	if self.moved || self.state.WatcherStop != stop || self.state.StopBlock != block {
		return false, nil
	}
	self.state.WatcherStop = ""
	self.changes += 1
	return true, nil
}

// Adds the address and counts the change.
func (self *searchSignerOperatorTestStore) AddFacilitator(ctx context.Context, address sidecar.WebSearchAddress) error {
	self.changes += 1
	self.state.Facilitators = append(self.state.Facilitators, address)
	return nil
}

// Takes the address out, and says whether it was there.
func (self *searchSignerOperatorTestStore) RemoveFacilitator(ctx context.Context, address sidecar.WebSearchAddress) (bool, error) {
	index := slices.Index(self.state.Facilitators, address)
	if index < 0 {
		return false, nil
	}
	self.changes += 1
	self.state.Facilitators = slices.Delete(self.state.Facilitators, index, index+1)
	return true, nil
}

// Runs one of the commands on store in an env whose database is at version, with config.
func runSearchSignerOperatorTestLine(store *searchSignerOperatorTestStore, version int, config *searchsigner.SearchSignerSettings, args ...string) (int, string, string) {
	settings := defaultSearchSignerOperatorCommandSettings()
	settings.migrate = (&searchSignerMigrateTestEnv{roleFile: true, linked: true, version: version}).settings()
	settings.store = func() searchSignerOperatorCommandStore { return store }
	settings.config = func() *searchsigner.SearchSignerSettings { return config }
	commands := newSidecarctlCommandSet()
	for words, run := range map[string]func([]string, *searchSignerOperatorCommandSettings, io.Writer) error{
		"searchsigner status":      runSearchSignerStatusWithSettings,
		"searchsigner resume":      runSearchSignerResumeWithSettings,
		"searchsigner facilitator": runSearchSignerFacilitatorWithSettings,
	} {
		registered, _ := sidecarctlCommands.find(strings.Fields(words))
		command := *registered
		command.run = func(args []string, out io.Writer) error { return run(args, settings, out) }
		commands.add(&command)
	}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	code := commands.run(append([]string{"searchsigner"}, args...), stdout, stderr)
	return code, stdout.String(), stderr.String()
}

// The signer's settings with signing on.
func searchSignerOperatorTestConfig() *searchsigner.SearchSignerSettings {
	config := searchsigner.DefaultSearchSignerSettings()
	config.Enabled = true
	return config
}

// Status names each thing that stops signing and what lifts it, the payer's balance and whether it is low, each engine's
// day and an engine this config closes; with nothing in the way it says so.
func TestSearchSignerStatusSaysWhatStopsIt(t *testing.T) {
	readTime := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	store := &searchSignerOperatorTestStore{state: &searchsigner.SearchSignerOperatorState{
		Payer: sidecar.WebSearchAddress{1}, FloatBalance: 24_999_999, FloatTime: readTime, OpenValue: 15_000,
		TodayValues:  map[string]uint64{sidecar.WebSearchEngineBrave: 5_000, sidecar.WebSearchEngineParallel: 10_000},
		Facilitators: []sidecar.WebSearchAddress{{2}},
		Lists:        []*searchsigner.SearchSignerListState{{Name: "sdn", FetchTime: readTime}},
	}}
	code, out, errOut := runSearchSignerOperatorTestLine(store, 10, searchSignerOperatorTestConfig(), "status", "canary")
	if code != 0 {
		t.Fatalf("exit %d, %q", code, errOut)
	}
	for _, says := range []string{"nothing recorded here stops the signer", "held $24.999999 at 2026-12-27 01:00 UTC, which is low", "not yet final: $0.015000",
		"brave: signed today $0.005000", "parallel: signed today $0.010000", "facilitators: 1 recorded", "list sdn: fetched 2026-12-27 01:00 UTC"} {
		if !strings.Contains(out, says) {
			t.Errorf("status doesn't say %q:\n%s", says, out)
		}
	}

	store.state = &searchsigner.SearchSignerOperatorState{ChainsStopped: true, WatcherStop: searchsigner.SearchSignerAlarmPayerTransfer, StopBlock: 77, ListsStale: true, TodayValues: map[string]uint64{}}
	config := searchsigner.DefaultSearchSignerSettings()
	config.Enabled = false
	config.SearchEngines = map[string]*searchsigner.SearchSignerSearchEngineSettings{sidecar.WebSearchEngineBrave: {DayMaxValue: 100_000_000}}
	code, out, errOut = runSearchSignerOperatorTestLine(store, 10, config, "status", "canary")
	if code != 0 {
		t.Fatalf("exit %d, %q", code, errOut)
	}
	for _, says := range []string{"signs nothing", "--stop=search_payer_transfer@77", "sidecarctl compute chains status", "signing_enabled is off", "sanctions list",
		"balance has not been read yet", "of at most $100.000000", "parallel: closed in this checkout's searchsigner.yml", "facilitators: none recorded"} {
		if !strings.Contains(out, says) {
			t.Errorf("status doesn't say %q:\n%s", says, out)
		}
	}
	if store.changes != 0 {
		t.Fatalf("status made %d changes", store.changes)
	}
}

// Resume clears the watcher's stop that its reader names and no other, once the signer has read to the block that raised
// it, and only while the platform's stop stands, which takes two operators to clear.
func TestSearchSignerResumeRefusals(t *testing.T) {
	const stop = searchsigner.SearchSignerAlarmNonceUnknown + "@77"
	for _, c := range []struct {
		title     string
		named     string
		finalized uint64
		chains    bool
		moved     bool
		code      int
		says      string
	}{
		{title: "no stop named", finalized: 77, chains: true, code: 2, says: "--stop"},
		{title: "an earlier stop named", named: searchsigner.SearchSignerAlarmNonceUnknown + "@50", finalized: 77, chains: true, code: 1, says: "another stop stands, " + stop},
		{title: "another reason named", named: searchsigner.SearchSignerAlarmPayerTransfer + "@77", finalized: 77, chains: true, code: 1, says: "another stop stands, " + stop},
		{title: "its block not read yet", named: stop, finalized: 76, chains: true, code: 1, says: "would stop again at block 77"},
		{title: "the platform runs", named: stop, finalized: 77, code: 1, says: "compute chains stop first"},
		{title: "a stop raised meanwhile", named: stop, finalized: 77, chains: true, moved: true, code: 1, says: "read status again"},
	} {
		store := &searchSignerOperatorTestStore{moved: c.moved, state: &searchsigner.SearchSignerOperatorState{
			WatcherStop: searchsigner.SearchSignerAlarmNonceUnknown, StopBlock: 77, FinalizedBlock: c.finalized, ChainsStopped: c.chains,
		}}
		args := []string{"resume", "canary"}
		if c.named != "" {
			args = append(args, "--stop="+c.named)
		}
		code, _, errOut := runSearchSignerOperatorTestLine(store, 10, searchSignerOperatorTestConfig(), args...)
		if code != c.code || store.changes != 0 || !strings.Contains(errOut, c.says) {
			t.Errorf("%s: exit %d, %d changes, %q", c.title, code, store.changes, errOut)
		}
	}
}

// The named stop, final and with the platform stopped, is cleared once, and the output says what comes after.
func TestSearchSignerResumeClearsOnce(t *testing.T) {
	store := &searchSignerOperatorTestStore{state: &searchsigner.SearchSignerOperatorState{
		WatcherStop: searchsigner.SearchSignerAlarmNonceUnknown, StopBlock: 77, FinalizedBlock: 77, ChainsStopped: true,
	}}
	line := []string{"resume", "canary", "--stop=" + searchsigner.SearchSignerAlarmNonceUnknown + "@77"}
	code, out, errOut := runSearchSignerOperatorTestLine(store, 10, searchSignerOperatorTestConfig(), line...)
	if code != 0 || store.changes != 1 || !strings.Contains(out, "restart searchsigner") || !strings.Contains(out, "two operators") {
		t.Fatalf("exit %d, %d changes, %q %q", code, store.changes, out, errOut)
	}
	if code, out, _ := runSearchSignerOperatorTestLine(store, 10, searchSignerOperatorTestConfig(), line...); code != 0 || store.changes != 1 || !strings.Contains(out, "nothing was changed") {
		t.Fatalf("with no stop: exit %d, %d changes, %q", code, store.changes, out)
	}
}

// A facilitator's address is recorded, listed and forgotten; a mistyped one, by its own checksum too, is refused.
func TestSearchSignerFacilitator(t *testing.T) {
	store := &searchSignerOperatorTestStore{state: &searchsigner.SearchSignerOperatorState{}}
	config := searchSignerOperatorTestConfig()
	address := sidecar.WebSearchAddress{0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef}
	run := func(args ...string) (int, string, string) {
		return runSearchSignerOperatorTestLine(store, 10, config, append([]string{"facilitator"}, args...)...)
	}
	if code, _, errOut := run("canary", "add", address.ChecksumHex()); code != 0 || !slices.Equal(store.state.Facilitators, []sidecar.WebSearchAddress{address}) {
		t.Fatalf("add: exit %d, %v, %q", code, store.state.Facilitators, errOut)
	}
	if code, out, _ := run("canary", "ls"); code != 0 || strings.TrimSpace(out) != address.ChecksumHex() {
		t.Fatalf("ls: exit %d, %q", code, out)
	}
	if code, _, _ := run("canary", "rm", address.Hex()); code != 0 || len(store.state.Facilitators) != 0 {
		t.Fatalf("rm: exit %d, %v", code, store.state.Facilitators)
	}
	if code, out, _ := run("canary", "rm", address.Hex()); code != 0 || !strings.Contains(out, "was not recorded") {
		t.Fatalf("rm again: exit %d, %q", code, out)
	}
	changes := store.changes
	mistyped := address.ChecksumHex()
	// one letter in the other case fails the checksum
	index := strings.IndexFunc(mistyped[2:], func(r rune) bool { return 'a' <= r && r <= 'f' || 'A' <= r && r <= 'F' }) + 2
	mistyped = mistyped[:index] + string(mistyped[index]^0x20) + mistyped[index+1:]
	for _, args := range [][]string{{"canary"}, {"canary", "add"}, {"canary", "add", "0x12"}, {"canary", "add", mistyped},
		{"canary", "add", (sidecar.WebSearchAddress{}).Hex()}, {"canary", "ls", address.Hex()}, {"canary", "forget", address.Hex()}} {
		if code, _, _ := run(args...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	if store.changes != changes {
		t.Fatalf("the refusals made %d changes", store.changes-changes)
	}
}

// Another env than WARP_ENV's, or a database whose tables aren't this binary's, is refused before the store is read.
func TestSearchSignerOperatorRefusals(t *testing.T) {
	for _, c := range []struct {
		title   string
		env     string
		version int
		says    string
	}{
		{title: "another env", env: "main", version: 10, says: "WARP_ENV"},
		{title: "older tables", env: "canary", version: 9, says: "searchsigner migrate canary"},
	} {
		for _, args := range [][]string{{"status", c.env}, {"resume", c.env, "--stop=" + searchsigner.SearchSignerAlarmPayerTransfer + "@0"}, {"facilitator", c.env, "ls"}} {
			store := &searchSignerOperatorTestStore{state: &searchsigner.SearchSignerOperatorState{WatcherStop: searchsigner.SearchSignerAlarmPayerTransfer, ChainsStopped: true}}
			code, _, errOut := runSearchSignerOperatorTestLine(store, c.version, searchSignerOperatorTestConfig(), args...)
			if code != 1 || store.changes != 0 || !strings.Contains(errOut, c.says) {
				t.Errorf("%s, %v: exit %d, %d changes, %q", c.title, args, code, store.changes, errOut)
			}
		}
	}
}
