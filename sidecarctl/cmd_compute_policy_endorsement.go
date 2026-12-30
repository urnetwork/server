// --cloud-endorsement: the launch endorsements of a cloud's machines, read from files for the commands that check what is
// to be signed.

package main

import (
	"flag"
	"fmt"
	"strings"
)

// The usage of --cloud-endorsement, in every command that checks what is to be signed.
const computePolicyCloudEndorsementUsage = "[--cloud-endorsement=<file>]..."

// A launch endorsement is a few kilobytes: its certificates and one measurement for each size of machine.
const computePolicyCloudEndorsementMaxByteCount = 256 * 1024

// The files of --cloud-endorsement: launch endorsements as the cloud published them, recorded beside a real machine
// (build/cloud/prove-own-cloud.zsh). A policy with a profile that takes its firmware measurement from one is built, signed
// and published only on an endorsement that a device's reader reads (sidecar's attest_policy_build_endorsement.go).
type computePolicyCloudEndorsements []string

// flag.Value: the files given so far.
func (self *computePolicyCloudEndorsements) String() string {
	return strings.Join(*self, ",")
}

// flag.Value: one more file.
func (self *computePolicyCloudEndorsements) Set(path string) error {
	*self = append(*self, path)
	return nil
}

// Registers the flag with flags. The files are in what it answers once flags are parsed.
func computePolicyCloudEndorsementFlag(flags *flag.FlagSet) *computePolicyCloudEndorsements {
	paths := &computePolicyCloudEndorsements{}
	flags.Var(paths, "cloud-endorsement", "a cloud's launch endorsement as it was published; once for each file")
	return paths
}

// settings with the files read, the caller's own left as they are.
func (self *computePolicyCloudEndorsements) read(settings *computePolicyCommandSettings) (*computePolicyCommandSettings, error) {
	read := *settings
	for _, path := range *self {
		endorsement, err := readComputePolicyFile(path, "cloud's launch endorsement", computePolicyCloudEndorsementMaxByteCount)
		if err != nil {
			return nil, err
		}
		if len(endorsement) == 0 {
			return nil, fmt.Errorf("the cloud's launch endorsement at %s is empty", path)
		}
		read.cloudEndorsements = append(read.cloudEndorsements[:len(read.cloudEndorsements):len(read.cloudEndorsements)], endorsement)
	}
	return &read, nil
}
