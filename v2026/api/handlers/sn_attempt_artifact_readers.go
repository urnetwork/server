package handlers

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/controller"
)

// The methods of the attempt object reads, as the read metric names them.
const (
	snAttemptArtifactReadGet  = "get"
	snAttemptArtifactReadHead = "head"
)

// The readers and answers of the attempt object reads, as the read metric
// names them.
const (
	snAttemptArtifactReaderOperator  = "operator"
	snAttemptArtifactReaderValidator = "validator"
	snAttemptArtifactReaderNone      = "none"
	snAttemptArtifactReaderUnchecked = "unchecked"
	snAttemptArtifactAnswerServed    = "served"
	snAttemptArtifactAnswerRefused   = "refused"
)

var snAttemptArtifactReads = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "sn",
	Name:      "attempt_artifact_reads_total",
	Help:      "Requests to GET and HEAD /sn/attempt-artifact, by method, reader and answer. reader: operator (the operator secret of the monitor), validator (an admitted validator's bearer and class token), none (neither), unchecked (a bearer that could not be checked while a dependency is down). answer: served; or refused, 401 for none and 503 for unchecked, once st.yml attempt_artifact_reads is sign-in. While reads are open, none and unchecked are served",
}, []string{"method", "reader", "answer"})

func init() {
	prometheus.MustRegister(snAttemptArtifactReads)
	// every series from the start, so a change is an increase from zero
	for _, method := range []string{snAttemptArtifactReadGet, snAttemptArtifactReadHead} {
		for _, reader := range []string{snAttemptArtifactReaderOperator, snAttemptArtifactReaderValidator, snAttemptArtifactReaderNone, snAttemptArtifactReaderUnchecked} {
			for _, answer := range []string{snAttemptArtifactAnswerServed, snAttemptArtifactAnswerRefused} {
				snAttemptArtifactReads.WithLabelValues(method, reader, answer)
			}
		}
	}
}

// Whether the attempt object reads sign in now: st.yml attempt_artifact_reads
// (controller.StAttemptArtifactReadsSignIn). Replaceable only by tests.
var snAttemptArtifactReadsSignIn = controller.StAttemptArtifactReadsSignIn

// Who reads the attempt objects (GET and HEAD /sn/attempt-artifact). Their
// records and proofs name providers and the outcome of each trial, so the
// reads sign in (owner decision 51, 2026-12-12: "Sign-in, 30-day delete"): the
// operator's monitor with the operator secret, and an admitted validator with
// its bearer and class token (verifyEvidenceReaderOf). Until validators run
// the reader that signs in, the reads stay open to everyone (signIn false,
// st.yml's default). Signed in, everyone else is answered 401, and a bearer
// that cannot be checked now 503. No answer may be kept by a cache. Reports
// whether the route may answer the request.
func admitSnAttemptArtifactReader(method string, signIn bool, w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "private, no-store")
	reader, err := verifyEvidenceReaderOf(r)
	label := snAttemptArtifactReaderLabel(reader, err)
	if !signIn || label == snAttemptArtifactReaderOperator || label == snAttemptArtifactReaderValidator {
		snAttemptArtifactReads.WithLabelValues(method, label, snAttemptArtifactAnswerServed).Inc()
		return true
	}
	snAttemptArtifactReads.WithLabelValues(method, label, snAttemptArtifactAnswerRefused).Inc()
	refuseVerifyEvidenceReader(w, reader, err)
	return false
}

// The read metric's name of a reader.
func snAttemptArtifactReaderLabel(reader verifyEvidenceReader, err error) string {
	switch {
	case err != nil:
		return snAttemptArtifactReaderUnchecked
	case reader == verifyEvidenceReaderOperator:
		return snAttemptArtifactReaderOperator
	case reader == verifyEvidenceReaderValidator:
		return snAttemptArtifactReaderValidator
	}
	return snAttemptArtifactReaderNone
}
