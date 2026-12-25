//go:build !race

// This file identifies ordinary solver test builds.
package solve

// Records that the solver tests were compiled without the race detector.
const solveRaceEnabled = false
