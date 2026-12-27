//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_change_test.go -- the App Store's own page of a person's subscriptions, where they choose another monthly plan
// from the next renewal (DESIGN-COMPUTE 48.6). The card company takes that change from our server and needs no control here.

import "context"

// The person chooses product in their Apple subscriptions, for payment's subscription: it starts at the renewal, and the
// product in force takes a change back.
func (self *aloneMoney) controlChange(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	of("/buy/apple-plan", func(_ context.Context, value func(name string) string) (string, error) {
		return self.happen(false, func() (string, error) {
			return value("payment"), self.stores.AppStore.Downgrade(value("payment"), value("product"))
		})
	})
}
