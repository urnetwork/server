//go:build js && wasm && sidecar_page

// Added to the sidecar in the page a case opens (build.sh). A release carries the policy current at its build, under the
// one key it pins; this build carries the policy its case signed, under the case's key, and pins none where the case gives
// none, as a source build does.

package sidecar

import (
	"syscall/js"
)

// A field of the case's policy: keys, document or signature. Empty without one.
func pageTestPolicy(name string) string {
	test := js.Global().Get("sidecarPageTest")
	if test.IsUndefined() || test.Get("policy").IsUndefined() {
		return ""
	}
	return test.Get("policy").Get(name).String()
}

// The release's copy: the case's.
func pageTestPolicyCopy() (document []byte, signature []byte, err error) {
	if pageTestPolicy("keys") == "" {
		return nil, nil, nil
	}
	return []byte(pageTestPolicy("document")), []byte(pageTestPolicy("signature")), nil
}
