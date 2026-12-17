// Private producer releases retain their own closed dependency inventories.
// A new qualified release never relabels the historical control producer.
package controller

import "errors"

// This names an immutable source release, not an adjustable scoring setting.
const roundBaselineLocalFixturesRelease = "coverage-local-fixtures/1"
const roundBaselineImageBranchesRelease = "coverage-image-branches/1"
const roundBaselinePrivateProbeRelease = "coverage-private-probe/1"
const roundBaselinePrivateProbeV2Release = "coverage-private-probe/2"

// An omitted discriminator preserves every historical dependency byte. The
// explicit new release is usable only with the prospective coverage contract.
func roundBaselinePreparationConfiguredDependencies(config roundBaselinePreparationConfig) (map[string]string, string, error) {
	// by the config's source graph: the legacy graph's producers, or the
	// twelve-repository graph's (roundBaselinePreparationReleaseDependencies);
	// an explicit release below names a legacy graph's work coverage program
	dependencies, program, err := roundBaselinePreparationReleaseDependencies(config.SourceGraphPolicy, config.G2VolumePolicy, config.WorkCoveragePolicy)
	if err != nil || config.ReleaseKind == "" {
		return dependencies, program, err
	}
	if (config.ReleaseKind != roundBaselineLocalFixturesRelease && config.ReleaseKind != roundBaselineImageBranchesRelease && config.ReleaseKind != roundBaselinePrivateProbeRelease && config.ReleaseKind != roundBaselinePrivateProbeV2Release) || config.WorkCoveragePolicy == nil || program != "prepare-round-baseline-work-coverage.sh" {
		return nil, "", errors.New("unsupported explicit baseline producer release")
	}
	// All other files retain the original sealed digests. These changed assets
	// are the independently qualified local-fixture source release.
	for name, digest := range map[string]string{
		"evaluator-work-coverage.sh":     "5d2d9bef902944eb6db166628dd8bc8adc57ce668f118efd493319af63aa8802",
		"network-boundary.sh":            "ab08d9d480600c931e058756fc0c961e3ad1cb36df3d3fd7ea5ad063607f3c6d",
		"docker-id-map.sh":               "ecf319fccdd00a2ab76871ec0a29693abca83e3a99ee1ee5c508bc1b076d96a0",
		"resource-boundary.sh":           "2d8fee49fff639f7c44d0e865d299cf020e062f6c1fa35933e30d5fb6710db5a",
		"retain-failure-evidence.sh":     "3aeea5ceaabe938da85e61ed7793ef25a514d91259e25f2664a7f3bbbe778521",
		"build-submission.sh":            "7cd460da98c5014e1acd85072e5de9000390acaeb39dc3ca7a783d531cb1bddd",
		"submission-builder-identity.sh": "97281a179b680778c416f708b2d0abb95810eaa84ed15b87d2644b4467a86c49",
		"prepare-evaluation-source.sh":   "e53d989b3ef2ee2854380768558ed7acf20a35af8a985ec81edbfa63790cdd92",
		"competitionpatch":               "45f20ba5a1272216596159a28a0f4227caae2349150359c3144285309661b9b1",
		"competitionpatch.sha256":        "5495244d334d9aa8fdf5ff8e0d42672fbb21ea78b82b624f069989e7801fab53",
	} {
		dependencies[name] = digest
	}
	if config.ReleaseKind == roundBaselineImageBranchesRelease || config.ReleaseKind == roundBaselinePrivateProbeRelease || config.ReleaseKind == roundBaselinePrivateProbeV2Release {
		// Metadata normalization lives only in the throwaway legacy candidate
		// build layer. The control producer, scorer and frozen image are unchanged.
		dependencies["Dockerfile.submission"] = "3cf1e3e7f5ddb036334106bc107468358c6c9800861d11125b4b1db7882f1c5f"
	}
	if config.ReleaseKind == roundBaselinePrivateProbeRelease {
		// Scoped namespace inspection uses the proxy's existing non-root role;
		// old sealed releases retain their original probe bytes.
		dependencies["docker-id-map.sh"] = "23f0122b6842e6f0fa983d82d3c94e598c94fa2e28675b32bef0821df2950066"
	}
	if config.ReleaseKind == roundBaselinePrivateProbeV2Release {
		// The private subevaluation corrections after the first private probe
		// release changed four of its helpers. Each helper sources the
		// ownership library beside it, which this release pins too. The
		// validator is a fresh go1.27.4 build of ./cli/competitionpatch at
		// a18c9c4bd8 with that revision's locked siblings (CGO_ENABLED=0
		// GOOS=linux GOARCH=amd64 GOEXPERIMENT=greenteagc, -mod=readonly
		// -trimpath -buildvcs=false), and its pin file is the validator's
		// lowercase SHA-256 and a newline.
		for name, digest := range map[string]string{
			"docker-id-map.sh":             "aa65c93074a1694e4c5c84d238cf75f00adef68deb8ba9a343cd5b14c7288658",
			"build-submission.sh":          "a2744eaa697325f5b2c8ac435e9b1c07c700295b4cab928433d160e5487d1913",
			"prepare-evaluation-source.sh": "4d42871f85ec9e858cd2f47c00d67f8c031f5042f837cbe3d191d22ab78e0c58",
			"retain-failure-evidence.sh":   "3564892405032dc26eece29854a2b7b3a24e96e939b61f1850d1fceabe2b9829",
			"subevaluation-ownership.sh":   "530360de7721995ee4dcf830a5ad1c3355562b6803d968475ed684771f4eca84",
			"competitionpatch":             "b4f3619e4ff15e84b4bd47ecd76face37094e3d1d61362641d1d1331ee367027",
			"competitionpatch.sha256":      "c72a91683c4b126e93838c2891cdd373f6f14ae39139683f88bb12998929145a",
		} {
			dependencies[name] = digest
		}
	}
	return dependencies, program, nil
}
