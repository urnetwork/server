//go:build race

// This file identifies race-instrumented solver test builds.
package solve

// Records that the solver tests were compiled with the race detector, which
// multiplies the time the scale test extrapolates.
const solveRaceEnabled = true
