package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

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

func GetMailRecords(w http.ResponseWriter, r *http.Request) {
	mailRecordsRoute(w, r, false, false)
}

func CheckMailRecords(w http.ResponseWriter, r *http.Request) {
	mailRecordsRoute(w, r, true, false)
}

func RepairMailRecords(w http.ResponseWriter, r *http.Request) {
	mailRecordsRoute(w, r, true, true)
}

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

func mailDnsCanWrite(w http.ResponseWriter) bool {
	gate := server.CurrentSidecarConfig().Service(sidecar.ServiceGateDns)
	if !mailRoutesOpen() || !server.SidecarMailDnsLinked() || !gate.Enabled() || !gate.Writes() {
		server.WriteGateClosed(w, 0)
		return false
	}
	return true
}

// The public template, W11 key pin and provider settings are provisioned
// independently. No account or DNS-host credential belongs to this process.
var configuredMailDnsHost = sync.OnceValue(func() *model.MailDnsConnectHost {
	config, err := server.Config.SimpleResource("mail-dns-connect.yml")
	if err != nil {
		return nil
	}
	data, err := config.BytesE()
	if err != nil {
		return nil
	}
	return model.NewMailDnsConnectHost(model.DnsUserRoot(), data, func() []byte {
		resource, err := server.Vault.SimpleResource("mail-dns-connect-dck1.pem")
		if err != nil {
			return nil
		}
		key, err := resource.BytesE()
		if err != nil {
			return nil
		}
		return key
	})
})

func ConnectMailDns(w http.ResponseWriter, r *http.Request) {
	connectMailDns(w, r, configuredMailDnsHost)
}

// Resolve the approved settings only inside the authenticated route. The
// model confirms current role and ownership before any DNS request.
func connectMailDns(w http.ResponseWriter, r *http.Request, host func() *model.MailDnsConnectHost) {
	if !mailDnsCanWrite(w) {
		return
	}
	impl := func(args *model.MailDnsConnectArgs, clientSession *session.ClientSession) (*model.MailDnsChange, error) {
		change, err := host().Connect(args, clientSession, model.DnsUserRoot())
		return change, mailDnsRouteError(err)
	}
	router.WrapWithInputRequireAuth(impl, w, r)
}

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
