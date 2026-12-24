// Original wallet mapping routes share the real API authentication and bounded
// request decoder. History returns signatures, never inferred authority, and
// only to the operator's monitor and admitted validators.
package handlers

import (
	"net/http"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/router"
)

// Only the authenticated network can request its prospective provider mapping.
func SnWalletMappingChallenge(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.SnWalletMappingChallenge, w, r)
}

// The operator's monitor and admitted validators only
// (admitSnWalletHistoryReader). The caller supplies its independently pinned
// complete original head.
func SnWalletMappingHistory(w http.ResponseWriter, r *http.Request) {
	if !admitSnWalletHistoryReader(snWalletHistoryConsent, w, r) {
		return
	}
	router.WrapWithInputNoAuth(controller.SnWalletMappingHistory, w, r)
}

// Only the authenticated network owner (a network JWT) can request the
// network's prospective mapping.
func SnNetworkWalletMappingChallenge(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.SnNetworkWalletMappingChallenge, w, r)
}

// The operator's monitor and admitted validators only
// (admitSnWalletHistoryReader). The caller supplies the network chain's
// independently pinned head.
func SnNetworkWalletMappingHistory(w http.ResponseWriter, r *http.Request) {
	if !admitSnWalletHistoryReader(snWalletHistoryNetworkConsent, w, r) {
		return
	}
	router.WrapWithInputNoAuth(controller.SnNetworkWalletMappingHistory, w, r)
}
