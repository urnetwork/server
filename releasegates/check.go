package releasegates

// Holds one set of config files to the list: what is open and for whom, what is there, and what the files may not do.

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server"
)

// What the check goes by. VaultFile and ConfigFile say of a file whether it is there and how long it is.
type Facts struct {
	Env string
	Now time.Time
	// the sidecar.yml to be sent, and the one that runs, nil where none does
	Next *server.SidecarConfig
	Live *server.SidecarConfig
	// Next's shares by gate, as the file spells them: its reader takes one out of range for none
	Percents map[string]int
	// the keys that Next's text has, and the clusters under file_clusters
	Keys         []string
	FileClusters []string
	// the lines of the other files, false where they are gone
	Delegated bool
	Search    bool
	Holds     bool
	// the api is built to take every network once full_sign_ins_since has passed
	EnrollBuild bool
	// how many networks preview_networks names
	Previewed int
	// this build moves a network's storage back to its own devices (model.NetworkLogLocalSettings.MoveHome)
	StorageHome bool
	// evs' blocks on all its hosts by the vault's services.yml, 0 where it does not say
	EvsBlocks int
	// what a person said, by the need's name
	Confirmed  map[string]Confirmation
	VaultFile  func(name string) (byteCount int64, there bool)
	ConfigFile func(name string) (byteCount int64, there bool)
}

// Who says that a need is met, and since when.
type Confirmation struct {
	By string `yaml:"by"`
	At string `yaml:"at"`
}

// sidecar.yml's line that opens enrollment for everybody from its time on.
const fullSignInsKey = "full_sign_ins_since"

// One gate as the files leave it.
type State struct {
	Gate  *Gate
	Reach Reach
	// the needs that are not there, by name, with what is missing
	Missing []Missing
}

type Missing struct {
	Need string
	Text string
}

// What the files give, and why they may not be sent.
type Report struct {
	States  []*State
	Refused []string
}

func (self *Facts) reach(name string) Reach {
	on := func(open bool) Reach {
		if open {
			return Everybody
		}
		return Closed
	}
	switch name {
	case GateDelegated:
		return on(self.Delegated)
	case GateSearch:
		return on(self.Search)
	case GateHolds:
		return on(self.Holds)
	case GateEnroll:
		if _, ok := self.Next.FullSignInsSince(self.Now); ok && self.EnrollBuild {
			return Everybody
		} else if 0 < self.Previewed {
			return Listed
		}
		return Closed
	case GateGrace:
		return on(self.Next.DowngradeGraceMode().Deletes())
	case GateDeletion:
		return on(self.Next.Format2().Purge() == server.SidecarFormat2On && self.Next.Format2().Drop() == server.SidecarFormat2On)
	case server.SidecarGateDns:
		return on(self.Next.Service(name).Enabled())
	}
	if slices.Contains(byNetwork, name) {
		return gateReach(self.Next.Service(name))
	}
	return on(self.Next.Switch(name))
}

func gateReach(gate *server.SidecarServiceGate) Reach {
	switch {
	case !gate.Enabled():
		return Closed
	case gate.Percent() == 100:
		return Everybody
	case 0 < gate.Percent():
		return Share
	case len(gate.NetworkIds()) == 0:
		return Closed
	}
	return Listed
}

func (self *Facts) missing(gate *Gate, reach Reach) []Missing {
	names := slices.Clone(gate.Needs)
	if reach != Listed {
		names = append(names, gate.NeedsForAll...)
	}
	missing := []Missing{}
	for _, name := range names {
		need := Needs[name]
		if need.look != nil {
			if text := need.look(self); text != "" {
				missing = append(missing, Missing{Need: name, Text: text})
			}
		} else if said := self.Confirmed[name]; said.By == "" || said.At == "" {
			missing = append(missing, Missing{Need: name, Text: "nobody has said so in " + ConfirmedFile})
		}
	}
	return missing
}

// Holds the files to the list.
func Check(facts *Facts) *Report {
	report := &Report{}
	refuse := func(format string, args ...any) {
		report.Refused = append(report.Refused, fmt.Sprintf(format, args...))
	}
	reaches := map[string]Reach{}
	for i := range Gates {
		gate := &Gates[i]
		reaches[gate.Name] = facts.reach(gate.Name)
	}
	for i := range Gates {
		gate := &Gates[i]
		reach := reaches[gate.Name]
		state := &State{Gate: gate, Reach: reach, Missing: facts.missing(gate, reach)}
		report.States = append(report.States, state)
		if reach == Closed {
			continue
		}
		if reach == Share {
			refuse("%s is open for %d percent of the networks. The release opens for our own test networks, then for everybody", gate.Name, facts.Next.Service(gate.Name).Percent())
		}
		for _, missing := range state.Missing {
			refuse("%s is open without %s: %s", gate.Name, missing.Need, missing.Text)
		}
		for _, before := range gate.After {
			// a switch for everybody beside gates for our own networks is how those networks try it
			if reaches[before] == Closed || reach == Everybody && slices.Contains(byNetwork, gate.Name) && reaches[before] != Everybody {
				refuse("%s is open before %s, which it needs", gate.Name, before)
			}
		}
	}
	facts.checkNumbers(refuse)
	facts.checkEnrollment(reaches, refuse)
	if facts.Live != nil {
		facts.checkSteps(reaches, refuse)
	}
	return report
}

// A share that the reader would take for none, and the line that has to be there.
func (self *Facts) checkNumbers(refuse func(format string, args ...any)) {
	for name, percent := range self.Percents {
		if percent < 0 || 100 < percent {
			refuse("%s has percent %d, which the services read as 0", name, percent)
		}
	}
	for i := range Gates {
		gate := &Gates[i]
		if gate.File != SidecarFile || gate.Name == GateDeletion || gate.Name == GateEnroll || slices.Contains(self.Keys, gate.Name) {
			continue
		}
		refuse("%s has no line in sidecar.yml, which is as good as closed: say it", gate.Name)
	}
}

// The day on which everybody can set up a device is one that has come: a time still ahead, or one that does not read,
// counts as closed here and would open enrollment later with nothing checked. Once it is open, no gate may be open for
// our own networks alone.
func (self *Facts) checkEnrollment(reaches map[string]Reach, refuse func(format string, args ...any)) {
	if _, ok := self.Next.FullSignInsSince(self.Now); !ok && slices.Contains(self.Keys, fullSignInsKey) {
		refuse("%s is there and is no time that has passed: it would open enrollment by itself, with nothing checked. Take the line out, or let --since write it", fullSignInsKey)
	}
	if reaches[GateEnroll] != Everybody {
		return
	}
	for _, name := range byNetwork {
		if reaches[name] == Listed {
			refuse("everybody can set up a device, and %s is open for our own networks alone", name)
		}
	}
}

// What the step from the running file to the next one may not do.
func (self *Facts) checkSteps(reaches map[string]Reach, refuse func(format string, args ...any)) {
	live := *self
	live.Next = self.Live
	for _, name := range []string{"evs", "gkm"} {
		if reaches[name] < live.reach(name) {
			refuse("%s is open for fewer networks than now: it takes files away from people who have them. In an accident close evs.writes", name)
		}
	}
	if live.reach("escrow_draw_order") == Everybody && reaches["escrow_draw_order"] == Closed {
		refuse("escrow_draw_order never closes once a Team has its credit line")
	}
	before, had := self.Live.FullSignInsSince(self.Now)
	after, has := self.Next.FullSignInsSince(self.Now)
	switch {
	case had && !has:
		refuse("full_sign_ins_since is gone, which ends enrollment for everybody")
	case had && after.Before(before):
		refuse("full_sign_ins_since moved back, so older sign-ins count as full ones")
	}
}

func (self Reach) String() string {
	switch self {
	case Listed:
		return "our own networks"
	case Share:
		return "a share"
	case Everybody:
		return "everybody"
	}
	return "closed"
}

// Says the report in words. How it is closed again goes with everything that is open where brakes asks for it.
func (self *Report) Write(out io.Writer, facts *Facts, brakes bool) {
	for _, state := range self.States {
		fmt.Fprintf(out, "%-18s%s: %s\n", state.Reach, state.Gate.Name, state.Gate.Gives)
		for _, missing := range state.Missing {
			need := Needs[missing.Need]
			fmt.Fprintf(out, "%18sneeds %s, from %s\n%18s(%s: %s)\n", "", strings.ReplaceAll(need.Text, "<env>", facts.Env), need.Who, "", missing.Need, missing.Text)
		}
		if brakes && state.Reach != Closed {
			brake := state.Gate.Brake
			if brake == liveSwitch {
				brake = fmt.Sprintf(brake, state.Gate.Name)
			}
			fmt.Fprintf(out, "%18sto close it: %s\n", "", strings.ReplaceAll(brake, "<env>", facts.Env))
		}
	}
	if len(self.Refused) == 0 {
		fmt.Fprintf(out, "\nThese files can be sent.\n")
		return
	}
	fmt.Fprintf(out, "\nDON'T send these files:\n")
	for _, refused := range self.Refused {
		fmt.Fprintf(out, "  %s\n", refused)
	}
}
