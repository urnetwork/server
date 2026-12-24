package proxy

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/urnetwork/server/session"
)

// A signed proxy id whose proxy is gone for good, and the proxy api's answer to
// it, shared by the routes on the api listener that open the proxy's device:
// /device-rpc, /warmup and the flow trace.
//
// A proxy is gone when its configuration was removed (errProxyDeviceNotFound)
// or its client is no longer active (session.ErrClientInactive: the hosted
// session mint found no active client row; session.ErrClientNotFound: no row
// at all). An ErrByJwtInactive alone does not say so: the network's credential
// may have changed, and the next mint passes. A client can be removed without its proxy's configuration, which
// then outlives it, so the caller check first admits the proxy id and only the
// device's construction finds the proxy gone. Nothing reactivates a client, so
// a retry with the same signed proxy id gets the same answer. The manager keeps
// the verdict for ProxyLockCacheTtl (holdCreation), and until then the caller
// check refuses the id, a SOCKS sign-in included, and nothing is built or read
// for it.
//
// The proxy listeners answer a gone proxy as one that never existed: an HTTP
// request at once, with the unknown proxy's refusal, and a SOCKS dial with the
// reason unknown_proxy. An OpenVPN session ends (openvpn_server.go).
//
// The api routes used
// to answer it 503 (device-rpc, flow trace) or 500 (warmup), which a client
// reads as "try again": on 2026-12-08 twenty removed proxies' remotes
// retried /device-rpc about 2.7 times a second each for minutes.
//
// The answer is 401 with the body {"code":"proxy_gone","error":...}:
//   - 401 is a terminal refusal of a framed upgrade, so a native client neither
//     falls back to a second websocket handshake nor retries the negotiation
//     (connect http_upgrade.go), and the sdk's DeviceRemote waits a refused
//     dial out (sdk deviceRpcDialRefused);
//   - the api answers an inactive client's credential the same way, 401
//     (session/session_operation_http.go);
//   - the code tells it apart from a signed proxy id that does not verify,
//     which is answered with a bare 401.

// The code of the gone refusal's body. Part of the wire contract.
const proxyGoneCode = "proxy_gone"

// Whether a device open failed because the proxy is gone for good.
func proxyDeviceGone(err error) bool {
	return errors.Is(err, errProxyDeviceNotFound) ||
		errors.Is(err, session.ErrClientInactive) ||
		errors.Is(err, session.ErrClientNotFound)
}

// Writes the gone refusal. Call it before any upgrade or body write.
func writeProxyGone(w http.ResponseWriter) {
	writeProxyApiRefusal(w, http.StatusUnauthorized, proxyGoneCode, "This proxy no longer exists.")
}

// Writes a refusal of the api listener that carries a code.
func writeProxyApiRefusal(w http.ResponseWriter, statusCode int, code string, message string) {
	body, _ := json.Marshal(struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}{
		Code:  code,
		Error: message,
	})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(statusCode)
	w.Write(body)
}
