//go:build sidecar_testhooks

// What the worker's command decides about a preparation configuration, for a test that owns no root-owned release
// directory.
package controller

import (
	"bytes"
	"maps"

	"github.com/urnetwork/server/model"
)

// Testing_CheckRoundBaselinePreparationRelease answers as `--baseline-preparation-config` does for content, up to the
// files the configuration names.
func Testing_CheckRoundBaselinePreparationRelease(content []byte) error {
	var config roundBaselinePreparationConfig
	if err := decodeCompetitionPreparationJson(bytes.NewReader(content), 64*1024, &config); err != nil {
		return err
	}
	return checkRoundBaselinePreparationRelease(config)
}

// Testing_RoundBaselinePreparationSeals returns the program and the seals of a scoring policy's release of the ten
// repositories, and what this tree pins for its release of the twelve, where an empty seal is one nobody recorded.
func Testing_RoundBaselinePreparationSeals(policy model.CompetitionG2VolumePolicy, coverage *model.CompetitionWorkCoveragePolicy) (
	program string, seals map[string]string, sidecarProgram string, sidecarSeals map[string]string, err error) {
	seals, program, err = roundBaselinePreparationPolicyDependencies(policy, coverage)
	if err != nil {
		return "", nil, "", nil, err
	}
	producer, digest, sidecarProgram, err := roundBaselineSidecarProducer(policy, coverage)
	if err != nil {
		return "", nil, "", nil, err
	}
	sidecarSeals = maps.Clone(roundBaselineSidecarDependencyDigests())
	sidecarSeals[producer] = digest
	return program, seals, sidecarProgram, sidecarSeals, nil
}
