package handlers

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// §15.15's mail routes on api (MAIL-M7-22; R-MAIL-11, D-MAIL-1; QD-478): POST
// /mail/enable, GET /mail/status and POST /mail/burned, Client class on §7.4's strict_exp
// allowlist (api/route_authz.go), and POST /mail/disable and POST
// /mail/enable-again, Network class, since turning mail off for everybody, and on
// again after that, is a person's act (owner decisions 1166, 1257). All are dark, 503 with Retry-After before
// the body is read or the caller authenticated, while the binary does not link
// MG2, MG5 and MG7 or the process serves no dns root, as a closed gate is.
// Turning mail on also asks sidecar.yml's mxedge gate to admit the network
// and take writes; a status is read whatever the gate says, so a receiver
// still learns that mail is off.

// Whether the mail routes are open in this process.
func mailRoutesOpen() bool {
	return server.SidecarMg2Linked() && server.SidecarMg5Linked() && server.SidecarMg7Linked() && model.DnsUserRoot() != ""
}

// POST /mail/enable's answer.
type MailEnableResult struct {
	// When mail was turned on for the network, in Unix milliseconds: §14.7's
	// 24 h send gate counts from it. Enabling again answers the same, until
	// mail is turned off.
	EnabledTime int64 `json:"enabled_time"`
}

// POST /mail/enable: an empty body. Turns mail on for the bearer's network:
// its mail_network row and §12's mail records, the wildcard MX included, in
// one transaction, then its {mxr_} routes (model.EnableMail). network_verified
// is not asked of mail itself. Idempotent. Refused with 403 and the code
// mail_turned_off while an Owner's or Admin's off stands: only their own POST
// /mail/enable-again turns mail on then (owner decision 1257).
//
// Its MTA-STS step (§15.5, §13.9; owner decision 96; MAIL-M8-08): the same
// transaction turns on the network's MTA-STS publish, whose two halves are the
// mail_network row, which §13.9's ValidateListen asks before any receiver
// registers tls/443/mta-sts, and §12.7's _mta-sts, whose id is that of the
// text each certified receiver's sidecar.MailMtaStsHandler serves. Only a
// verified network's receivers are admitted to serve it: ValidateListen asks
// network_verified at each registration. Whether _mta-sts should wait for
// network_verified and for every receiver's §13 certificate is
// questions/mail-m8-05-mta-sts-record-gate.md's: until answered it stands with
// mail on, as DNS-M8-01 writes it, and a sender that can fetch no policy
// delivers as if none were published (RFC 8461 §3.3).
func MailEnable(w http.ResponseWriter, r *http.Request) {
	if !mailRoutesOpen() {
		server.WriteGateClosed(w, 0)
		return
	}
	impl := func(clientSession *session.ClientSession) (*MailEnableResult, error) {
		networkId := clientSession.ByJwt.NetworkId
		if err := mailOpenTo(networkId); err != nil {
			return nil, err
		}
		mailNetwork, err := model.EnableMail(clientSession.Ctx, networkId, model.DnsUserRoot())
		switch {
		case err == nil:
			return &MailEnableResult{EnabledTime: mailNetwork.CreateTime.UnixMilli()}, nil
		case errors.Is(err, dnsservice.ErrDnsRestoring), errors.Is(err, model.ErrMailUnlinked), errors.Is(err, model.ErrDnsUnlinked), model.IsDnsZoneWaiting(err):
			return nil, router.PrivateCause(http.StatusServiceUnavailable, "Mail cannot be turned on right now.", err)
		case errors.Is(err, model.ErrDnsZoneSuspended):
			return nil, router.PrivateCause(http.StatusForbidden, "The network's zone is suspended.", err)
		}
		return nil, err
	}
	router.WrapRequireClient(router.PrivateErrors(impl), w, r)
}

// nil where the mxedge gate lets the network's mail be turned on.
func mailOpenTo(networkId server.Id) error {
	if gate := server.CurrentSidecarConfig().Service(sidecar.ServiceGateMxedge); !gate.Admits(networkId) || !gate.Writes() {
		return fmt.Errorf("%d %s", http.StatusServiceUnavailable, "Mail is not open to this network.")
	}
	return nil
}

// POST /mail/enable-again: an empty body, POST /mail/enable's answer. Turns mail on for the whole network once an Owner
// or Admin turned it off (model.EnableMailAgain; owner decision 1257): the network's devices can't take that back, so
// it is the same person's act as POST /mail/disable, by their own sign-in or the one-command admin token they approved.
// Idempotent, and it turns mail on where nobody turned it off too.
func MailEnableAgain(w http.ResponseWriter, r *http.Request) {
	if !mailRoutesOpen() {
		server.WriteGateClosed(w, 0)
		return
	}
	impl := func(clientSession *session.ClientSession) (*MailEnableResult, error) {
		if err := mailOpenTo(clientSession.ByJwt.NetworkId); err != nil {
			return nil, err
		}
		mailNetwork, err := model.EnableMailAgain(clientSession, model.DnsUserRoot())
		if err != nil {
			return nil, mailAdminError(err, "on")
		}
		return &MailEnableResult{EnabledTime: mailNetwork.CreateTime.UnixMilli()}, nil
	}
	router.WrapRequireAuth(router.PrivateErrors(impl), w, r)
}

// How the two acts of an Owner or Admin answer the model's refusals; word is on or off.
func mailAdminError(err error, word string) error {
	switch {
	case errors.Is(err, model.ErrMailAdminRefused):
		return router.PrivateCause(http.StatusForbidden, fmt.Sprintf("Only the network's owner or an admin turns its mail %s.", word), err)
	case errors.Is(err, model.ErrAdminTokenUseNoResult):
		return router.PrivateCause(http.StatusConflict, "This command is still running.", err)
	case errors.Is(err, dnsservice.ErrDnsRestoring), errors.Is(err, model.ErrMailUnlinked), errors.Is(err, model.ErrDnsUnlinked), model.IsDnsZoneWaiting(err):
		return router.PrivateCause(http.StatusServiceUnavailable, fmt.Sprintf("Mail cannot be turned %s right now.", word), err)
	case errors.Is(err, model.ErrDnsZoneSuspended):
		return router.PrivateCause(http.StatusForbidden, "The network's zone is suspended.", err)
	}
	return err
}

// POST /mail/disable's answer.
type MailDisableResult struct {
	// Whether this call turned mail off; false when it was off already.
	Disabled bool `json:"disabled"`
}

// POST /mail/disable: an empty body. Turns mail off for the whole network (model.DisableMail; owner decision 1166): mail
// to its addresses is refused from then on, and its addresses and stored mail stay for POST /mail/enable-again. A
// person's act alone: the owner's of a personal network, an Owner's or an Admin's of a Team, by their own sign-in or
// the one-command admin token they approved, never an API key's, a connected app's, a device's or an agent's.
// Idempotent. The mxedge gate isn't asked: a network closed there can still turn its mail off.
func MailDisable(w http.ResponseWriter, r *http.Request) {
	if !mailRoutesOpen() {
		server.WriteGateClosed(w, 0)
		return
	}
	impl := func(clientSession *session.ClientSession) (*MailDisableResult, error) {
		disabled, err := model.DisableMail(clientSession, model.DnsUserRoot())
		if err != nil {
			return nil, mailAdminError(err, "off")
		}
		return &MailDisableResult{Disabled: disabled}, nil
	}
	router.WrapRequireAuth(router.PrivateErrors(impl), w, r)
}

// POST /mail/burned: a device's sidecar.MailBurnedArgs; answers sidecar.MailBurnedResult. Has DNS refuse mail at the
// labels of deleted Burner addresses for good (model.PublishMailBurned; §15.9), so mail to them bounces with every device
// of the network off, or take it again at those the statement says are not deleted. Idempotent. The mxedge gate isn't
// asked: an address is deleted whatever it says.
func MailBurned(w http.ResponseWriter, r *http.Request) {
	if !mailRoutesOpen() {
		server.WriteGateClosed(w, 0)
		return
	}
	impl := func(args sidecar.MailBurnedArgs, clientSession *session.ClientSession) (*sidecar.MailBurnedResult, error) {
		ctx := clientSession.Ctx
		networkId := clientSession.ByJwt.NetworkId
		sidecarId, ok := smtpClientSidecar(ctx, networkId, *clientSession.ByJwt.ClientId)
		if !ok {
			return nil, &model.MailBurnedError{Status: http.StatusForbidden, Code: model.MailBurnedCodeNoSidecar, Message: "The caller is no sidecar of the network."}
		}
		// api installs its §8 checks as one gate (model.SmtpApiGateOf); one without this check leaves the route unavailable
		gate, _ := model.CurrentSmtpApiGate().(model.MailBurnedGate)
		caller := &model.MailBurnedCaller{NetworkId: networkId, SidecarId: sidecarId, ClientId: *clientSession.ByJwt.ClientId}
		result, err := model.PublishMailBurned(ctx, caller, args.Statement, gate, model.DnsUserRoot(), server.NowUtc(), model.DefaultMailBurnedSettings())
		switch {
		case err == nil:
			return result, nil
		case errors.Is(err, model.ErrMailBurnedUnavailable), errors.Is(err, dnsservice.ErrDnsRestoring), errors.Is(err, model.ErrDnsUnlinked), model.IsDnsZoneWaiting(err):
			return nil, router.PrivateCause(http.StatusServiceUnavailable, "The address cannot be refused in DNS right now.", err)
		case errors.Is(err, model.ErrDnsHostSuspended):
			// a suspended name takes no mail, and is asked for again once the suspension is over
			return nil, router.PrivateCause(http.StatusForbidden, "The address's name is suspended.", err)
		}
		return nil, err
	}
	router.WrapWithInputRequireClient(router.PrivateErrorsWithInput(impl), w, r)
}

// GET /mail/status for the bearer's network (model.MailStatus). The current bound receiver gets its own direct MX
// addresses, including any whose first probe is pending. Each receiver gets the network's verified domains for
// signed recipient lookup. A receiver reads the status at most
// every 30 s for RCPT's 452 4.2.2. A sending sidecar reads strict_domains, the
// network's verified custom domains in strict mode (QD-1129), at each send of
// a custom domain's mail: the set smtpedge's gate derives envelope_domain from,
// read from the same verified-domain and strict-MX rows, so
// the sidecar's MAIL FROM, bounces+<token>@b.<domain> for a strict domain and
// b.<net>.<root> for any other, is where the edge holds Z4 to. A domain is
// strict while the network maps an active strict-mode MX host at or under it
// (POST /network/dns/custom-host-add naming the network's mail host): mapping
// it moves the envelope whether or not mail.strict is signed yet, and
// removing it moves the envelope back.
func GetMailStatus(w http.ResponseWriter, r *http.Request) {
	if !mailRoutesOpen() {
		server.WriteGateClosed(w, 0)
		return
	}
	impl := func(clientSession *session.ClientSession) (*model.MailStatus, error) {
		networkId := clientSession.ByJwt.NetworkId
		receiverId, _ := smtpClientSidecar(clientSession.Ctx, networkId, *clientSession.ByJwt.ClientId)
		return model.GetMailReceiverStatus(clientSession.Ctx, networkId, receiverId, model.DefaultSmtpCustomDomainSettings())
	}
	router.WrapRequireClient(router.PrivateErrors(impl), w, r)
}
