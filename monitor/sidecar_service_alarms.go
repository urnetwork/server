package monitor

// SIGNALS.md §31.2's sidecar-service-alarm, a class of the log tail (§1.5): a fault that evs, gkm or their jobs in
// taskworker say alarms, such as a stored object whose bytes break its form, a key that holds other bytes than its
// writer's, or a batch evacuation cannot settle. Each is one error line, "[evs] alarm <kind>: ..." or
// "[gkm] alarm <kind>: ...". Such faults are rare and most answer no 5xx, so neither sidecar-service-failure's share nor
// the unknown errors' rate ever holds one: each line warns by itself.

import (
	"regexp"
)

// One alarm at error severity, whether read from glog itself or in warpctl's source envelope: the engine, then the kind.
// The line begins with its header, so a line that quotes an alarm is none.
var sidecarServiceAlarmRe = regexp.MustCompile(
	`^(?:E[0-9]{4} [0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6} +[0-9]+ [A-Za-z0-9_]+\.go:[1-9][0-9]*\] ` +
		`|(?:\[[A-Za-z0-9._-]+\])?\[(?:evs|gkm|taskworker)\](?:\[g[0-9]+\])?(?:\[cid:[0-9a-f]{12}\])?\[E\]` +
		logTimestampRe.String() + `\[[A-Za-z0-9_]+\.go:[1-9][0-9]*\])\[(evs|gkm)\] alarm ([a-z][a-z0-9_]{0,63})(?:[: ]|$)`)

// The alarm's engine and kind, "" for a line that is none.
func sidecarServiceAlarmParts(line string) (engine string, kind string) {
	match := sidecarServiceAlarmRe.FindStringSubmatch(line)
	if match == nil {
		return "", ""
	}
	// logTimestampRe holds a group of its own, so the two are the last
	return match[len(match)-2], match[len(match)-1]
}

// Each kind is a fault of its own.
func sidecarServiceAlarmGroup(line string) string {
	engine, kind := sidecarServiceAlarmParts(line)
	if engine == "" {
		return ""
	}
	return engine + "/" + kind
}

// The engine and the kind alone: what follows names a repo, a ref or a key.
func sidecarServiceAlarmSample(line string) string {
	engine, kind := sidecarServiceAlarmParts(line)
	return "[" + engine + "] alarm " + kind + " (the repo, ref and key are in the service's log)"
}
