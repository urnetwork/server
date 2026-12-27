package releasegates

// The two files that the release sends are made from the one that is prepared: for our own test networks alone, and
// without the gates whose need is not there. Only lines change, so what is said beside them stays.

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server"
)

// A gate's one line of sidecar.yml: its name, what it holds, and what is said beside it.
var gateLinePattern = regexp.MustCompile(`^  ([a-z0-9_]+): \{(.*)\}(\s*#.*)?$`)

var (
	percentPattern  = regexp.MustCompile(`percent: \d+`)
	networksPattern = regexp.MustCompile(`networks: \[[^\]]*\]`)
)

// The same file for networkIds alone: every gate that opens by network names them at percent 0, and so does
// preview_networks, so that they can enroll while nobody else can. What is a switch for everybody stays as it is, since
// nobody else has a device yet.
func ForNetworks(sidecarYml string, networkIds []server.Id) (string, error) {
	if len(networkIds) == 0 {
		return "", fmt.Errorf("no network is named")
	}
	ids := []string{}
	for _, networkId := range networkIds {
		ids = append(ids, networkId.String())
	}
	listed := "networks: [" + strings.Join(ids, ", ") + "]"
	changed := map[string]bool{}
	lines := strings.Split(sidecarYml, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "  preview_networks: ") {
			lines[i] = "  preview_" + listed
			changed["preview_networks"] = true
			continue
		}
		match := gateLinePattern.FindStringSubmatch(line)
		if match == nil || !slices.Contains(byNetwork, match[1]) {
			continue
		}
		held := percentPattern.ReplaceAllString(networksPattern.ReplaceAllString(match[2], listed), "percent: 0")
		if !strings.Contains(held, listed) || !strings.Contains(held, "percent: 0") {
			return "", fmt.Errorf("the line of %s has no networks or no percent", match[1])
		}
		lines[i] = "  " + match[1] + ": {" + held + "}" + match[3]
		changed[match[1]] = true
	}
	for _, name := range append([]string{"preview_networks"}, byNetwork...) {
		if !changed[name] {
			return "", fmt.Errorf("sidecar.yml has no line of its own for %s", name)
		}
	}
	return strings.Join(lines, "\n"), nil
}

// The line that opens enrollment for everybody, written as a comment until its day.
var fullSignInsPattern = regexp.MustCompile(`(?m)^  (# )?full_sign_ins_since: .*$`)

// evs' line without a count of its blocks.
var evsLinePattern = regexp.MustCompile(`(?m)^(  evs: \{[^}#]*)\}`)

// The same file with what the release day alone can say: how many evs blocks there are, by services.yml, where the line
// has no count, and since says when ur.io's limited sign-in was on every host, which opens enrollment for everybody. A
// zero since changes nothing there.
func Fill(sidecarYml string, facts *Facts, since time.Time) (string, error) {
	if _, ok := facts.Next.EvsBlocks(); !ok && 0 < facts.EvsBlocks {
		filled := evsLinePattern.ReplaceAllString(sidecarYml, fmt.Sprintf("${1}, blocks: %d}", facts.EvsBlocks))
		if filled == sidecarYml {
			return "", fmt.Errorf("sidecar.yml has no line of its own for evs")
		}
		sidecarYml = filled
	}
	if !since.IsZero() {
		if len(fullSignInsPattern.FindAllString(sidecarYml, -1)) != 1 {
			return "", fmt.Errorf("sidecar.yml needs one line for full_sign_ins_since, which may be a comment")
		}
		sidecarYml = fullSignInsPattern.ReplaceAllString(sidecarYml, "  full_sign_ins_since: "+since.UTC().Format(time.RFC3339))
	}
	return sidecarYml, nil
}

// The same file with each gate closed whose need is not there, and with what it waits for beside it. What waits for a gate
// that closes so is closed too. The names of the closed ones, in the list's order.
func CloseUnmet(sidecarYml string, facts *Facts) (string, []string, error) {
	closing := map[string]string{}
	for {
		before := len(closing)
		for i := range Gates {
			gate := &Gates[i]
			if gate.File != SidecarFile || gate.Name == GateEnroll || closing[gate.Name] != "" || facts.reach(gate.Name) == Closed {
				continue
			}
			if missing := facts.missing(gate, facts.reach(gate.Name)); 0 < len(missing) {
				need := Needs[missing[0].Need]
				closing[gate.Name] = fmt.Sprintf("waits for %s: %s", need.Who, need.Text)
				continue
			}
			for _, name := range gate.After {
				if closing[name] != "" {
					closing[gate.Name] = "waits for " + name
					break
				}
			}
		}
		if len(closing) == before {
			break
		}
	}
	lines := strings.Split(sidecarYml, "\n")
	for i, line := range lines {
		match := gateLinePattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		held, why := match[2], closing[match[1]]
		if why != "" {
			held = strings.Replace(held, "enabled: true", "enabled: false", 1)
			if match[1] == GateGrace {
				held = "mode: observe"
			}
		}
		if deletion := closing[GateDeletion]; match[1] == server.SidecarGateFormat2 && deletion != "" {
			held = strings.NewReplacer("purge: on", "purge: observe", "drop: on", "drop: observe").Replace(held)
			why = strings.TrimPrefix(why+"; purge and drop "+deletion, "; ")
		}
		if why == "" {
			continue
		}
		if held == match[2] {
			return "", nil, fmt.Errorf("the line of %s cannot be closed as it is written", match[1])
		}
		lines[i] = "  " + match[1] + ": {" + held + "}  # " + strings.ReplaceAll(why, "<env>", facts.Env)
	}
	names := []string{}
	for i := range Gates {
		if closing[Gates[i].Name] != "" {
			names = append(names, Gates[i].Name)
		}
	}
	return strings.Join(lines, "\n"), names, nil
}
