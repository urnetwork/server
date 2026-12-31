//go:build sidecar_pending

package controller

// The plans of a binary with the compute plans' and the Teams' tables: Pro without a compute plan keeps its own log.
var computeNoticeOverrunPlans = []computeNoticeOverrunPlan{
	{name: "Community"},
	{name: "Pro", pro: true},
	{name: "a compute plan", pro: true, compute: true, readsRoles: true},
	{name: "Team", pro: true, team: true, readsRoles: true},
}
