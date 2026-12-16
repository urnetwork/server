// `sidecarctl compute policy scan-corpus` (DESIGN-COMPUTE §5.4's codenames, D-TEEP-7: "each release's strings are
// scanned for them"): the release disclosure scan's matcher. build/all/release-disclosure-corpus.py reads a release
// producer's inventory, checks each file against its digest, decodes its strings and runs this command with the
// operator's registry (UR_COMPUTE_POLICY_PRODUCTION_DENY_FILE) and nothing else in its environment, sending each
// string as one JSON string on a line of standard input. The command holds each string to the registry as production
// signing holds a policy's (sidecar.ComputePolicyProductionDenyList) and answers by its exit status alone, the
// scanner's protocol:
//
//	0   every line was one JSON string, the stream ended after a newline, and none holds a registry entry
//	65  a string holds a registry entry
//	66  the registry is missing or invalid
//	1   anything else: a line that is not one JSON string, invalid UTF-8, a stream past its bound, ending inside a
//	    line or holding no line at all
//
// It is the one sidecarctl command that exits other than 0, 1 or 2: sidecarctl's run maps every error to 1, so a
// match and a broken registry exit here, after their line on standard error, which names the registry line that
// matched and never the string, the entry or the registry's path.

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"unicode/utf8"

	"github.com/urnetwork/sidecar"
)

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute policy scan-corpus",
		usage:   "< <one JSON string per line>",
		summary: "Hold each release string on standard input to the operator's registry of staging-only identifiers: exit 65 on a match, 66 for a missing or invalid registry (the release disclosure scan's matcher).",
		run:     runComputePolicyScanCorpus,
	})
}

// The scan's exit statuses, the release disclosure scanner's protocol (build/all/release-disclosure-corpus.py).
const (
	computePolicyScanClean           = 0
	computePolicyScanInvalid         = 1
	computePolicyScanMatch           = 65
	computePolicyScanInvalidRegistry = 66
)

// Runs the scan over standard input and exits with its status where that is a match or a broken registry, which
// sidecarctl's own mapping would make 1.
func runComputePolicyScanCorpus(args []string, out io.Writer) error {
	if len(args) != 0 {
		return sidecarctlUsageErrorf("scan-corpus takes no arguments; the strings come on standard input")
	}
	status, err := scanComputePolicyCorpus(defaultComputePolicyCommandSettings(), os.Stdin, out)
	switch status {
	case computePolicyScanClean:
		return nil
	case computePolicyScanMatch, computePolicyScanInvalidRegistry:
		fmt.Fprintf(os.Stderr, "sidecarctl compute policy scan-corpus: %s\n", err)
		os.Exit(status)
	}
	return err
}

// Reads the registry, then input's lines, each one JSON string, and answers the protocol's status with what caused it:
// computePolicyScanClean only once every line has been read and none holds an entry.
func scanComputePolicyCorpus(settings *computePolicyCommandSettings, input io.Reader, out io.Writer) (int, error) {
	identifiers, err := readComputePolicyProductionDenyFile(settings)
	if err != nil {
		return computePolicyScanInvalidRegistry, err
	}
	list, err := sidecar.NewComputePolicyProductionDenyList(identifiers)
	if err != nil {
		return computePolicyScanInvalidRegistry, err
	}
	if settings.scanMaxInputByteCount <= 0 || settings.scanReadByteCount <= 0 {
		return computePolicyScanInvalid, errors.New("the scan's bounds are not positive")
	}
	reader := bufio.NewReaderSize(io.LimitReader(input, settings.scanMaxInputByteCount+1), settings.scanReadByteCount)
	total := int64(0)
	count := 0
	for {
		line, err := reader.ReadBytes('\n')
		total += int64(len(line))
		if settings.scanMaxInputByteCount < total {
			return computePolicyScanInvalid, fmt.Errorf("the release strings are past %d bytes", settings.scanMaxInputByteCount)
		}
		if err == io.EOF {
			if len(line) != 0 {
				return computePolicyScanInvalid, fmt.Errorf("the release strings end inside line %d", count+1)
			}
			break
		}
		if err != nil {
			return computePolicyScanInvalid, fmt.Errorf("the release strings do not read: %w", err)
		}
		count += 1
		text, err := computePolicyScanRecord(line[:len(line)-1])
		if err != nil {
			return computePolicyScanInvalid, fmt.Errorf("line %d: %w", count, err)
		}
		if err := list.CheckReleaseText(text); err != nil {
			return computePolicyScanMatch, fmt.Errorf("line %d: %w", count, err)
		}
	}
	if count == 0 {
		return computePolicyScanInvalid, errors.New("no release string came, so nothing was scanned")
	}
	fmt.Fprintf(out, "%d release strings hold no staging-only identifier\n", count)
	return computePolicyScanClean, nil
}

// record as the one JSON string it must be, valid UTF-8 throughout, which encoding/json would otherwise mend.
func computePolicyScanRecord(record []byte) (string, error) {
	if !utf8.Valid(record) || len(record) == 0 || record[0] != '"' {
		return "", errors.New("not one JSON string of valid UTF-8")
	}
	text := ""
	if err := json.Unmarshal(record, &text); err != nil {
		return "", errors.New("not one JSON string")
	}
	if bytes.ContainsAny(record, "\r") {
		// a JSON string carries a carriage return escaped, never raw
		return "", errors.New("not one JSON string")
	}
	return text, nil
}
