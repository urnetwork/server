package main

// `bringyourctl log id-hash`: the token an identifier has in the services' logs,
// so operations can find the lines of an identifier they already know.
//
// No log line carries an unhashed identifier (server scrub.go, connect
// log_id_scrub.go): an id, an email, a wallet, a chain hash, a payment id or
// a phone number becomes "h:" and 12 hex digits, a keyed hash under the
// deployment's key (vault log.yml) whose period key rotates every week. Given
// identifiers as a log line would print them, this prints the token of each in
// the period holding --at (now when omitted) and in the period before it, which
// together cover the 7 days Loki keeps logs, and a LogQL line filter that
// matches either. Run it where the service's vault is mounted (the same
// WARP_VAULT_HOME and WARP_ENV as the service), so its key is the services'.
//
//	bringyourctl log id-hash 0193a1b2-0000-7000-8000-000000000001 buyer@example.com
//
// Without a key there are no tokens: the services' lines carry only markers
// such as "[id]", and the command says so and exits 1.

import (
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A whole token, as connect.LogIdHasher writes one.
var logIdTokenPattern = regexp.MustCompile(`^h:[0-9a-f]{12}$`)

func logIdHashCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	at := server.NowUtc()
	if atText, _ := opts.String("--at"); atText != "" {
		parsed, err := time.Parse(time.RFC3339, atText)
		if err != nil {
			fmt.Fprintf(stderr, "--at: %v\n", err)
			return 1
		}
		at = parsed
	}
	identifiers, _ := opts["<identifier>"].([]string)

	settings, err := server.LoadLogScrubSettings()
	if err != nil {
		fmt.Fprintf(stderr, "no log id key (%v): the services drop identifiers for markers, so there is no token to search for\n", err)
		return 1
	}
	hasher := connect.NewLogIdHasher(settings.IdHash)

	periodStarts := []time.Time{hasher.PeriodStart(at)}
	if rotation := hasher.RotationPeriod(); 0 < rotation {
		periodStarts = append(periodStarts, hasher.PeriodStart(at.Add(-rotation)))
		for _, periodStart := range periodStarts {
			fmt.Fprintf(stdout, "period %s to %s\n", periodStart.Format(time.RFC3339), periodStart.Add(rotation).Format(time.RFC3339))
		}
	} else {
		fmt.Fprintf(stdout, "one period: the key does not rotate\n")
	}

	exitCode := 0
	for _, identifier := range identifiers {
		identifier = strings.TrimSpace(identifier)
		tokens := []string{}
		for _, periodStart := range periodStarts {
			token := string(hasher.Scrub([]byte(identifier), periodStart))
			if !logIdTokenPattern.MatchString(token) {
				tokens = nil
				break
			}
			tokens = append(tokens, token)
		}
		if tokens == nil {
			// the scrubber leaves it as written, so the logs have it as written
			fmt.Fprintf(stderr, "%q is not one identifier the log scrubber recognizes\n", identifier)
			exitCode = 1
			continue
		}
		hexes := []string{}
		for _, token := range tokens {
			hexes = append(hexes, strings.TrimPrefix(token, "h:"))
		}
		fmt.Fprintf(stdout, "%s %s\n", identifier, strings.Join(tokens, " "))
		fmt.Fprintf(stdout, "  loki |~ `h:(%s)`\n", strings.Join(hexes, "|"))
	}
	return exitCode
}
