package server

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// The services that carry users' traffic refuse a debug verbosity outside
// local development (owner, 2026-12-16: "No traffic logs"). At verbosity 0
// they log no destination and no session pair. Their verbose levels do: the
// connect service logs each session's open and close and the source and
// destination clients of a transfer (connect/resident.go, transport.go), and
// the hosted proxy runs the connect library, whose verbose levels log each
// flow's destination port and the domain of each DNS query it resolves. A
// verbosity is process-wide and read once at start (BY_LOG_V, -v, and glog's
// per-file -vmodule), so raising it would log those for everyone the process
// serves until it restarts. So such a main refuses to start with any verbose
// level, the way a main refuses to start when it cannot scrub its logs
// (RefuseToStartUnscrubbed): a debug raise can never become a traffic log.
//
// Local development (WARP_ENV local, or no WARP_ENV, as in tests) may raise
// it.

// Whether env allows a traffic service's verbose levels.
func trafficVerbosityAllowed(env string) bool {
	return env == "" || env == "local"
}

// Why a traffic service must not start in env at verbosity v with vmodule, or
// nil. v and vmodule are glog's flag values as set. Pure.
func trafficVerbosityError(env string, v string, vmodule string) error {
	if trafficVerbosityAllowed(env) {
		return nil
	}
	if level, err := strconv.ParseInt(strings.TrimSpace(v), 10, 32); err != nil || 0 < level {
		return fmt.Errorf("log verbosity %q in %s; a traffic service runs at 0 outside local development", v, env)
	}
	for _, setting := range strings.Split(vmodule, ",") {
		pattern, levelText, found := strings.Cut(strings.TrimSpace(setting), "=")
		if strings.TrimSpace(pattern) == "" && !found {
			continue
		}
		if level, err := strconv.ParseInt(strings.TrimSpace(levelText), 10, 32); err != nil || 0 < level {
			return fmt.Errorf("log vmodule %q in %s; a traffic service runs at 0 outside local development", vmodule, env)
		}
	}
	return nil
}

// Refuses to start a traffic service (cli/connect, cli/proxy) whose verbosity
// is above 0 outside local development: says why, flushes, and exits 1. A
// traffic service's main calls it right after installing its scrubber.
func (self *CommandLogs) RefuseTrafficVerbosity() {
	v := ""
	if f := flag.Lookup("v"); f != nil {
		v = f.Value.String()
	}
	vmodule := ""
	if f := flag.Lookup("vmodule"); f != nil {
		vmodule = f.Value.String()
	}
	env, _ := Env()
	if err := trafficVerbosityError(env, v, vmodule); err != nil {
		fmt.Fprintf(os.Stderr, "[env]%s: refusing to start, so that no destination or session is logged\n", err)
		self.Exit(1)
	}
}
