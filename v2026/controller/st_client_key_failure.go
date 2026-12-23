package controller

// The failure classes of a ClientKey control (SetClientKey), the `cause` of
// urnetwork_connect_control_frame_failures_total{message="client_key"}, and a
// default-level log line sampled per class. A ClientKey control used to count
// every failure as `other` and log it only at V(1); on 2026-12-07 a third of
// the connect ingress's ClientKey controls failed and nothing told why.
//
// Each refusal is marked where it happens: model's sentinels for the store's
// refusals, errStClientKeyCohortRefused for the registration cohort's, and
// clientKeyFailure for the stage that failed. The classification reads the
// marks with errors.Is and errors.As, never the error text, so the class set
// is fixed whatever a client sends.

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The classes. "panic" and "other" are shared with the other control messages
// (controlFrameErrorClass).
const (
	// the control is malformed: no message, or a key of another length
	clientKeyFailureInvalidMessage = "invalid_message"
	// the key names another key-history domain than the operator's
	clientKeyFailureDomainMismatch = "domain_mismatch"
	// the caller's context ended first
	clientKeyFailureCanceled = "canceled"
	// the operator authority is not configured or not usable here: st config,
	// signers or the evidence store
	clientKeyFailureAuthorityUnavailable = "authority_unavailable"
	// the registration cohort refused the registration or lost it
	clientKeyFailureCohortRefused = "cohort_refused"
	// the operator authority's chain read failed
	clientKeyFailureAuthorityRead = "authority_read"
	// the chain names another root signer than this operator's
	clientKeyFailureSignerMismatch = "signer_mismatch"
	// the client is not active: removed before its registration committed
	clientKeyFailureClientInactive = "client_inactive"
	// the client's registration waited out its lock timeout
	clientKeyFailureLockTimeout = "lock_timeout"
	// the stored history cannot be extended by the registration
	clientKeyFailureHistoryConflict = "history_conflict"
	// the registration's authority boundary precedes the stored head's
	clientKeyFailureBoundaryRollback = "boundary_rollback"
	// the client has registered its lifetime's generations
	clientKeyFailureHistoryBound = "history_bound"
	// any other failure of the store's transaction
	clientKeyFailureStore = "store"
	// the registration committed but its evidence could not be published
	clientKeyFailurePublish = "publish"
	clientKeyFailurePanic   = "panic"
	clientKeyFailureOther   = "other"
)

// The registration cohort refused a registration (capacity, another operator
// owner, a closing cohort) or lost it before its authority read.
var errStClientKeyCohortRefused = errors.New("client-key registration cohort refused the registration")

// A ClientKey registration failure marked with the class of the stage that
// failed. Its text is its cause's, so the reply and logs read as before.
type clientKeyFailure struct {
	class string
	err   error
}

func newClientKeyFailure(class string, err error) error {
	if err == nil {
		return nil
	}
	return &clientKeyFailure{class: class, err: err}
}

func (self *clientKeyFailure) Error() string {
	return self.err.Error()
}

func (self *clientKeyFailure) Unwrap() error {
	return self.err
}

// The class of a ClientKey control's failure: one of the fixed classes above.
func clientKeyFailureClass(err error) string {
	if err == nil {
		return clientKeyFailureOther
	}
	var failure *clientKeyFailure
	marked := errors.As(err, &failure)
	var pgErr *pgconn.PgError
	switch {
	case marked && failure.class == clientKeyFailureCanceled:
		return clientKeyFailureCanceled
	case errors.Is(err, model.ErrStClientKeyClientInactive):
		return clientKeyFailureClientInactive
	case errors.Is(err, model.ErrStClientKeyBoundaryRollback):
		return clientKeyFailureBoundaryRollback
	case errors.Is(err, model.ErrStClientKeyHistoryBound):
		return clientKeyFailureHistoryBound
	case errors.Is(err, model.ErrStClientKeyHistoryConflict):
		return clientKeyFailureHistoryConflict
	case errors.Is(err, ErrStClientKeyDomain):
		return clientKeyFailureDomainMismatch
	case errors.Is(err, errStClientKeyCohortRefused):
		return clientKeyFailureCohortRefused
	case errors.As(err, &pgErr) && pgErr.Code == pgerrcode.LockNotAvailable:
		return clientKeyFailureLockTimeout
	case marked:
		return failure.class
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return clientKeyFailureCanceled
	case controlFrameErrorClass(err) == clientKeyFailurePanic:
		// observeControlFrame's text for a handler that panicked
		return clientKeyFailurePanic
	default:
		return clientKeyFailureOther
	}
}

// The ingress label of a control frame's context, as observeControlFrame
// reads it.
func controlFrameIngress(ctx context.Context) string {
	if ctx != nil {
		if httpIngress, _ := ctx.Value(controlHttpIngressKey{}).(bool); httpIngress {
			return "http"
		}
	}
	return "internal"
}

// Bounds the default-level lines of ClientKey registration failures.
type clientKeyFailureLogSettings struct {
	// The least time between two lines of one class. The failures of the class
	// in between are counted into its next line. Non-positive logs every
	// failure.
	SampleInterval time.Duration
	// The most bytes of a failure's error text one line carries; longer text
	// is cut. Non-positive carries none.
	MaxErrorBytes int
}

func defaultClientKeyFailureLogSettings() *clientKeyFailureLogSettings {
	return &clientKeyFailureLogSettings{
		// a class failing at tens a second costs one line a minute, and a
		// new class shows within a minute of its first failure
		SampleInterval: time.Minute,
		// a database or chain read error fits whole
		MaxErrorBytes: 512,
	}
}

// Samples ClientKey registration failures into the default log: a class's
// first failure logs at once, then at most one line per SampleInterval,
// which counts the failures it stands for. A line carries the ingress, the
// class and the error text, never a client id or key (owner 2026-12-01: no
// client details in logs); urls in the text are replaced. Safe for concurrent
// use. The classes are a fixed set, so the per-class state is bounded.
type clientKeyFailureLog struct {
	settings *clientKeyFailureLogSettings
	now      func() time.Time
	logf     func(format string, args ...any)

	stateLock    sync.Mutex
	classSamples map[string]*clientKeyFailureSample
}

// One class's line state.
type clientKeyFailureSample struct {
	loggedAt time.Time
	// the class's failures since its last line, which that line did not carry
	suppressedCount uint64
}

func newClientKeyFailureLog(settings *clientKeyFailureLogSettings, now func() time.Time, logf func(format string, args ...any)) *clientKeyFailureLog {
	return &clientKeyFailureLog{
		settings:     settings,
		now:          now,
		logf:         logf,
		classSamples: map[string]*clientKeyFailureSample{},
	}
}

var defaultClientKeyFailureLog = newClientKeyFailureLog(defaultClientKeyFailureLogSettings(), time.Now, glog.Warningf)

// Logs the failure when its class has had no line for SampleInterval.
func (self *clientKeyFailureLog) record(ingress string, class string, err error) {
	now := self.now()
	suppressedCount, logged := func() (uint64, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		sample, found := self.classSamples[class]
		if !found {
			sample = &clientKeyFailureSample{}
			self.classSamples[class] = sample
		} else if 0 < self.settings.SampleInterval && now.Sub(sample.loggedAt) < self.settings.SampleInterval {
			sample.suppressedCount += 1
			return 0, false
		}
		suppressedCount := sample.suppressedCount
		sample.loggedAt = now
		sample.suppressedCount = 0
		return suppressedCount, true
	}()
	if !logged {
		return
	}
	self.logf(
		"[control]client key registration failed: ingress=%s class=%s suppressed=%d err=%s\n",
		ingress,
		class,
		suppressedCount,
		clientKeyFailureLogText(err, self.settings.MaxErrorBytes),
	)
}

// A scheme://... url, which may carry an endpoint's credential.
var clientKeyFailureUrlPattern = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// The error text a line carries: one line, urls and addresses replaced, at
// most maxBytes of it.
func clientKeyFailureLogText(err error, maxBytes int) string {
	if err == nil || maxBytes <= 0 {
		return ""
	}
	text := strings.Join(strings.Fields(err.Error()), " ")
	text = clientKeyFailureUrlPattern.ReplaceAllString(text, "[url]")
	text = server.ScrubAddrsText(text)
	if maxBytes < len(text) {
		text = strings.ToValidUTF8(text[:maxBytes], "") + "..."
	}
	return text
}
