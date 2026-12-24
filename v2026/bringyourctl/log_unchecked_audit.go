package main

// `bringyourctl log unchecked-audit`: checks a list of revoked ids against the
// services' samples of credentials accepted without their revocation check
// (server session/unchecked_acceptance_log.go; owner decision 2026-12-14,
// "Alert + sampled log"), to find a revoked credential accepted while Redis
// did not answer its revocation check.
//
// A sample names its credential's client, root client, session and network
// only by their log tokens (scrub.go). This computes each revoked id's token
// under the deployment's key (vault log.yml, as `log id-hash`) in the period of
// each sample, and prints each sample that names a revoked id, with a verdict:
//
//   - after: accepted at or after the id's revocation. For a network, only a
//     credential issued before the revocation is covered by it (a password
//     change or sign out everywhere ends the credentials issued before it).
//   - before: accepted before the revocation.
//   - issued-after: a network's credential issued after the network's
//     revocation, which does not cover it.
//   - unknown: the list gives no revocation time for the id.
//
// Times compare to the second, and an acceptance in the second of its
// revocation counts as after it. The samples are bounded (a credential is
// named at its first unchecked acceptance in each ten minutes, and one
// acceptance in 100 besides, within a rate), so a revoked id with no sample
// may still have been accepted: the summary lines beside the samples count
// what the bound dropped.
//
// The revoked list holds one id a line, optionally followed by when it was
// revoked (RFC 3339); # starts a comment. The samples are log lines in any
// export, such as
//
//	warpctl logs main connect --query='unchecked acceptance sample' --since=2026-12-13T07:52:00Z --until=2026-12-14T03:40:00Z --limit=20000 --utc
//
// read from --samples, or standard input. The logs are kept 7 days. Run it
// where the services' vault is mounted, so its key is the services'.

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A sample's verdicts.
const (
	uncheckedAuditAfter       = "after"
	uncheckedAuditBefore      = "before"
	uncheckedAuditIssuedAfter = "issued-after"
	uncheckedAuditUnknown     = "unknown"
)

// The scrubber hashes a line when it writes it, up to this long after the
// sample's time; a sample this close to a period's end may carry the next
// period's tokens.
const uncheckedAuditWriteSlack = time.Minute

// One revoked id of the list.
type uncheckedAuditRevoked struct {
	id server.Id
	// zero when the list gives none
	revokeTime time.Time
}

func logUncheckedAuditCommand(opts docopt.Opts, stdin io.Reader, stdout io.Writer, stderr io.Writer) int {
	revokedPath, _ := opts.String("--revoked")
	revokeds, err := readUncheckedAuditRevoked(revokedPath)
	if err != nil {
		fmt.Fprintf(stderr, "--revoked: %v\n", err)
		return 1
	}
	samples := stdin
	if samplesPath, _ := opts.String("--samples"); samplesPath != "" {
		file, err := os.Open(samplesPath)
		if err != nil {
			fmt.Fprintf(stderr, "--samples: %v\n", err)
			return 1
		}
		defer file.Close()
		samples = file
	}

	settings, err := server.LoadLogScrubSettings()
	if err != nil {
		fmt.Fprintf(stderr, "no log id key (%v): the services name ids by markers without one, so no sample can be matched\n", err)
		return 1
	}
	hasher := connect.NewLogIdHasher(settings.IdHash)

	// the revoked ids by token, for each period a sample falls in
	periodTokens := map[int64]map[string][]uncheckedAuditRevoked{}
	tokensAt := func(at time.Time) map[string][]uncheckedAuditRevoked {
		periodStart := hasher.PeriodStart(at)
		tokens, ok := periodTokens[periodStart.UnixNano()]
		if !ok {
			tokens = map[string][]uncheckedAuditRevoked{}
			for _, revoked := range revokeds {
				token := hasher.HashId(connect.Id(revoked.id), periodStart)
				tokens[token] = append(tokens[token], revoked)
			}
			periodTokens[periodStart.UnixNano()] = tokens
		}
		return tokens
	}

	sampleCount := 0
	unhashedCount := 0
	matchedCount := 0
	verdictCounts := map[string]int{}
	scanner := bufio.NewScanner(samples)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		sample, ok := session.ParseUncheckedAcceptanceSample(scanner.Text())
		if !ok {
			continue
		}
		sampleCount += 1
		fields := []struct {
			name  string
			token string
		}{
			{name: "client", token: sample.ClientId},
			{name: "root", token: sample.RootClientId},
			{name: "session", token: sample.SessionId},
			{name: "network", token: sample.NetworkId},
		}
		if !logIdTokenPattern.MatchString(sample.NetworkId) {
			// written without the key: a marker, or an unscrubbed id
			unhashedCount += 1
		}
		matched := false
		seen := map[string]bool{}
		for _, tokens := range []map[string][]uncheckedAuditRevoked{tokensAt(sample.At), tokensAt(sample.At.Add(uncheckedAuditWriteSlack))} {
			for _, field := range fields {
				if field.token == "" {
					continue
				}
				for _, revoked := range tokens[field.token] {
					key := field.name + " " + revoked.id.String()
					if seen[key] {
						continue
					}
					seen[key] = true
					matched = true
					verdict := uncheckedAuditVerdict(sample, field.name, revoked)
					verdictCounts[verdict] += 1
					revokeText := "-"
					if !revoked.revokeTime.IsZero() {
						revokeText = revoked.revokeTime.UTC().Format(time.RFC3339Nano)
					}
					fmt.Fprintf(
						stdout,
						"%s path=%s credential=%s reason=%s %s=%s revoked=%s verdict=%s\n",
						sample.At.Format(time.RFC3339),
						sample.Path,
						sample.Credential,
						sample.Reason,
						field.name,
						revoked.id,
						revokeText,
						verdict,
					)
				}
			}
		}
		if matched {
			matchedCount += 1
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(stderr, "samples: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "%d samples read, %d of them without the key's tokens; %d name one of %d revoked ids: %d after its revocation, %d before it, %d issued after a network's revocation, %d with no revocation time\n",
		sampleCount,
		unhashedCount,
		matchedCount,
		len(revokeds),
		verdictCounts[uncheckedAuditAfter],
		verdictCounts[uncheckedAuditBefore],
		verdictCounts[uncheckedAuditIssuedAfter],
		verdictCounts[uncheckedAuditUnknown],
	)
	fmt.Fprintf(stdout, "the samples are bounded: a revoked id with no sample may still have been accepted; the summary lines beside them count the samples dropped\n")
	return 0
}

// Whether the sample's acceptance came after revoked's revocation, matched on
// its field.
func uncheckedAuditVerdict(sample *session.UncheckedAcceptanceSample, field string, revoked uncheckedAuditRevoked) string {
	if revoked.revokeTime.IsZero() {
		return uncheckedAuditUnknown
	}
	if sample.At.Before(revoked.revokeTime.Truncate(time.Second)) {
		return uncheckedAuditBefore
	}
	// a network's revocation covers the credentials issued before it
	if field == "network" && !sample.IssueTime.IsZero() && !sample.IssueTime.Before(revoked.revokeTime) {
		return uncheckedAuditIssuedAfter
	}
	return uncheckedAuditAfter
}

func readUncheckedAuditRevoked(path string) ([]uncheckedAuditRevoked, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	revokeds := []uncheckedAuditRevoked{}
	scanner := bufio.NewScanner(file)
	lineNumber := 0
	for scanner.Scan() {
		lineNumber += 1
		text, _, _ := strings.Cut(scanner.Text(), "#")
		fields := strings.Fields(text)
		if len(fields) == 0 {
			continue
		}
		if 2 < len(fields) {
			return nil, fmt.Errorf("line %d: want an id and a revocation time, found %d fields", lineNumber, len(fields))
		}
		id, err := server.ParseId(fields[0])
		if err != nil {
			return nil, fmt.Errorf("line %d: %q is not an id", lineNumber, fields[0])
		}
		revoked := uncheckedAuditRevoked{id: id}
		if len(fields) == 2 {
			revoked.revokeTime, err = time.Parse(time.RFC3339Nano, fields[1])
			if err != nil {
				return nil, fmt.Errorf("line %d: %v", lineNumber, err)
			}
		}
		revokeds = append(revokeds, revoked)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return revokeds, nil
}
