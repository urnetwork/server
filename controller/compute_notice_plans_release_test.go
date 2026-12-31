//go:build !sidecar_pending

package controller

// The plans of a binary with main's migrations alone, which has no table for a compute plan or a Team: api holds the
// log of every Pro network there.
var computeNoticeOverrunPlans = []computeNoticeOverrunPlan{
	{name: "Community"},
	{name: "Pro", pro: true, readsRoles: true},
}
