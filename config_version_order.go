// The order of two config releases, for state that hosts on different releases
// share while a release rolls out.
package server

import (
	"github.com/coreos/go-semver/semver"
)

// Whether candidate is a strictly newer config version than reference. An
// empty or unparsable version on either side has no order. Within a release
// only build metadata orders versions, as in warp. A docker tag form such as
// 2026.10.13-host-1071053750 carries the build code in the prerelease
// instead, so a release without build metadata on either side has no order
// rather than losing to any version that has it.
func ConfigVersionNewer(candidate string, reference string) bool {
	if candidate == "" || reference == "" {
		return false
	}
	candidateVersion, err := semver.NewVersion(candidate)
	if err != nil {
		return false
	}
	referenceVersion, err := semver.NewVersion(reference)
	if err != nil {
		return false
	}
	if candidateVersion.Major == referenceVersion.Major && candidateVersion.Minor == referenceVersion.Minor &&
		candidateVersion.Patch == referenceVersion.Patch {
		if candidateVersion.Metadata == "" || referenceVersion.Metadata == "" {
			return false
		}
		return referenceVersion.Metadata < candidateVersion.Metadata
	}
	return referenceVersion.LessThan(*candidateVersion)
}
