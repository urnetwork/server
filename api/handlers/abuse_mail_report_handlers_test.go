//go:build sidecar_pending

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
)

// A mail report's body carrying headers.
func testAbuseMailReportBody(t testing.TB, headers string) string {
	t.Helper()
	body, err := json.Marshal(&AbuseMailReportArgs{Headers: []byte(headers)})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// POST /abuse/mail-report takes one message's header block from a sidecar's own client, hands on its very bytes and
// nothing of the caller, and answers alike whether or not it joined. A body past the headers, no header block, a
// credential that is no sidecar's and none at all take nothing, and its reports count with the form's.
func TestAbuseMailReportRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() || !server.SidecarMg9Linked() {
			t.Skip("the route answers 503 without MG5 and MG9: this case runs with -tags sidecar_pending")
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		world := newTestSmtpWorld(t, ctx)
		taken := [][]byte{}
		result, acceptErr := &controller.AbuseIntakeResult{}, error(nil)
		settings := DefaultAbuseRouteSettings()
		settings.ReportAddressLimit = 3
		reports := &testAbuseReportSink{}
		handlers := NewAbuseHandlers(&AbuseHandlersDeps{
			RateLimitExcluded: func(addr netip.Addr) bool { return addr != netip.MustParseAddr("192.0.2.10") },
			AcceptReport:      reports.accept,
			AcceptMailReport: func(ctx context.Context, headerBlock []byte) (*controller.AbuseIntakeResult, error) {
				taken = append(taken, bytes.Clone(headerBlock))
				return result, acceptErr
			},
			Settings: settings,
		})
		call := func(authorization string, body string) *testAbuseRouteAnswer {
			return testAbuseRouteCall(t, handlers, "POST", "/abuse/mail-report", authorization, "192.0.2.50:41000", body)
		}

		// a byte that is no UTF-8 stays as it was signed
		headers := "From: a@spam.example\r\nSubject: caf\xe9\r\n\r\n"
		unjoined := call(world.clientBearer, testAbuseMailReportBody(t, headers))
		result = &controller.AbuseIntakeResult{Joined: true, CaseId: server.NewId(), Opened: true}
		joined := call(world.clientBearer, testAbuseMailReportBody(t, headers))
		if unjoined.status != http.StatusOK || joined.status != http.StatusOK || unjoined.body != joined.body || !strings.Contains(joined.body, `"received":true`) {
			t.Fatalf("unjoined %d %q, joined %d %q", unjoined.status, unjoined.body, joined.status, joined.body)
		}
		if len(taken) != 2 || string(taken[0]) != headers || string(taken[1]) != headers {
			t.Fatalf("took %q", taken)
		}

		for name, body := range map[string]string{
			"a body past the headers": testAbuseMailReportBody(t, headers+"the text of the message"),
			"text past a bare line":   testAbuseMailReportBody(t, "From: a@spam.example\n\nthe text of the message"+"\r\n\r\n"),
			"text past a mixed line":  testAbuseMailReportBody(t, "From: a@spam.example\n\r\nthe text of the message"+"\r\n\r\n"),
			"no blank line":           testAbuseMailReportBody(t, "From: a@spam.example\r\n"),
			"a bare blank line":       testAbuseMailReportBody(t, "\r\n\r\n"),
			"nothing":                 testAbuseMailReportBody(t, ""),
			"past the bound":          testAbuseMailReportBody(t, "X: "+strings.Repeat("h", settings.ReportHeaderBlockMaxByteCount)+"\r\n\r\n"),
		} {
			answer := call(world.clientBearer, body)
			if answer.status != http.StatusBadRequest || strings.Contains(answer.body, "spam.example") {
				t.Errorf("%s: %d %q", name, answer.status, answer.body)
			}
		}
		stranger := newTestSmtpWorld(t, ctx)
		if answer := call(world.clientBearer, testAbuseMailReportBody(t, headers)); answer.status != http.StatusForbidden {
			t.Errorf("a client that is no sidecar: %d", answer.status)
		}
		for name, bearer := range map[string]string{"the network's own credential": stranger.networkBearer, "no credential": ""} {
			if answer := call(bearer, testAbuseMailReportBody(t, headers)); answer.status == http.StatusOK || answer.status == http.StatusServiceUnavailable {
				t.Errorf("%s: %d", name, answer.status)
			}
		}
		if len(taken) != 2 {
			t.Fatalf("%d reports taken, want the two whole ones", len(taken))
		}

		acceptErr = errors.New("planted-store-words")
		if answer := call(stranger.clientBearer, testAbuseMailReportBody(t, headers)); answer.status != http.StatusServiceUnavailable || strings.Contains(answer.body, "planted") {
			t.Fatalf("a store that did not answer: %d %q", answer.status, answer.body)
		}
		acceptErr = nil

		// the form's reports and a person's count together against one address
		for range 2 {
			if answer := testAbuseRouteCall(t, handlers, "POST", "/abuse/report", "", "192.0.2.10:41000", testAbuseReportBody(t, "spam", []string{"https://elsewhere.example/"}, nil)); answer.status != http.StatusOK {
				t.Fatalf("the form: %d", answer.status)
			}
		}
		statuses := []int{}
		for range 2 {
			statuses = append(statuses, testAbuseRouteCall(t, handlers, "POST", "/abuse/mail-report", stranger.clientBearer, "192.0.2.10:41000", testAbuseMailReportBody(t, headers)).status)
		}
		if statuses[0] != http.StatusOK || statuses[1] != http.StatusTooManyRequests {
			t.Fatalf("the third and fourth reports of one address answered %v", statuses)
		}
	})
}
