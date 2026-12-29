//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"github.com/urnetwork/sdk"
)

// A case's phone is a phone's app in a Linux program: it holds its person's own storage as the phone's build does (DESIGN
// 18.4's storage row, owner decision 816).
func init() {
	sdk.LinkAppStorageEnginesForTest()
}
