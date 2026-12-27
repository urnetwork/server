package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// AuthNetworkClient provisions a client, and is where an agent meets the plan's
// limits. For an agent that asks for terms it carries the full x402 round trip:
//
//	POST /network/auth-client  X-UR-X402: 1                              -> 402 + payment terms
//	POST /network/auth-client  X-UR-X402: 1, PAYMENT-SIGNATURE: <signed> -> 200, Team month active, client returned
//
// The 402 carries the x402 v2 terms in its PAYMENT-REQUIRED header and the v1
// terms as its body; a v1 client retries with X-PAYMENT instead. The retry
// carries the signed payment on the SAME request, which is settled before
// the auth runs -- so by the time AuthNetworkClient checks the limit, the network is
// upgraded already and simply succeeds. The terms are a Team month's, never UR Pro's
// (owner 2026-12-18: "agents don't buy UR pro. They buy teams with x402"). Every
// caller that does not ask (the apps, the browser extensions, ur.io), and every
// caller while x402 is off or sells no Team month, gets the normal JSON body with
// `upgrade_required` to prompt on instead (controller.X402QuotesClient), whose
// message is an agent's where the caller is one (controller.AnswerAgentRefusal).
func AuthNetworkClient(w http.ResponseWriter, r *http.Request) {
	// the answer holds a credential and may hold a WireGuard config
	w.Header().Set("Cache-Control", "no-store")
	if !controller.X402SettleInlineUpgrade(w, r) {
		// settlement failed and the response is already written
		return
	}

	router.WrapWithInputRequireAuth(
		controller.AuthNetworkClient,
		w,
		r,
		func(clientSession *session.ClientSession, result *model.AuthNetworkClientResult) bool {
			if controller.WriteX402UpgradeRequired(w, r, result) {
				return true
			}
			controller.AnswerAgentRefusal(r.Header, clientSession, result)
			return false
		},
	)
}

func RemoveNetworkClient(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.RemoveNetworkClient, w, r)
}

func RemoveNetworkClients(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 100<<20) // 100 MB cap (allows ~2M UUIDs worst case)
	router.WrapWithInputRequireAuth(controller.RemoveNetworkClients, w, r)
}

// Legacy clients send no body, null or an empty object. A Team confirmation
// or any supplied target here must never turn into a self-account deletion.
func RemoveNetwork(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(func(clientSession *session.ClientSession) (*controller.NetworkRemoveResult, error) {
		if r.Body != nil {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, router.JsonRequestMaxByteCount()))
			var fields map[string]json.RawMessage
			if err != nil || (len(bytes.TrimSpace(body)) > 0 && (json.Unmarshal(body, &fields) != nil || len(fields) != 0)) {
				return nil, fmt.Errorf("400 Account deletion takes no target.")
			}
		}
		return controller.NetworkRemove(clientSession)
	}, w, r)
}

// A request with `client_id` reads that device alone, and one with `limit` or
// `cursor` a page of the devices; with `order=recent` in the order that people
// read them in, and with `search` and `show` those alone that they look for. One
// with none of them reads the whole list in its legacy shape, for the app
// versions that page nothing. An empty value is absent.
func NetworkClients(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	args := &model.ListNetworkClientsArgs{
		ClientId: query.Get("client_id"),
		Cursor:   query.Get("cursor"),
		Limit:    query.Get("limit"),
		Order:    query.Get("order"),
		Search:   query.Get("search"),
		Show:     query.Get("show"),
	}
	if *args == (model.ListNetworkClientsArgs{}) {
		router.WrapRequireAuth(model.GetNetworkClients, w, r)
		return
	}
	router.WrapRequireAuth(func(clientSession *session.ClientSession) (*model.NetworkClientsResult, error) {
		return model.ListNetworkClients(args, clientSession)
	}, w, r)
}

// NetworkProxies lists the network's hosted proxy devices with their credentials;
// NetworkClients lists only the network's devices.
func NetworkProxies(w http.ResponseWriter, r *http.Request) {
	// a config without a shared secret is listed with its private key
	w.Header().Set("Cache-Control", "no-store")
	router.WrapRequireAuth(model.GetNetworkProxies, w, r)
}

// NetworkProxyWgConfig makes a hosted proxy a new WireGuard config with a shared
// secret and answers with it, the only time it is shown
// (model/network_client_proxy_wg_peer_model.go).
func NetworkProxyWgConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	router.WrapWithInputRequireAuth(controller.CreateProxyWgConfig, w, r)
}

// NetworkProxyOpenVpnProfile makes a hosted proxy a new OpenVPN profile and
// answers with it, the only time it is shown
// (model/network_client_proxy_openvpn_model.go).
func NetworkProxyOpenVpnProfile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	router.WrapWithInputRequireAuth(controller.CreateProxyOpenVpnProfile, w, r)
}

// NetworkProxyOpenVpnProfileRevoke revokes one or every OpenVPN profile of a
// hosted proxy.
func NetworkProxyOpenVpnProfileRevoke(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	router.WrapWithInputRequireAuth(model.RevokeProxyOpenVpnProfiles, w, r)
}

// NetworkProxyRotateExit moves a unique-exit proxy to a new unique exit
// (model/proxy_unique_exit_model.go).
func NetworkProxyRotateExit(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.RotateProxyExit, w, r)
}

// A device's own unique exit, with its client token
// (model/client_unique_exit_model.go).
func NetworkGetClientExit(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(model.GetClientExit, w, r)
}

func NetworkSetClientExit(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.SetClientExit, w, r)
}

func NetworkRotateClientExit(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.RotateClientExit, w, r)
}

func NetworkReleaseClientExit(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.ReleaseClientExit, w, r)
}

func NetworkPeers(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(model.GetNetworkPeersForSession, w, r)
}
