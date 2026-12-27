package handlers

import (
	"io"
	"net/http"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/router"
)

// The most of a POST body the unsubscribe link reads. A mailbox provider sends
// "List-Unsubscribe=One-Click" (RFC 8058); the link itself carries everything
// the unsubscribe needs, so the body is drained and ignored.
const emailUnsubscribeMaxBodyByteCount = 4096

// EmailUnsubscribe serves the one-click unsubscribe link of an email a
// recipient can stop (controller/email_unsubscribe.go), with no sign-in and no
// cookie. A POST unsubscribes; a GET shows a page whose button makes the POST,
// so a link scanner that opens the link changes nothing. The answer is a small
// page, never a redirect.
func EmailUnsubscribe(w http.ResponseWriter, r *http.Request) {
	pathValues := router.GetPathValues(r)
	token := ""
	if 0 < len(pathValues) {
		token = pathValues[0]
	}
	var response *controller.EmailUnsubscribeResponse
	switch r.Method {
	case http.MethodPost:
		io.Copy(io.Discard, io.LimitReader(r.Body, emailUnsubscribeMaxBodyByteCount))
		response = controller.EmailUnsubscribePost(r.Context(), token)
	default:
		response = controller.EmailUnsubscribeGet(token)
	}
	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("Cache-Control", "no-store")
	header.Set("X-Robots-Tag", "noindex")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(response.StatusCode)
	io.WriteString(w, response.Html)
}
