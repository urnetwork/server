package handlers

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
)

// The wallet consent history routes (POST /sn/wallet/<route>/history), as the
// request metric names them.
const (
	snWalletHistoryConsent          = "consent"
	snWalletHistoryNetworkConsent   = "network-consent"
	snWalletHistoryHotkeyConsent    = "hotkey-consent"
	snWalletHistoryHotkeyDelegation = "hotkey-delegation"
)

// The readers of a wallet consent history request, as the request metric
// names them.
const (
	snWalletHistoryReaderOperator  = "operator"
	snWalletHistoryReaderValidator = "validator"
	snWalletHistoryReaderNone      = "none"
	snWalletHistoryReaderUnchecked = "unchecked"
)

var snWalletHistoryRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "sn",
	Name:      "wallet_history_requests_total",
	Help:      "Requests to the wallet consent history routes (POST /sn/wallet/<route>/history), by route and reader: operator (the operator secret of the monitor) and validator (an admitted validator's bearer and class token) are served; none is refused 401, and unchecked (a bearer that could not be checked while a dependency is down) 503",
}, []string{"route", "reader"})

func init() {
	prometheus.MustRegister(snWalletHistoryRequests)
	// every series from the start, so a refusal is an increase from zero
	for _, route := range []string{snWalletHistoryConsent, snWalletHistoryNetworkConsent, snWalletHistoryHotkeyConsent, snWalletHistoryHotkeyDelegation} {
		for _, reader := range []string{snWalletHistoryReaderOperator, snWalletHistoryReaderValidator, snWalletHistoryReaderNone, snWalletHistoryReaderUnchecked} {
			snWalletHistoryRequests.WithLabelValues(route, reader)
		}
	}
}

// Who reads the wallet consent histories. A consent names its account's user
// and network, the client for a client consent, and the payout wallet, and a
// history answer is the whole chain from its first generation, so the four
// history routes are not public (owner decision 53, 2026-12-12: "Sign-in like
// Q1 now"). They answer the readers of the verification evidence indexes
// (verifyEvidenceReaderOf): the operator's monitor with the operator secret,
// and an admitted validator with its bearer and class token. Everyone else is
// answered 401, and a bearer that cannot be checked now 503. No answer may be
// kept by a cache. Reports whether the route may answer the request.
func admitSnWalletHistoryReader(route string, w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "private, no-store")
	reader, err := verifyEvidenceReaderOf(r)
	snWalletHistoryRequests.WithLabelValues(route, snWalletHistoryReaderLabel(reader, err)).Inc()
	return !refuseVerifyEvidenceReader(w, reader, err)
}

// The request metric's name of a reader.
func snWalletHistoryReaderLabel(reader verifyEvidenceReader, err error) string {
	switch {
	case err != nil:
		return snWalletHistoryReaderUnchecked
	case reader == verifyEvidenceReaderOperator:
		return snWalletHistoryReaderOperator
	case reader == verifyEvidenceReaderValidator:
		return snWalletHistoryReaderValidator
	}
	return snWalletHistoryReaderNone
}
