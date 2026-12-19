// Serve mail record checks and require the matching write gates for DNS changes.
package handlers

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// Require the mail schema for every read and a writable MX service for an explicit repair.
func mailRecordsRoute(w http.ResponseWriter, r *http.Request, force, repair bool) {
	if !mailRoutesOpen() || !server.SidecarMailDnsLinked() {
		server.WriteGateClosed(w, 0)
		return
	}
	impl := func(clientSession *session.ClientSession) (*model.MailRecords, error) {
		if repair {
			gate := server.CurrentSidecarConfig().Service(sidecar.ServiceGateMxedge)
			if !gate.Admits(clientSession.ByJwt.NetworkId) || !gate.Writes() {
				return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, "Mail changes are unavailable.")
			}
		}
		result, err := model.GetMailRecords(clientSession, r.URL.Query().Get("check") == "1", force, repair)
		return result, mailDnsRouteError(err)
	}
	router.WrapRequireClient(router.PrivateErrors(impl), w, r)
}

// Read the current records, honoring a requested check where the model permits it.
func GetMailRecords(w http.ResponseWriter, r *http.Request) {
	mailRecordsRoute(w, r, false, false)
}

// Ask for a fresh observation without authorizing any repair.
func CheckMailRecords(w http.ResponseWriter, r *http.Request) {
	mailRecordsRoute(w, r, true, false)
}

// Request a fresh check and repair under the calling network's write gate.
func RepairMailRecords(w http.ResponseWriter, r *http.Request) {
	mailRecordsRoute(w, r, true, true)
}

// Expose refusal, pending checks and service failure without leaking internal errors.
func mailDnsRouteError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, model.ErrMailDnsRefused):
		return fmt.Errorf("%d %s", http.StatusForbidden, "This mail domain change is unavailable.")
	case errors.Is(err, model.ErrMailDnsPending):
		return fmt.Errorf("%d %s", http.StatusConflict, "Check the domain first.")
	default:
		return fmt.Errorf("%d %s", http.StatusServiceUnavailable, "Mail records are unavailable.")
	}
}

// Refuse changes while mail routes, the migration or DNS writes are unavailable.
func mailDnsCanWrite(w http.ResponseWriter) bool {
	gate := server.CurrentSidecarConfig().Service(sidecar.ServiceGateDns)
	if !mailRoutesOpen() || !server.SidecarMailDnsLinked() || !gate.Enabled() || !gate.Writes() {
		server.WriteGateClosed(w, 0)
		return false
	}
	return true
}

// Return the records for manual application until an approved provider is configured.
func ConnectMailDns(w http.ResponseWriter, r *http.Request) {
	if !mailDnsCanWrite(w) {
		return
	}
	impl := func(args *model.MailDnsConnectArgs, clientSession *session.ClientSession) (*model.MailDnsChange, error) {
		// Copy-only until K-113 and K-114 provision the public template
		// and its approved provider. No DNS-host credential is accepted.
		var host *model.MailDnsConnectHost
		change, err := host.Connect(args, clientSession, model.DnsUserRoot())
		return change, mailDnsRouteError(err)
	}
	router.WrapWithInputRequireAuth(impl, w, r)
}

// Apply the authenticated caller's choice of DMARC management for one domain.
func ManageMailDmarc(w http.ResponseWriter, r *http.Request) {
	if !mailDnsCanWrite(w) {
		return
	}
	impl := func(args *model.MailDnsManageArgs, clientSession *session.ClientSession) (*model.MailDnsChange, error) {
		change, err := model.ManageMailDmarc(args, clientSession, model.DnsUserRoot())
		return change, mailDnsRouteError(err)
	}
	router.WrapWithInputRequireAuth(impl, w, r)
}
