package monitor

// Signal compute-policy implements SIGNALS.md §33.3 (CSRV-M12-06; DESIGN-COMPUTE §14.7, §5.4; owner decisions 1216,
// 1217 and 1225): the compute policy's and its freshness tickets' pages, each a minute while monitor.yml's compute block
// enables the policy family (compute_signals.go):
//
//   - compute-policy-expiring: the policy within 14 days of its not_after;
//   - compute-ticket-unpublished: the newest published ticket within 36 hours of its end, so a day's ticket is 12 hours
//     late, whichever Mac was to publish it;
//   - compute-ticket-horizon: the owner's newest signed ticket within 10 days of its horizon, while the build machine
//     signs none;
//   - compute-policy-held: the build machine signs nothing, because it knows a newer policy than the storage shows. That
//     is what somebody would do who holds the storage and hides a removal.
//
// Its source is no metric: two Macs sign the policy and the tickets, and no server holds a key or an unpublished
// ticket. factury/release's compute-policy writes the ends into due.json beside the policy, and the tickets are where
// devices fetch them; this signal reads both over HTTPS. due.json is not signed, since no device reads it, and whoever
// holds the storage can write it. So the page for what is published rests on the tickets themselves, verified here as a
// device verifies them: a due.json that says all is well, or doesn't read, never quiets it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/urnetwork/sidecar"
)

// SIGNALS.md §33.3's signal.
func NewComputePolicySignal() Signal {
	return newComputeFamilySignal(computePolicyFamily())
}

// The seconds left to one of the policy's ends, firing under its line.
func computeSecondsLeftRule(class string, line func(settings *ComputeMonitorSettings) time.Duration, symptom string, action string) *computeRule {
	return &computeRule{
		class: class,
		judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
			left, ok := values["left"]
			return ok && left < line(settings).Seconds(), "seconds_left=" + strconv.FormatFloat(left, 'f', 0, 64), ok
		},
		symptom: symptom,
		action:  action,
	}
}

// The policy's family.
func computePolicyFamily() *computeFamily {
	return &computeFamily{
		family: computeFamilyPolicy, number: "33.3", key: "compute-policy", name: "Compute policy",
		probeId: "compute/policy", liveness: "due.json", unobservableClass: "compute-policy-unobservable",
		read: func(ctx context.Context, env *probeEnv, settings *ComputeMonitorSettings) ([]*sidecarStorageSample, error) {
			client, transport := newSubnetArtifactHttpClient()
			defer transport.CloseIdleConnections()
			return readComputePolicy(ctx, client, settings.PolicyServingUrl, sidecar.NewComputePolicyVerifier(sidecar.DefaultAttestSettings()).VerifyTicket, env.now())
		},
		rules: []*computeRule{
			computeSecondsLeftRule("compute-policy-expiring",
				func(settings *ComputeMonitorSettings) time.Duration { return settings.PolicyExpiryWithin },
				computePolicyExpiringRow, computePolicyExpiringAction),
			computeSecondsLeftRule("compute-ticket-unpublished",
				func(settings *ComputeMonitorSettings) time.Duration { return settings.TicketPublishedWithin },
				computeTicketUnpublishedRow, computeTicketUnpublishedAction),
			{
				class: "compute-ticket-horizon",
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					if values["nightly"] == 1 {
						return false, "the build machine signs each night", true
					}
					left, ok := values["left"]
					return ok && left < settings.TicketHorizonWithin.Seconds(), "seconds_left=" + strconv.FormatFloat(left, 'f', 0, 64), ok
				},
				symptom: computeTicketHorizonRow,
				action:  computeTicketHorizonAction,
			},
			{
				class: "compute-policy-held",
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					held, ok := values["held"]
					return held != 0, "held=" + strconv.FormatFloat(held, 'f', 0, 64), ok
				},
				symptom: computePolicyHeldRow,
				action:  computePolicyHeldAction,
			},
		},
	}
}

// The pages' words, the same in the rota's table (page_classes.go).
const (
	computePolicyExpiringRow       = "the compute policy within 14 days of its not_after"
	computePolicyExpiringAction    = "sign a new policy on the release Mac: factury/release's compute-policy run --apply. The build Mac renews it by itself from 30 days before its end, so its log says why it did not"
	computeTicketUnpublishedRow    = "the newest published compute policy ticket within 36 hours of its end"
	computeTicketUnpublishedAction = "publish a ticket from the release Mac: factury/release's compute-policy run --apply --tickets-only; then read the build Mac's nightly job's log. At its end remote calls, enclave creates and searches stop for everybody"
	computeTicketHorizonRow        = "the newest signed ticket within 10 days of its horizon, and the build Mac signs none"
	computeTicketHorizonAction     = "sign new tickets on the release Mac: factury/release's compute-policy; past the horizon remote calls, enclave creates and searches stop"
	computePolicyHeldRow           = "the build Mac knows a newer compute policy than the storage shows, and signs nothing"
	computePolicyHeldAction        = "somebody may be hiding a newer policy: change the storage's access keys, then publish the newest policy again from the release Mac with factury/release's compute-policy; remote work stops within 72 hours of the last ticket"
)

// What due.json holds, as factury/release's compute_policy.go writes it.
type computePolicyDue struct {
	Version    uint64    `json:"version"`
	PolicyEnds time.Time `json:"policy_ends"`
	// The owner's newest batch's end; absent where only the build machine signs.
	TicketsEnd time.Time `json:"tickets_end"`
	// Why the build machine signs nothing; absent where it does. Only whether it is there is read.
	Held string `json:"held"`
}

const (
	// The most of due.json that is read: it holds a few short values.
	computePolicyDueMaxByteCount = 4 * 1024
	// The days a published ticket can still be current for: today's and the three before it, as a device asks for them.
	computePolicyTicketDayCount = 4
)

// A file's bytes, nil where it is not there, or an error where that cannot be told or it is past maxByteCount.
func readComputePolicyFile(ctx context.Context, client *http.Client, url string, what string, maxByteCount int) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("%s has no usable address", what)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%s did not load: %w", what, err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered with status %d", what, response.StatusCode)
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, int64(maxByteCount)+1))
	if err != nil {
		return nil, fmt.Errorf("%s did not load: %w", what, err)
	}
	if maxByteCount < len(content) {
		return nil, fmt.Errorf("%s is past %d bytes", what, maxByteCount)
	}
	return content, nil
}

// Reads the policy's ends as the rules' samples at now. due.json and the tickets are read apart, so one that does not
// read leaves its own rules without a value, which reads unobservable, and never quiets the other's; with neither the
// family is blind.
func readComputePolicy(ctx context.Context, client *http.Client, servingUrl string, verify func(file []byte, now time.Time) (*sidecar.ComputePolicyTicket, error), now time.Time) ([]*sidecarStorageSample, error) {
	due, dueErr := readComputePolicyDue(ctx, client, servingUrl)
	left, nightly, ticketErr := readComputePolicyPublished(ctx, client, servingUrl, verify, now)
	if dueErr != nil && ticketErr != nil {
		return nil, errors.Join(dueErr, ticketErr)
	}
	samples := []*sidecarStorageSample{{check: computeLivenessTag, value: 1}}
	if dueErr == nil {
		held := 0.0
		if due.Held != "" {
			held = 1
		}
		samples = append(samples,
			&sidecarStorageSample{check: computeRuleTag("compute-policy-expiring", "left"), value: due.PolicyEnds.Sub(now).Seconds()},
			&sidecarStorageSample{check: computeRuleTag("compute-policy-held", "held"), value: held})
		// without the owner's batch nothing is left of it, which pages once the build machine's last ticket has ended
		horizon := 0.0
		if !due.TicketsEnd.IsZero() {
			horizon = due.TicketsEnd.Sub(now).Seconds()
		}
		samples = append(samples, &sidecarStorageSample{check: computeRuleTag("compute-ticket-horizon", "left"), value: horizon})
	}
	if ticketErr == nil {
		samples = append(samples, &sidecarStorageSample{check: computeRuleTag("compute-ticket-unpublished", "left"), value: left.Seconds()})
		if nightly {
			samples = append(samples, &sidecarStorageSample{check: computeRuleTag("compute-ticket-horizon", "nightly"), value: 1})
		}
	}
	return samples, nil
}

// Reads due.json. A file that is absent, not whole or without its version and the policy's end is an error.
func readComputePolicyDue(ctx context.Context, client *http.Client, servingUrl string) (*computePolicyDue, error) {
	content, err := readComputePolicyFile(ctx, client, servingUrl+"/due.json", "the compute policy's due.json", computePolicyDueMaxByteCount)
	if err != nil {
		return nil, err
	}
	due := &computePolicyDue{}
	if json.Unmarshal(content, due) != nil || due.Version == 0 || due.PolicyEnds.IsZero() {
		return nil, errors.New("the compute policy's due.json does not hold a version and the policy's end")
	}
	return due, nil
}

// How long the published tickets still carry remote work, none left with no current one, and whether one of them is the
// build machine's. A file that does not verify is no ticket a device takes, so it counts for nothing.
func readComputePolicyPublished(ctx context.Context, client *http.Client, servingUrl string, verify func(file []byte, now time.Time) (*sidecar.ComputePolicyTicket, error), now time.Time) (time.Duration, bool, error) {
	settings := sidecar.DefaultAttestSettings()
	left, nightly := time.Duration(0), false
	for daysBack := range computePolicyTicketDayCount {
		name := sidecar.ComputePolicyTicketFileName(now.UTC().AddDate(0, 0, -daysBack))
		file, err := readComputePolicyFile(ctx, client, servingUrl+"/"+name, "the compute policy's ticket", settings.TicketMaxByteCount)
		if err != nil {
			return 0, false, err
		}
		if file == nil {
			continue
		}
		ticket, err := verify(file, now)
		if err != nil || !ticket.Current(now, settings) {
			continue
		}
		left = max(left, ticket.NotAfter.Sub(now))
		nightly = nightly || ticket.Signer().Builder
	}
	return left, nightly, nil
}
