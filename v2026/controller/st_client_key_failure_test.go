package controller

// The ClientKey failure classes read the marks a refusal carries, never its
// text, and their default-level line is sampled per class.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/server/v2026/model"
)

// Each mark is read through wrapping and joining; text alone is never a class.
func TestClientKeyFailureClassReadsTheMarkNotTheText(t *testing.T) {
	detail := errors.New("detail")
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"inactive client", fmt.Errorf("store: %w", model.ErrStClientKeyClientInactive), "client_inactive"},
		{"inactive client in a stage", newClientKeyFailure(clientKeyFailureStore, model.ErrStClientKeyClientInactive), "client_inactive"},
		{"boundary rollback", newClientKeyFailure(clientKeyFailureStore, model.ErrStClientKeyBoundaryRollback), "boundary_rollback"},
		{"history bound", newClientKeyFailure(clientKeyFailureStore, model.ErrStClientKeyHistoryBound), "history_bound"},
		{"history conflict", newClientKeyFailure(clientKeyFailureStore, fmt.Errorf("%w: head", model.ErrStClientKeyHistoryConflict)), "history_conflict"},
		{"domain", errors.Join(ErrStClientKeyDomain, detail), "domain_mismatch"},
		{"cohort", newClientKeyFailure(clientKeyFailureAuthorityRead, fmt.Errorf("%w: lost", errStClientKeyCohortRefused)), "cohort_refused"},
		{"lock timeout", newClientKeyFailure(clientKeyFailureStore, &pgconn.PgError{Code: pgerrcode.LockNotAvailable}), "lock_timeout"},
		{"other database error", newClientKeyFailure(clientKeyFailureStore, &pgconn.PgError{Code: pgerrcode.SerializationFailure}), "store"},
		{"authority read", newClientKeyFailure(clientKeyFailureAuthorityRead, detail), "authority_read"},
		{"signer", newClientKeyFailure(clientKeyFailureSignerMismatch, detail), "signer_mismatch"},
		{"publish", newClientKeyFailure(clientKeyFailurePublish, detail), "publish"},
		{"authority unavailable", newClientKeyFailure(clientKeyFailureAuthorityUnavailable, detail), "authority_unavailable"},
		{"invalid message", newClientKeyFailure(clientKeyFailureInvalidMessage, detail), "invalid_message"},
		// a stage that failed after its caller's context ended is canceled,
		// whatever it carries
		{"canceled stage", newClientKeyFailure(clientKeyFailureCanceled, model.ErrStClientKeyClientInactive), "canceled"},
		{"bare cancellation", context.Canceled, "canceled"},
		{"panic", errors.New("control frame *protocol.ClientKey panicked: boom"), "panic"},
		// a client chooses no class by its text
		{"unmarked text", errors.New("client-key registration names no active client"), "other"},
		{"unmarked class name", errors.New("client_inactive"), "other"},
		{"nil", nil, "other"},
	}
	for _, c := range cases {
		if got := clientKeyFailureClass(c.err); got != c.want {
			t.Errorf("%s: class %q, want %q", c.name, got, c.want)
		}
	}
}

// A class's first failure logs at once; its later failures within the
// interval are counted into its next line; each class has its own interval.
func TestClientKeyFailureLogSamplesOneLinePerClassPerInterval(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	lines := []string{}
	settings := defaultClientKeyFailureLogSettings()
	settings.SampleInterval = time.Minute
	failureLog := newClientKeyFailureLog(settings, func() time.Time { return now }, func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	})
	failure := errors.New("refused")

	failureLog.record("internal", "client_inactive", failure)
	failureLog.record("internal", "client_inactive", failure)
	now = now.Add(30 * time.Second)
	failureLog.record("internal", "client_inactive", failure)
	failureLog.record("http", "authority_read", failure)
	if len(lines) != 2 {
		t.Fatalf("lines %d, want one per class: %q", len(lines), lines)
	}
	if !strings.Contains(lines[0], "ingress=internal class=client_inactive suppressed=0 err=refused") {
		t.Fatalf("first line %q", lines[0])
	}
	if !strings.Contains(lines[1], "ingress=http class=authority_read suppressed=0") {
		t.Fatalf("second class line %q", lines[1])
	}

	// the interval runs from the class's last line
	now = now.Add(30 * time.Second)
	failureLog.record("internal", "client_inactive", failure)
	if len(lines) != 3 || !strings.Contains(lines[2], "class=client_inactive suppressed=2") {
		t.Fatalf("after the interval: %q", lines)
	}
	failureLog.record("http", "authority_read", failure)
	if len(lines) != 3 {
		t.Fatalf("a class logged within its own interval: %q", lines)
	}

	// non-positive logs every failure
	settings.SampleInterval = 0
	failureLog.record("internal", "client_inactive", failure)
	failureLog.record("internal", "client_inactive", failure)
	if len(lines) != 5 {
		t.Fatalf("an unsampled log dropped lines: %q", lines)
	}
}

// A line is one line, carries no url (an rpc endpoint's may hold its
// credential) and no address, and is cut at MaxErrorBytes.
func TestClientKeyFailureLogTextCarriesNoUrlOrAddress(t *testing.T) {
	err := errors.Join(
		errors.New("client-key registration could not read the actual operator version"),
		errors.New(`Post "https://rpc.example/v2/synthetic-endpoint-token": dial tcp 192.0.2.10:443: i/o timeout`),
	)
	text := clientKeyFailureLogText(err, 512)
	for _, leaked := range []string{"synthetic-endpoint-token", "rpc.example", "192.0.2.10", "\n"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("line text %q carries %q", text, leaked)
		}
	}
	if !strings.Contains(text, "[url]") || !strings.Contains(text, "could not read the actual operator version") {
		t.Fatalf("line text %q", text)
	}

	cut := clientKeyFailureLogText(errors.New(strings.Repeat("x", 600)), 16)
	if cut != strings.Repeat("x", 16)+"..." {
		t.Fatalf("cut text %q", cut)
	}
	if clientKeyFailureLogText(err, 0) != "" {
		t.Fatal("a non-positive bound carried text")
	}
}
