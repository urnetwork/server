//go:build !sidecar_pending

// Exercise mail record endpoints on a build without the pending DNS schema.
package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Each route must refuse the request before relying on any unlinked table.
func TestMailDnsRoutesRefuseBeforeMigration(t *testing.T) {
	for _, route := range []struct {
		method  string
		path    string
		handler http.HandlerFunc
	}{
		{http.MethodGet, "/mail/records", GetMailRecords},
		{http.MethodPost, "/mail/records/check", CheckMailRecords},
		{http.MethodPost, "/mail/records/repair", RepairMailRecords},
		{http.MethodPost, "/network/dns/connect", ConnectMailDns},
		{http.MethodPost, "/network/dns/dmarc-manage", ManageMailDmarc},
	} {
		w := httptest.NewRecorder()
		route.handler(w, httptest.NewRequest(route.method, route.path, nil))
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s response %d %v", route.path, w.Code, w.Header())
		}
	}
}
