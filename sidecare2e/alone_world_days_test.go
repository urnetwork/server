//go:build linux && (amd64 || arm64) && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5 && sidecar_alone_days

package sidecare2e

import (
	"time"

	"github.com/urnetwork/sidecar/sidecartest/passeddays"
)

func init() {
	alonePassDays = func(days int) { passeddays.Pass(time.Duration(days) * 24 * time.Hour) }
}
