package server

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/warp/switches"
)

// The live switches: the switches of sidecar.yml that `warpctl switches` opened
// or closed at the running services (warp's switches package). warpctl's workers
// keep the file on each host and mount its directory beside the config version,
// and it is laid over that version's sidecar.yml here.
//
// A switch that was sent stands over the file, whatever later config version a
// restart or a release mounts, until it is sent again: nothing reopens one that
// was closed in an emergency. Only the switches of switches.All can be sent, and
// a name this build doesn't know is ignored.
//
// What fails keeps what is known, as sidecar.yml's own reader does. A file that
// is gone, broken or older than the last good read changes nothing. Where a
// process has no good read and finds a broken file, some switch may have been
// closed and it can't tell which, so every one of them reads closed until the
// host has the file again, which it looks after every few seconds.

// One read of the live switches. Immutable once read.
type sidecarSwitchesRead struct {
	// nil when nothing was ever sent
	set *switches.Set
	// the first read found a file that does not parse
	broken bool
}

// What the status route says for a container that an older warpctl started, and
// for a broken first read. `warpctl switches status` reads both.
const (
	sidecarSwitchesNone   = "none"
	sidecarSwitchesBroken = "broken"
)

func init() {
	prometheus.MustRegister(prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Name: "urnetwork_sidecar_switches_revision",
			Help: "The revision of the live switches this process goes by: 0 when none was sent, -1 when it takes none or cannot read them",
		},
		func() float64 {
			revision, err := strconv.ParseInt(SidecarSwitchesState(), 10, 64)
			if err != nil {
				return -1
			}
			return float64(revision)
		},
	))
}

// SidecarSwitchesState is the revision of the live switches this process goes
// by, or why it goes by none.
func SidecarSwitchesState() string {
	defaultSidecarConfigReader.get()
	latest := defaultSidecarConfigReader.latest.Load()
	if latest == nil || latest.switches == nil {
		return sidecarSwitchesNone
	}
	switch read := latest.switches; {
	case read.broken:
		return sidecarSwitchesBroken
	case read.set == nil:
		return "0"
	default:
		return strconv.FormatInt(read.set.Revision, 10)
	}
}

// Reads the file, keeping previous when it is no newer good read. Nil in a
// container that has no live switches.
func loadSidecarSwitches(previous *sidecarSwitchesRead) *sidecarSwitchesRead {
	dir := os.Getenv(switches.DirEnv)
	if dir == "" {
		return nil
	}
	keep := func(read *sidecarSwitchesRead) *sidecarSwitchesRead {
		if previous != nil && (previous.set != nil || *previous == *read) {
			return previous
		}
		return read
	}
	data, err := os.ReadFile(filepath.Join(dir, switches.FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return keep(&sidecarSwitchesRead{})
	}
	var set *switches.Set
	if err == nil {
		env, _ := Env()
		set, err = switches.Parse(env, data)
	}
	if err != nil {
		glog.Errorf("[sidecar]could not read the live switches: %v\n", err)
		return keep(&sidecarSwitchesRead{broken: true})
	}
	if previous != nil && previous.set != nil && set.Revision <= previous.set.Revision {
		return previous
	}
	states := []string{}
	for _, name := range slices.Sorted(maps.Keys(set.Switches)) {
		states = append(states, name+" "+set.Switches[name].State)
	}
	glog.Infof("[sidecar]live switches of revision %d: %s\n", set.Revision, strings.Join(states, ", "))
	return &sidecarSwitchesRead{set: set}
}

// The config with the live switches laid over it, itself when there are none. A
// switch opens only over a file that was read: a process that doesn't know its
// file opens nothing.
func (self *SidecarConfig) withLiveSwitches(read *sidecarSwitchesRead) *SidecarConfig {
	if read == nil || (read.set == nil && !read.broken) {
		return self
	}
	config := *self
	config.serviceGates = maps.Clone(self.serviceGates)
	if config.serviceGates == nil {
		config.serviceGates = map[string]*SidecarServiceGate{}
	}
	config.switches = maps.Clone(self.switches)
	if config.switches == nil {
		config.switches = map[string]bool{}
	}
	for _, live := range switches.All {
		setting := switches.Setting{State: switches.Closed}
		if read.broken {
			// a hold closes every route of every product, which a broken file
			// alone must not do, as a broken sidecar.yml doesn't
			if live.Name == sidecarSwitchRestoreHold {
				continue
			}
		} else {
			sent, ok := read.set.Switches[live.Name]
			if !ok {
				continue
			}
			setting = sent
		}
		open := setting.State == switches.Open
		if open && !self.parsed {
			continue
		}
		config.setLiveSwitch(live.Name, open, setting.Percent)
	}
	return &config
}

// The one live switch that closes by turning on.
const sidecarSwitchRestoreHold = "restore_hold"

// The two that delete for good, purge and drop as one: closed, they delete nothing, and only sidecar.yml turns them on.
const (
	sidecarSwitchDeletes        = "format2.deletes"
	sidecarSwitchDowngradeGrace = "downgrade_grace"
)

// Sets one switch by its live name on a config whose maps are its own.
func (self *SidecarConfig) setLiveSwitch(name string, open bool, percent *int) {
	change := func(gate *SidecarServiceGate) *SidecarServiceGate {
		changed := SidecarServiceGate{writes: true}
		if gate != nil {
			changed = *gate
		}
		if strings.HasSuffix(name, sidecarSwitchWritesSuffix) {
			changed.writes = open
			return &changed
		}
		changed.enabled = open
		if percent != nil {
			changed.percent = *percent
		}
		return &changed
	}
	switch gateName := strings.TrimSuffix(name, sidecarSwitchWritesSuffix); gateName {
	case sidecarSwitchRestoreHold:
		self.restoreHold = !open
	case sidecarSwitchDeletes:
		// opened, sidecar.yml's own modes stand
		if !open && self.format2 != nil {
			format2 := *self.format2
			format2.purge, format2.drop = SidecarFormat2Observe, SidecarFormat2Observe
			self.format2 = &format2
		}
	case sidecarSwitchDowngradeGrace:
		if !open {
			self.downgradeGraceMode = SidecarDowngradeGraceObserve
		}
	case SidecarGateEvs, SidecarGateGkm, SidecarGateSockets, SidecarGateDns, SidecarGateTlsedge, SidecarGateMxedge, SidecarGateSmtpedge, SidecarGateCompute:
		self.serviceGates[gateName] = change(self.serviceGates[gateName])
	case SidecarSwitchEscrowDrawOrder:
		// sent closed, it is an explicit off, which a running Team credit refuses
		self.escrowDrawOrderNamed = true
		self.switches[name] = open
	default:
		self.switches[name] = open
	}
}

// The incident switch of a gate that has one: `evs.writes`.
const sidecarSwitchWritesSuffix = ".writes"
