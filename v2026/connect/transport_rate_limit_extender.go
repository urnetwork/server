// How the connections from known extenders' addresses fare at the rate limit.
//
// An extender carries many people's traffic from one address, so a known one
// is allowed ExtenderLimitFanOut times the ordinary limits, in counters of its
// own (server.ConnectionRateLimitSettings.KnownExtender). Each of its
// admissions is counted in urnetwork_connect_extender_admissions_total, by
// transport and outcome, which names no address, client or extender.
package connect

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// The outcomes of a known extender's admission, as metric label values.
const (
	// within the ordinary limits, or uncounted because the store failed
	connectExtenderAdmitted = "admitted"
	// past the ordinary limits: refused if it were not a known extender's
	connectExtenderAdmittedAbove = "admitted_above_ordinary"
	// past the extenders' own limit of new connections, or of concurrent ones
	connectExtenderRefusedBurst = "refused_burst"
	connectExtenderRefusedTotal = "refused_total"
	// the connection ended before its admission was decided
	connectExtenderEnded = "ended"
)

var connectExtenderAdmissionsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "extender_admissions_total",
		Help:      "New connections from known extenders' addresses at the connect rate limit, by transport and outcome: admitted, admitted_above_ordinary (past what an ordinary network is allowed), refused_burst and refused_total (past the extenders' own limits) and ended (the connection ended first)",
	},
	[]string{"transport", "outcome"},
)

func init() {
	prometheus.MustRegister(connectExtenderAdmissionsCounter)
	for _, transport := range []string{connectTransportH1, connectTransportH3} {
		for _, outcome := range []string{
			connectExtenderAdmitted,
			connectExtenderAdmittedAbove,
			connectExtenderRefusedBurst,
			connectExtenderRefusedTotal,
			connectExtenderEnded,
		} {
			connectExtenderAdmissionsCounter.WithLabelValues(transport, outcome)
		}
	}
}

// Counts the decision of one admission of the transport, with the error Admit
// returned, when it is a known extender's.
func noteConnectExtenderAdmission(transport string, rateLimit *ConnectionRateLimit, admitErr error) {
	if !rateLimit.Extender() {
		return
	}
	outcome := connectExtenderAdmitted
	var limitErr *server.ConnectionRateLimitError
	switch {
	case errors.As(admitErr, &limitErr) && limitErr.Limit == server.ConnectionRateLimitBurst:
		outcome = connectExtenderRefusedBurst
	case limitErr != nil:
		outcome = connectExtenderRefusedTotal
	case admitErr != nil:
		outcome = connectExtenderEnded
	case rateLimit.AboveOrdinaryLimit():
		outcome = connectExtenderAdmittedAbove
	}
	connectExtenderAdmissionsCounter.WithLabelValues(transport, outcome).Inc()
}
