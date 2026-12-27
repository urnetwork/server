package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/warp/switches"
)

// The live switches (sidecar_switches_live.go), read from a directory of the
// test's own as a container has it.

type testLiveSwitches struct {
	t      *testing.T
	path   string
	set    *switches.Set
	reader *sidecarConfigReader
	now    *time.Time
}

// A container whose sidecar.yml is yaml, with an empty directory of switches.
func newTestLiveSwitches(t *testing.T, yaml string) *testLiveSwitches {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(switches.DirEnv, dir)
	t.Cleanup(Config.PushSimpleResource(sidecarConfigResourceName, []byte(yaml)))
	reader, now := newTestSidecarConfigReader(loadSidecarConfig)
	return &testLiveSwitches{t: t, path: filepath.Join(dir, switches.FileName), reader: reader, now: now}
}

// Sends state for names, as warpctl's worker brings it to the host.
func (self *testLiveSwitches) send(state string, percent *int, names ...string) {
	self.t.Helper()
	env, _ := Env()
	set, err := self.set.With(env, names, switches.Setting{State: state, Percent: percent, Who: "ops@builder", When: self.now.UTC(), Why: "a test"})
	if err != nil {
		self.t.Fatal(err)
	}
	self.set = set
	data, err := set.Encode()
	if err != nil {
		self.t.Fatal(err)
	}
	self.write(data)
}

func (self *testLiveSwitches) write(data []byte) {
	self.t.Helper()
	if err := os.WriteFile(self.path, data, 0o644); err != nil {
		self.t.Fatal(err)
	}
}

// The config once the interval of the switches has passed, less than the file's.
func (self *testLiveSwitches) next() *SidecarConfig {
	*self.now = self.now.Add(self.reader.settings.SwitchesRereadInterval)
	return self.reader.get()
}

const testLiveSwitchesYml = `
sidecar:
  evs: {enabled: true, percent: 50}
  gkm: {enabled: true, networks: ["%s"]}
  tlsedge: {enabled: false}
  format2: {enabled: true, percent: 100, purge: on}
  push: {enabled: true}
  escrow_draw_order: {enabled: true}
`

// A switch closes and opens within the interval, alone: the other switches, the
// networks and the shares stay the file's.
func TestLiveSwitchesReachTheNextRead(t *testing.T) {
	networkId := NewId()
	live := newTestLiveSwitches(t, strings.Replace(testLiveSwitchesYml, "%s", networkId.String(), 1))
	first := live.reader.get()
	if !first.Service(SidecarGateEvs).Enabled() || !first.Service(SidecarGateGkm).Admits(networkId) || first.Service(SidecarGateTlsedge).Enabled() {
		t.Fatal("the file alone does not read as written")
	}

	live.send(switches.Closed, nil, "evs", "gkm", "push")
	if live.reader.get() != first {
		t.Fatal("the switches were read again before their interval")
	}
	closed := live.next()
	if closed.Service(SidecarGateEvs).Enabled() || closed.Service(SidecarGateGkm).Admits(networkId) || closed.Switch(SidecarSwitchPush) {
		t.Fatal("a closed switch still reads open")
	}
	if !closed.Format2().Gate().Enabled() || closed.Format2().Purge() != first.Format2().Purge() || !closed.EscrowDrawOrder() {
		t.Fatal("a switch that was not sent changed")
	}
	if live.next() != closed {
		t.Fatal("the same switches read as a new config")
	}

	live.send(switches.Open, nil, "gkm")
	opened := live.next()
	if !opened.Service(SidecarGateGkm).Admits(networkId) || opened.Service(SidecarGateGkm).Admits(NewId()) || opened.Service(SidecarGateEvs).Enabled() {
		t.Fatal("an opened gate does not admit the file's networks alone")
	}
	percent := 100
	live.send(switches.Open, &percent, "tlsedge")
	if opened := live.next(); !opened.Service(SidecarGateTlsedge).Admits(NewId()) || opened.Format2().Purge() != first.Format2().Purge() {
		t.Fatal("a gate opened at 100 percent does not admit every network")
	}
	if first.Service(SidecarGateTlsedge).Enabled() || !first.Service(SidecarGateEvs).Enabled() {
		t.Fatal("a config changed after it was handed out")
	}
}

// Every switch that can be sent closes and opens what its name says.
func TestEveryLiveSwitchIsRead(t *testing.T) {
	read := func(config *SidecarConfig, name string) bool {
		gateName, writes := strings.CutSuffix(name, sidecarSwitchWritesSuffix)
		switch {
		case writes:
			return config.Service(gateName).Writes()
		case name == sidecarSwitchRestoreHold:
			return !config.RestoreHold()
		case name == sidecarSwitchDeletes:
			return config.Format2().Purge() == SidecarFormat2On && config.Format2().Drop() == SidecarFormat2On
		case name == sidecarSwitchDowngradeGrace:
			return config.DowngradeGraceMode().Deletes()
		case config.Service(name).Enabled():
			return true
		default:
			return config.Switch(name)
		}
	}
	live := newTestLiveSwitches(t, "sidecar: {format2: {purge: on, drop: on}, downgrade_grace: {mode: on}}")
	for _, s := range switches.All {
		for _, state := range []string{switches.Open, switches.Closed, switches.Open} {
			live.send(state, nil, s.Name)
			if got := read(live.next(), s.Name); got != (state == switches.Open) {
				t.Errorf("%s sent %s reads open = %t", s.Name, state, got)
			}
		}
	}
	live.send(switches.Closed, nil, SidecarSwitchEscrowDrawOrder)
	if config := live.next(); config.EscrowDrawOrder() || !config.EscrowDrawOrderNamed() {
		t.Error("a closed draw order does not read as an explicit off")
	}
}

// Closed, nothing is deleted for good, whatever sidecar.yml says. Opened, sidecar.yml says it: a switch sent live never
// turns a deletion on.
func TestLiveSwitchesOnlyStopDeletions(t *testing.T) {
	deletes := func(config *SidecarConfig) bool {
		return config.Format2().Purge() == SidecarFormat2On || config.Format2().Drop() == SidecarFormat2On ||
			config.DowngradeGraceMode().Sends() || config.DowngradeGraceMode().Deletes()
	}
	for _, file := range []string{
		"sidecar: {}",
		"sidecar: {format2: {purge: observe, drop: observe}, downgrade_grace: {mode: observe}}",
	} {
		live := newTestLiveSwitches(t, file)
		live.send(switches.Open, nil, sidecarSwitchDeletes, sidecarSwitchDowngradeGrace)
		if deletes(live.next()) {
			t.Errorf("%s: a deletion was turned on live", file)
		}
	}
	live := newTestLiveSwitches(t, "sidecar: {format2: {purge: on, drop: on}, downgrade_grace: {mode: warn}}")
	if !deletes(live.next()) {
		t.Fatal("the file alone does not read as written")
	}
	live.send(switches.Closed, nil, sidecarSwitchDeletes, sidecarSwitchDowngradeGrace)
	if deletes(live.next()) {
		t.Error("a closed one still deletes or warns")
	}
}

// The plans' limits are lifted by one closing, with no line in sidecar.yml, and hold again once it is opened.
func TestLivePlanLimitsLiftAndHoldAgain(t *testing.T) {
	live := newTestLiveSwitches(t, "sidecar: {}")
	if !live.next().PlanLimits() {
		t.Fatal("the plans' limits do not hold before anything was sent")
	}
	live.send(switches.Closed, nil, "evs")
	if !live.next().PlanLimits() {
		t.Fatal("closing another switch lifts the plans' limits")
	}
	live.send(switches.Closed, nil, SidecarSwitchPlanLimits)
	if live.next().PlanLimits() {
		t.Fatal("closed, the plans' limits still hold")
	}
	live.send(switches.Open, nil, SidecarSwitchPlanLimits)
	if !live.next().PlanLimits() {
		t.Fatal("opened again, the plans' limits do not hold")
	}
}

// What is wrong with the file on the host never opens a switch that was closed,
// nor closes one that is open.
func TestLiveSwitchesKeepTheLastGoodRead(t *testing.T) {
	live := newTestLiveSwitches(t, strings.Replace(testLiveSwitchesYml, "%s", NewId().String(), 1))
	live.send(switches.Closed, nil, "evs")
	closed := live.next()
	older, err := os.ReadFile(live.path)
	if err != nil {
		t.Fatal(err)
	}
	live.send(switches.Closed, nil, "push")
	good := live.next()
	if good == closed || good.Switch(SidecarSwitchPush) {
		t.Fatal("the second switch was not read")
	}
	newer, _ := os.ReadFile(live.path)
	// not the config itself, which is a new one whenever sidecar.yml is reread
	changed := func(config *SidecarConfig) bool {
		return config.Service(SidecarGateEvs).Enabled() || config.Switch(SidecarSwitchPush) || !config.Service(SidecarGateGkm).Enabled() ||
			live.reader.latest.Load().switches.set.Revision != live.set.Revision
	}

	for name, data := range map[string][]byte{"empty": {}, "half": newer[:len(newer)/2], "older": older, "another format": []byte("evs: open\n")} {
		live.write(data)
		if changed(live.next()) {
			t.Errorf("a file that is %s changed the switches", name)
		}
	}
	if err := os.Remove(live.path); err != nil {
		t.Fatal(err)
	}
	if changed(live.next()) {
		t.Error("a file that is gone changed the switches")
	}
}

// A process that starts beside a broken file can't tell what was closed, so it
// opens none of the live switches, and holds nothing. A good file ends that.
func TestLiveSwitchesStartClosedBesideABrokenFile(t *testing.T) {
	live := newTestLiveSwitches(t, strings.Replace(testLiveSwitchesYml, "%s", NewId().String(), 1))
	live.write([]byte("# half a fi"))
	config := live.reader.get()
	for _, name := range switches.Names() {
		gateName, writes := strings.CutSuffix(name, sidecarSwitchWritesSuffix)
		if open := config.Service(gateName).Enabled() || config.Switch(name) || (writes && config.Service(gateName).Writes()); open {
			t.Errorf("%s is open", name)
		}
	}
	if config.Format2().Purge() == SidecarFormat2On || config.Format2().Drop() == SidecarFormat2On || config.RestoreHold() {
		t.Errorf("purge %s, drop %s, restore_hold %t", config.Format2().Purge(), config.Format2().Drop(), config.RestoreHold())
	}
	live.send(switches.Closed, nil, "push")
	config = live.next()
	if config.Switch(SidecarSwitchPush) || !config.Service(SidecarGateEvs).Enabled() || !config.EscrowDrawOrder() {
		t.Error("a good file did not take the broken one's place")
	}
}

// A switch opens over a sidecar.yml that was read, never beside one that was not.
func TestLiveSwitchesOpenNothingWithoutAFile(t *testing.T) {
	live := newTestLiveSwitches(t, "sidecar: [")
	live.send(switches.Open, nil, "evs", "push")
	config := live.reader.get()
	if config.Service(SidecarGateEvs).Enabled() || config.Switch(SidecarSwitchPush) || !config.FailedFirstRead() {
		t.Fatal("a switch opened beside a sidecar.yml that was never read")
	}
}

// Without the directory, as an older warpctl starts a container, the file alone
// is read, at its own interval.
func TestLiveSwitchesAbsentLeaveTheFileAsItIs(t *testing.T) {
	t.Setenv(switches.DirEnv, "")
	reads := 0
	reader, now := newTestSidecarConfigReader(func(previous *SidecarConfig) *SidecarConfig {
		reads += 1
		return &SidecarConfig{parsed: true}
	})
	first := reader.get()
	*now = now.Add(reader.settings.RereadInterval - time.Second)
	if reader.get() != first || reads != 1 {
		t.Fatalf("the file was read %d times", reads)
	}
	*now = now.Add(time.Second)
	if reader.get() == first || reads != 2 {
		t.Fatalf("the file was read %d times after its interval", reads)
	}
}
