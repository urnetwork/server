//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The ripgrep that FIND-3, FIND-4 and FILE-8 hold ur rg to. They name ripgrep 15.2.0, and the worker's image has an
// older one.

package sidecare2e

import "os"

// Names ripgrep 15.2.0 for the worker, which container/make-inputs.py --ripgrep takes from its release. Without it the
// cases have the worker's own, and FIND-3 and FIND-4 say so.
const userFindRgEnv = "UR_E2E_RIPGREP"

// The ripgrep that every rg call is held to: the one the run was handed, else the worker's own.
func userFindRgOracle() string {
	if handed := os.Getenv(userFindRgEnv); handed != "" {
		return handed
	}
	return "rg"
}
