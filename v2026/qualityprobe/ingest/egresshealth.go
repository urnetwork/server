package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// The egress-health submission: one run's tallies, names and flags in the
// server's fixed wire format.

// One class's ok/total tally over the destinations
// this run sampled.
type EgressHealthClassTally struct {
	Ok    int `json:"ok"`
	Total int `json:"total"`
}

// The fixed contract of the server's
// controller.SubmitProviderEgressHealthArgs
// (POST /network/provider-egress-health, X-UR-Operator-Secret header), and the
// submission an in-process operator hands that same controller.
//
// The server rejects unknown fields, so this struct's json tags are not a
// convention here -- they are the wire format, and a rename on either side
// makes every submission 400. Legacy reports use server arrival time; explicit
// URL evidence carries its validated actual measurement time so publication
// retries cannot rejuvenate a rolling success or security event.
type EgressHealthSubmission struct {
	ClientId         string                         `json:"client_id"`
	RunId            string                         `json:"run_id"`
	CycleStartedAt   time.Time                      `json:"cycle_started_at,omitempty"`
	UrlProbeEvidence *egresshealth.UrlProbeEvidence `json:"url_probe_evidence,omitempty"`
	// With TotalCount, covers every class over the loads this run sampled and
	// measured, after their retries: ok is a load that passed on some attempt,
	// total - ok a load that failed every one, which is what the index and the
	// one-in-ten rule count. The server checks that ClassResults sums to
	// exactly these two. A load that was not measured, and a canary, is in
	// neither -- see below.
	OkCount      int                               `json:"ok_count"`
	TotalCount   int                               `json:"total_count"`
	ClassResults map[string]EgressHealthClassTally `json:"class_results"`
	// The tallies and failed names of the dissolved reputation class, which
	// is scored with the sites now (GEOMAP §11.3).
	// They stay on the wire, always zero and empty, for one release, because a
	// server that still declares them keeps decoding the body; the server
	// accepts them as zero and ignores them.
	ReputationOk          int    `json:"reputation_ok"`
	ReputationTotal       int    `json:"reputation_total"`
	FailedNames           string `json:"failed_names"`
	ReputationFailedNames string `json:"reputation_failed_names"`
	// Deliberately outside all score fields. One
	// unauthenticated destination is a hard provider failure even when the
	// remaining sampled destinations make the percentage look healthy.
	TlsAuthenticationFailure bool `json:"tls_authentication_failure"`
	// The count and names of the loads whose tunnel was gone
	// for their last attempt and could not be re-created in time: neither
	// passed nor failed, and already out of ok/total, so the server can tell
	// a short run from a thin one and never counts them against the exit.
	NotMeasuredCount int    `json:"not_measured_count"`
	NotMeasuredNames string `json:"not_measured_names"`
	// The passed and failed destinations loaded as
	// canaries from a place they are marked incompatible with: unscored, out
	// of every count, and what the server reads to unmark a place once a site
	// works there again (GEOMAP §11.4).
	CanaryPassedNames string `json:"canary_passed_names"`
	CanaryFailedNames string `json:"canary_failed_names"`
	// The classes too thin, for the provider's place, to
	// fill their sample: the pool's signal, comma-joined in class order.
	ShortClasses string `json:"short_classes"`
}

// Records one egress-health run for one provider.
//
// Until this existed the run was a log line and nothing else, so the one
// signal that says whether a provider carries traffic at all rolled off with
// the container logs.
//
// A server with no health endpoint (404) answers egresshealth.ErrUnsupported,
// which is a clean skip rather than a failure: the prober keeps working
// against a deployment that has not shipped this endpoint yet, it just records
// no health. This mirrors the bandwidth path exactly.
//
// The run is submitted over the loads it measured: a run whose tunnel died
// and could not be re-created for some of its loads is still a measurement of
// the rest, and those loads are named apart. A zero-total URL receipt may still
// carry independent validated TLS events, without adding a quality trial or
// satisfying the rolling quota.
func (self *Client) SubmitEgressHealth(
	ctx context.Context,
	providerClientId string,
	res *egresshealth.Result,
) error {
	body := NewEgressHealthSubmission(providerClientId, res)
	if body == nil {
		return nil
	}
	if self.countryCheckEvidenceRefused.Load() {
		body.UrlProbeEvidence = body.UrlProbeEvidence.WithoutCountryCheck()
	}
	if self.fullTestEvidenceRefused.Load() {
		body.UrlProbeEvidence = body.UrlProbeEvidence.WithoutFullTest()
	}
	if self.dnsEvidenceRefused.Load() {
		body.UrlProbeEvidence = body.UrlProbeEvidence.WithoutDns()
	}
	undecoded, err := self.postEgressHealth(ctx, body)
	// A server that predates the evidence's country check, its full test or its
	// DNS phases refuses the whole body for a field it does not know, before it
	// stores anything, so a prober deployed ahead of it would lose every
	// outcome. The same run is sent once more without the newest of them, then
	// without the next one too, and once a server takes that, this client, the
	// taskworker's for one pass, sends no more of what it dropped.
	dropped := []*atomic.Bool{}
	for _, newer := range []struct {
		has     func(*egresshealth.UrlProbeEvidence) bool
		without func(*egresshealth.UrlProbeEvidence) *egresshealth.UrlProbeEvidence
		refused *atomic.Bool
	}{
		{(*egresshealth.UrlProbeEvidence).HasCountryCheck, (*egresshealth.UrlProbeEvidence).WithoutCountryCheck, &self.countryCheckEvidenceRefused},
		{(*egresshealth.UrlProbeEvidence).HasFullTest, (*egresshealth.UrlProbeEvidence).WithoutFullTest, &self.fullTestEvidenceRefused},
		{(*egresshealth.UrlProbeEvidence).HasDns, (*egresshealth.UrlProbeEvidence).WithoutDns, &self.dnsEvidenceRefused},
	} {
		if !undecoded || !newer.has(body.UrlProbeEvidence) {
			continue
		}
		body.UrlProbeEvidence = newer.without(body.UrlProbeEvidence)
		dropped = append(dropped, newer.refused)
		if undecoded, err = self.postEgressHealth(ctx, body); err == nil {
			for _, refused := range dropped {
				refused.Store(true)
			}
		}
	}
	return err
}

// What the server answers a body it can not decode with, unlike any other
// refusal, and unlike a failure to store the run.
const undecodedBodyMessage = "Bad request"

// Posts one run. undecoded is whether the server refused it as a body it can
// not decode, which is what it makes of a field it does not know.
func (self *Client) postEgressHealth(ctx context.Context, body *EgressHealthSubmission) (undecoded bool, err error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return false, err
	}

	healthUrl := strings.TrimRight(self.ServerUrl, "/") + "/network/provider-egress-health"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, healthUrl, bytes.NewReader(buf))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-UR-Operator-Secret", self.OperatorSecret)

	resp, err := self.httpClient().Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return false, nil
	case http.StatusNotFound:
		return false, egresshealth.ErrUnsupported
	case http.StatusUnauthorized:
		return false, ErrUnauthorized
	default:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		undecoded = resp.StatusCode == http.StatusBadRequest && strings.TrimSpace(string(msg)) == undecodedBodyMessage
		return undecoded, RejectedError(resp.StatusCode, string(msg))
	}
}

// The client-side half of SubmitEgressHealth, shared by every transport: the
// run as submitted, or nil when nothing was measured -- submitting a zero would
// be indistinguishable from a total blackhole, which is a false accusation
// against a provider whose check simply did not run. A run without an id is
// given one here, on res, so every retry of it carries the same identity.
func NewEgressHealthSubmission(providerClientId string, res *egresshealth.Result) *EgressHealthSubmission {
	if res == nil {
		return nil
	}
	if res.RunId == "" {
		res.RunId = connect.NewId().String()
	}

	classResults := map[string]EgressHealthClassTally{}
	for class, summary := range res.ByClass {
		classResults[string(class)] = EgressHealthClassTally{Ok: summary.Ok, Total: summary.Total}
	}
	shortClasses := make([]string, 0, len(res.ShortClasses))
	for _, class := range res.ShortClasses {
		shortClasses = append(shortClasses, string(class))
	}

	return &EgressHealthSubmission{
		ClientId:                 providerClientId,
		RunId:                    res.RunId,
		CycleStartedAt:           res.CycleStartedAt,
		UrlProbeEvidence:         res.UrlProbeEvidence,
		OkCount:                  res.OkCount,
		TotalCount:               res.Total,
		ClassResults:             classResults,
		TlsAuthenticationFailure: res.TlsAuthenticationFailure,
		NotMeasuredCount:         res.NotMeasured,
		// Bounded like probe_failure, and for the same reason: a run with
		// many failures names dozens of destinations under
		// -egress-health-all, and a submission the server rejects for length
		// would leave the measured health unacknowledged. Cut on element
		// boundaries with a dropped count -- see truncateNameList and
		// MaxNameListLen.
		FailedNames:       truncateNameList(res.FailedNames(), MaxNameListLen),
		NotMeasuredNames:  truncateNameList(res.NotMeasuredNames(), MaxNameListLen),
		CanaryPassedNames: truncateNameList(res.CanaryPassedNames(), MaxNameListLen),
		CanaryFailedNames: truncateNameList(res.CanaryFailedNames(), MaxNameListLen),
		ShortClasses:      strings.Join(shortClasses, ","),
	}
}
