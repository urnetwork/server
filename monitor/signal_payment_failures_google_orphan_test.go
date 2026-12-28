package monitor

// Google Play renewals of deleted accounts are a note: the paid history stays
// after the renewal was canceled, and a charge that no live network can be
// credited for has its own finding.

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func googleOrphanAlerts(t *testing.T, rows ...Row) Alerts {
	t.Helper()
	alerts, err := NewPaymentFailuresSignal().Run(context.Background(), syntheticSettings(&syntheticSource{
		postgresFn: func(string) ([]Row, error) { return rows, nil },
	}))
	if err != nil {
		t.Fatal(err)
	}
	return alerts
}

// Deleted accounts with Play history are no finding, however many and
// however old.
func TestPaymentGoogleOrphanIsNoFinding(t *testing.T) {
	for _, row := range []Row{
		{"orphan_renewal", "google", "1", "3600", "3600"},
		{"orphan_renewal", "google", "40", "31536000", "60"},
	} {
		if alerts := googleOrphanAlerts(t, row); len(alerts) != 0 {
			t.Fatalf("Google renewals of deleted accounts raised %d alert(s), want none: %s", len(alerts), alerts[0].Identity())
		}
	}
}

// A paid Play purchase that no live network can be credited for is still
// found beside the note.
func TestPaymentGoogleOrphanLeavesUncreditedCharges(t *testing.T) {
	alerts := googleOrphanAlerts(t,
		Row{"orphan_renewal", "google", "2", "7200", "600"},
		Row{"credit_unfulfillable", "google", "1", "600", "600"},
	)
	if len(alerts) != 1 {
		t.Fatalf("alerts = %d, want the uncredited charge alone", len(alerts))
	}
	if alert := requireAlertClass(t, alerts, "payment-credit-unfulfillable"); alert.Target != "google" || alert.Severity != SeverityWarn {
		t.Fatalf("uncredited Google charge = %s %s, want a warning for google", alert.Severity, alert.Target)
	}
}

// Every other recurring market keeps its warning.
func TestPaymentGoogleOrphanLeavesOtherMarkets(t *testing.T) {
	for _, market := range paymentFailuresOrphanMarkets {
		if market == "google" {
			continue
		}
		alerts := googleOrphanAlerts(t,
			Row{"orphan_renewal", "google", "1", "3600", "3600"},
			Row{"orphan_renewal", market, "1", "3600", "3600"},
		)
		if len(alerts) != 1 {
			t.Fatalf("%s: alerts = %d, want its renewal alone", market, len(alerts))
		}
		if alert := requireAlertClass(t, alerts, "payment-renewal-orphan"); alert.Target != market || alert.Severity != SeverityWarn {
			t.Fatalf("%s: renewal of a deleted account = %s %s, want a warning", market, alert.Severity, alert.Target)
		}
	}
}

// Missing or malformed database evidence stays an error; the note does not
// make it a healthy result.
func TestPaymentGoogleOrphanUnavailableEvidenceRemainsUnknown(t *testing.T) {
	sourceErr := errors.New("synthetic source unavailable")
	valid := Row{"orphan_renewal", "google", "1", "3600", "3600"}
	for _, c := range []struct {
		name string
		rows []Row
		err  error
		want string
	}{
		{name: "no answer", err: sourceErr, want: sourceErr.Error()},
		{name: "partial answer", rows: []Row{valid}, err: sourceErr, want: sourceErr.Error()},
		{name: "no count", rows: []Row{{"orphan_renewal", "google", "0", "3600", "3600"}}, want: "invalid count"},
		{name: "ages reversed", rows: []Row{{"orphan_renewal", "google", "1", "60", "3600"}}, want: "invalid newest age"},
		{name: "twice", rows: []Row{valid, valid}, want: "repeated a group"},
	} {
		alerts, err := NewPaymentFailuresSignal().Run(context.Background(), syntheticSettings(&syntheticSource{
			postgresFn: func(string) ([]Row, error) { return c.rows, c.err },
		}))
		if err == nil || !strings.Contains(err.Error(), c.want) || len(alerts) != 0 {
			t.Fatalf("%s: alerts = %d, err = %v, want an error with %q", c.name, len(alerts), err, c.want)
		}
	}
}
