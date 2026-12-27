//go:build js && wasm && sidecar_page

// Takes the place of sidecarwasm's roots_js.go in the page a case opens (build.sh): the page trusts the test's own
// authorities, as every other device of a world does by SSL_CERT_FILE, and no public one.

package main

import (
	"crypto/x509"
	"syscall/js"
)

func init() {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(js.Global().Get("sidecarPageTest").Get("roots").String())) {
		panic("the case gave the page no authorities")
	}
	x509.SetFallbackRoots(roots)
}
