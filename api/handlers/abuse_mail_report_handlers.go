package handlers

// POST /abuse/mail-report (DEC-4, MAIL-6; §21.8's Burner's reports; owner decisions 911 and 918, QD-1768, QD-1819): the
// headers of one message URnetwork carried, from the device of the person who reported it as spam. Client class, on
// §7.4's strict_exp allowlist: the caller is an active sidecar's own client, so a stranger files none here.
//
// What the credential shows stays in this file. The controller takes the header block alone, so no row, case, count or
// log line can hold which network, account or device reported; a report counts against its caller's keyed address hash,
// beside POST /abuse/report's own reports and under the same key (§2.8 api-14), never against its credential.
//
// The answer is the same whether or not the headers joined a sending network, so it tells no one which sends the log
// holds. Nothing here logs a byte of the headers, and no refusal echoes one (I-13).

import (
	"bytes"
	"context"
	"fmt"
	"net/http"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// POST /abuse/mail-report's body.
type AbuseMailReportArgs struct {
	// The message's header block through its blank line, as received, base64 in JSON since a signature is over its very
	// bytes. Never its body: bytes past the blank line are refused.
	Headers []byte `json:"headers"`
}

// POST /abuse/mail-report's answer, the same whether or not the headers named a send.
type AbuseMailReportResult struct {
	// always true
	Received bool `json:"received"`
}

// The fixed refusals of a mail report, which say what was wrong and never echo it.
var (
	errAbuseMailReportHeaders = fmt.Errorf("%d The report needs one message's headers, and nothing past them.", http.StatusBadRequest)
	errAbuseMailReportSidecar = fmt.Errorf("%d The caller is no sidecar of the network.", http.StatusForbidden)
)

// The controller's intake over the process's join, ladder and store.
func acceptSmtpEdgeMailReport(ctx context.Context, headerBlock []byte) (*controller.AbuseIntakeResult, error) {
	edge, err := defaultSmtpEdge()
	if err != nil {
		return nil, err
	}
	return controller.AcceptAbuseMailReport(ctx, headerBlock, &controller.AbuseMailReportDeps{
		Join:       edge.join,
		Complaints: edge.store,
		Ladder:     edge.ladder,
	})
}

// POST /abuse/mail-report on api's own routes.
func AbuseMailReport(w http.ResponseWriter, r *http.Request) {
	defaultAbuseHandlers().MailReport(w, r)
}

// Whether headers is one header block and no more: whole through its blank line, within the bound, with nothing after
// it, so a body a device sent by mistake is refused unread rather than taken.
func (self *AbuseHandlers) mailReportHeadersWhole(headers []byte) bool {
	if self.settings.ReportHeaderBlockMaxByteCount < len(headers) {
		return false
	}
	end := bytes.Index(headers, mailReportBlankLine)
	return 0 < end && end+len(mailReportBlankLine) == len(headers)
}

// What ends a header block (RFC 5322).
var mailReportBlankLine = []byte("\r\n\r\n")

// POST /abuse/mail-report: the file header's route.
func (self *AbuseHandlers) MailReport(w http.ResponseWriter, r *http.Request) {
	if !server.SidecarMg5Linked() || !server.SidecarMg9Linked() {
		// no case can be kept or no send read, so every report alike is answered 503 before its body is read
		server.WriteGateClosed(w, 0)
		return
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, self.settings.ReportBodyMaxByteCount)
	}
	impl := func(args AbuseMailReportArgs, clientSession *session.ClientSession) (*AbuseMailReportResult, error) {
		ctx := clientSession.Ctx
		if _, ok := smtpClientSidecar(ctx, clientSession.ByJwt.NetworkId, *clientSession.ByJwt.ClientId); !ok {
			return nil, errAbuseMailReportSidecar
		}
		if err := self.limitReports(ctx, self.reportRateLimitClient(clientSession), 1); err != nil {
			return nil, err
		}
		if !self.mailReportHeadersWhole(args.Headers) {
			return nil, errAbuseMailReportHeaders
		}
		if _, err := self.acceptMailReport(ctx, args.Headers); err != nil {
			// a store that did not answer: the same answer for every report, joined or not
			if glog.V(1) {
				glog.Infof("[abuse]a person's mail report was not taken: %s\n", err)
			}
			return nil, errAbuseReportClosed
		}
		return &AbuseMailReportResult{Received: true}, nil
	}
	router.WrapWithInputRequireClient(router.PrivateErrorsWithInput(impl), w, r)
}
