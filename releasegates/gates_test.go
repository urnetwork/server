package releasegates

// Holds the committed config to the release: everything open for everybody but what waits for a person by name, and no
// file sent in a wrong order or without what its gates need.

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// What stays closed in config/main, and only this: each waits for somebody outside the code. A gate that closes there, or
// a new one that is born closed, turns this red.
var closedInMain = map[string]string{
	GateSearch: "search_letters",
	GateHolds:  "counsel_holds",
	// it only observes until its own step of the release, once every host takes files home before it deletes
	GateGrace: "new_servers",
	// open with the second file of release day (Fill)
	GateEnroll: "limited_sign_in",
}

const testMainConfig = "../../config/main/sidecar.yml"

func mainSidecar(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(testMainConfig)
	if errors.Is(err, fs.ErrNotExist) {
		t.Skipf("no config checkout beside the server (%s)", testMainConfig)
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func mainFacts(t *testing.T, text string) *Facts {
	t.Helper()
	facts, err := ParseSidecar([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	facts.Env, facts.Now = "main", time.Date(2027, 1, 31, 18, 0, 0, 0, time.UTC)
	facts.Delegated, facts.EnrollBuild, facts.StorageHome, facts.EvsBlocks = true, true, true, 6
	facts.VaultFile = func(string) (int64, bool) { return 4096, true }
	facts.ConfigFile = facts.VaultFile
	facts.Confirmed = map[string]Confirmation{}
	for name, need := range Needs {
		if need.look == nil {
			facts.Confirmed[name] = Confirmation{By: "a person", At: "2027-01-31"}
		}
	}
	return facts
}

// config/main as release day sends it to everybody, with everything there and the deletion after a plan's end on, as its
// own step turns it on.
func readyMain(t *testing.T) string {
	t.Helper()
	const observes, deletes = "  downgrade_grace: {mode: observe}\n", "  downgrade_grace: {mode: on}\n"
	text := mainSidecar(t)
	if strings.Count(text, observes) != 1 {
		t.Fatalf("no line %q", observes)
	}
	text = strings.Replace(text, observes, deletes, 1)
	text, err := Fill(text, mainFacts(t, text), time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Replace(text, "sidecar:\n", "sidecar:\n  urnetwork_edge: "+server.NewId().String()+
		"\n  file_clusters: {fc1: {settle_passed_build: b1, hdd_capacity_ops: 900}}\n", 1)
}

func wantRefused(t *testing.T, report *Report, words string) {
	t.Helper()
	if !slices.ContainsFunc(report.Refused, func(refused string) bool { return strings.Contains(refused, words) }) {
		t.Errorf("no refusal says %q: %q", words, report.Refused)
	}
}

func TestTheListHoldsTogether(t *testing.T) {
	seen, needed := map[string]bool{}, map[string]bool{}
	for _, gate := range Gates {
		if seen[gate.Name] || gate.File == "" || gate.Gives == "" || gate.Brake == "" || len(gate.Needs) == 0 {
			t.Errorf("%s stands twice, or without its file, what it gives, its brake or its needs", gate.Name)
		}
		for _, before := range gate.After {
			if !seen[before] {
				t.Errorf("%s comes after %s, which is not above it", gate.Name, before)
			}
		}
		for _, name := range append(slices.Clone(gate.Needs), gate.NeedsForAll...) {
			if needed[name] = true; Needs[name] == nil {
				t.Errorf("%s needs %s, which nothing describes", gate.Name, name)
			}
		}
		seen[gate.Name] = true
	}
	for name, need := range Needs {
		if !needed[name] || need.Text == "" || need.Who == "" {
			t.Errorf("the need %s belongs to no gate, or says too little", name)
		}
	}
}

// Every line of config/main's sidecar.yml that opens something is in the list, and open for everybody.
func TestTheReleasesConfigOpensEverything(t *testing.T) {
	text := mainSidecar(t)
	facts, err := ReadFacts(&Places{Env: "main", ConfigHome: "../../config", EnrollmentPath: "../cli/api/enrollment.mk", Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range Check(facts).States {
		if need, closed := closedInMain[state.Gate.Name]; closed {
			if state.Reach != Closed || !slices.Contains(append(slices.Clone(state.Gate.Needs), state.Gate.NeedsForAll...), need) {
				t.Errorf("%s is open for %s without %s", state.Gate.Name, state.Reach, need)
			}
		} else if state.Reach != Everybody {
			t.Errorf("%s is open for %s, not for everybody", state.Gate.Name, state.Reach)
		}
	}
	noGates := []string{"auth_features", "reseed", "drained", "preview_networks", "sockets_control_qps", "urnetwork_edge", "file_clusters", "place_new", "full_sign_ins_since", "restore_hold"}
	for _, key := range facts.Keys {
		if key == "format2" {
			// its purge and drop are the gate
			key = GateDeletion
		}
		if GateOf(key) == nil && !slices.Contains(noGates, key) {
			t.Errorf("sidecar.yml's %s is not in the list of gates", key)
		}
	}
	if facts.Previewed != 0 || strings.Contains(text, "percent: 1,") {
		t.Errorf("the committed file names a network or a share")
	}
	for _, name := range byNetwork {
		if facts.Percents[name] != 100 {
			t.Errorf("%s stands at %d percent", name, facts.Percents[name])
		}
	}
}

// release.yml names every need that only a person sees, and none that the command sees.
func TestTheConfirmationsFileNamesEveryNeed(t *testing.T) {
	mainSidecar(t)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(testMainConfig), ConfirmedFile))
	if err != nil {
		t.Fatal(err)
	}
	for name, need := range Needs {
		if strings.Contains(string(data), " "+name+": {") != (need.look == nil) {
			t.Errorf("%s: seen by the command %v, and in the file the other way round", name, need.look != nil)
		}
	}
}

func TestWithEverythingThereTheFileIsSent(t *testing.T) {
	report := Check(mainFacts(t, readyMain(t)))
	if 0 < len(report.Refused) {
		t.Errorf("refused: %q", report.Refused)
	}
	out := &strings.Builder{}
	report.Write(out, mainFacts(t, readyMain(t)), true)
	for _, want := range []string{"These files can be sent.", "warpctl switches close main tlsedge --why=<why>", "everybody         enrollment: "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out.String(), "%!") || strings.Contains(out.String(), "<env>") {
		t.Errorf("a sentence is not filled in:\n%s", out)
	}
}

// Each need, taken away alone, refuses the gates that have it, and the file with those gates closed passes.
func TestNoGateOpensWithoutItsNeed(t *testing.T) {
	text := readyMain(t)
	for name, need := range Needs {
		gates := []string{}
		for _, gate := range Gates {
			if gate.Name != GateSearch && gate.Name != GateHolds && slices.Contains(append(slices.Clone(gate.Needs), gate.NeedsForAll...), name) {
				gates = append(gates, gate.Name)
			}
		}
		if len(gates) == 0 {
			continue
		}
		without, facts := text, mainFacts(t, text)
		if need.look == nil {
			delete(facts.Confirmed, name)
		} else {
			switch name {
			case "evs_blocks":
				without = strings.Replace(text, ", blocks: 6}", "}", 1)
			case "auth_features":
				without = strings.Replace(text, "gkm: [agent_repos, ", "gkm: [", 1)
			case "edge_network":
				without = strings.Replace(text, "  urnetwork_edge: ", "  # ", 1)
			case "storage_checked":
				without = strings.Replace(text, "settle_passed_build: b1, ", "", 1)
			case "limited_sign_in":
				// without it nobody can enroll, which is closed and no fault
				continue
			}
			if without != text {
				facts = mainFacts(t, without)
			}
			switch name {
			case "storage_home":
				facts.StorageHome = false
			case "api_build":
				continue
			case "mail_computers":
				facts.ConfigFile = func(string) (int64, bool) { return 0, false }
			default:
				facts.VaultFile = func(string) (int64, bool) { return 0, false }
			}
		}
		report := Check(facts)
		for _, gate := range gates {
			wantRefused(t, report, gate+" is open without "+name)
		}
		if gates[len(gates)-1] == GateEnroll || need.look != nil && name != "storage_home" && name != "mail_computers" {
			continue
		}
		closed, names, err := CloseUnmet(without, facts)
		if err != nil {
			t.Fatal(name, err)
		}
		for _, gate := range gates {
			if GateOf(gate).File == SidecarFile && !slices.Contains(names, gate) {
				t.Errorf("%s stays open without %s", gate, name)
			}
		}
		next, err := ParseSidecar([]byte(closed))
		if err != nil {
			t.Fatalf("%s: %v in\n%s", name, err, closed)
		}
		facts.Next, facts.Keys = next.Next, next.Keys
		for _, refused := range Check(facts).Refused {
			// what is in another file, and everybody's enrollment, are the person's to hold back
			if !strings.HasPrefix(refused, GateDelegated) && !strings.HasPrefix(refused, GateEnroll) {
				t.Errorf("without %s, and closed for it: %s", name, refused)
			}
		}
	}
}

func TestAWrongOrderIsRefused(t *testing.T) {
	text := readyMain(t)
	for _, c := range []struct{ from, to, refused string }{
		{"  dns: {enabled: true", "  dns: {enabled: false", "tlsedge is open before dns"},
		{"  sockets: {enabled: true", "  sockets: {enabled: false", "mxedge is open before sockets"},
		{"  tlsedge: {enabled: true", "  tlsedge: {enabled: false", "certs is open before tlsedge"},
		{"  mxedge: {enabled: true", "  mxedge: {enabled: false", "smtpedge is open before mxedge"},
		{"  gkm: {enabled: true", "  gkm: {enabled: false", "evs is open before gkm"},
		{"  evs: {enabled: true", "  evs: {enabled: false", "storage_move is open before evs"},
		{"  availability: {enabled: true", "  availability: {enabled: false", "enrollment is open before availability"},
		{"  wake: {enabled: true}", "  # wake", "wake has no line"},
		{"  compute: {enabled: true, networks: [], percent: 100}", "  compute: {enabled: true, networks: [], percent: 10}", "compute is open for 10 percent"},
		{"  compute: {enabled: true, networks: [], percent: 100}", "  compute: {enabled: true, networks: [], percent: 1000}", "compute has percent 1000"},
		{"  gkm: {enabled: true, networks: [], percent: 100}", "  gkm: {enabled: true, networks: [" + server.NewId().String() + "], percent: 0}", "gkm is open for our own networks alone"},
	} {
		changed := strings.Replace(text, c.from, c.to, 1)
		if changed == text {
			t.Fatalf("no line %q", c.from)
		}
		wantRefused(t, Check(mainFacts(t, changed)), c.refused)
	}
}

func TestNoStepTakesAwayWhatPeopleHave(t *testing.T) {
	live := mainFacts(t, readyMain(t)).Next
	for _, c := range []struct{ from, to, refused string }{
		{"  evs: {enabled: true", "  evs: {enabled: false", "evs is open for fewer networks"},
		{"  escrow_draw_order: {enabled: true", "  escrow_draw_order: {enabled: false", "escrow_draw_order never closes"},
		{"full_sign_ins_since: 2027-01-31T12", "full_sign_ins_since: 2027-01-31T10", "moved back"},
		{"  full_sign_ins_since:", "  # full_sign_ins_since:", "full_sign_ins_since is gone"},
	} {
		text := readyMain(t)
		facts := mainFacts(t, strings.Replace(text, c.from, c.to, 1))
		facts.Live = live
		wantRefused(t, Check(facts), c.refused)
	}
}

// A day to come, or one that is no time, is no closed line: enrollment would open on it with nothing checked.
func TestADayToComeIsRefused(t *testing.T) {
	text := readyMain(t)
	const line = "full_sign_ins_since: 2027-01-31T12:00:00Z"
	if !strings.Contains(text, line) {
		t.Fatalf("no line %q", line)
	}
	for _, day := range []string{"2027-02-01T12:00:00Z", ""} {
		changed := strings.Replace(text, line, "full_sign_ins_since: "+day, 1)
		facts, err := ParseSidecar([]byte(changed))
		if err != nil {
			t.Fatalf("%q: %v", day, err)
		}
		ready := mainFacts(t, text)
		ready.Next, ready.Keys = facts.Next, facts.Keys
		wantRefused(t, Check(ready), "no time that has passed")
	}
	// the config as it stands has the line as a comment, and a day that has come is right
	for _, fine := range []string{text, mainSidecar(t)} {
		for _, refused := range Check(mainFacts(t, fine)).Refused {
			if strings.Contains(refused, "no time that has passed") {
				t.Error(refused)
			}
		}
	}
}

// The first file of release day opens everything for the networks named and enrolls them alone. It needs no word of
// what those networks are there to find out.
func TestOurOwnNetworksComeFirst(t *testing.T) {
	text := mainSidecar(t)
	own, other := server.NewId(), server.NewId()
	text, err := ForNetworks(text, []server.Id{own})
	if err != nil {
		t.Fatal(err)
	}
	text = strings.Replace(text, "sidecar:\n", "sidecar:\n  urnetwork_edge: "+server.NewId().String()+
		"\n  file_clusters: {fc1: {settle_passed_build: b1, hdd_capacity_ops: 900}}\n", 1)
	if text, err = Fill(text, mainFacts(t, text), time.Time{}); err != nil {
		t.Fatal(err)
	}
	facts := mainFacts(t, text)
	for _, name := range []string{"own_networks", "clean_apps"} {
		delete(facts.Confirmed, name)
	}
	report := Check(facts)
	if 0 < len(report.Refused) {
		t.Errorf("refused: %q", report.Refused)
	}
	if !facts.Next.PreviewNetwork(own) || facts.Next.PreviewNetwork(other) {
		t.Errorf("the wrong networks can enroll")
	}
	for _, name := range byNetwork {
		gate := facts.Next.Service(name)
		if !gate.Admits(own) || gate.Admits(other) {
			t.Errorf("%s: own %v, other %v", name, gate.Admits(own), gate.Admits(other))
		}
	}
	if strings.Count(text, "\n") != strings.Count(mainSidecar(t), "\n")+2 {
		t.Errorf("more than lines changed")
	}
	if _, err := ForNetworks(text, nil); err == nil {
		t.Errorf("a file for no network was written")
	}
	if len(slices.Collect(maps.Keys(facts.Percents))) != len(byNetwork) {
		t.Errorf("shares of %v", facts.Percents)
	}
}
