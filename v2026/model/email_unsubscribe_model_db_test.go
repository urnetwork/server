package model

// One-click unsubscribe records against the local test database.

import (
	"testing"

	"github.com/urnetwork/server/v2026"
)

// An opt-out is taken back by its address however the address is written,
// and only for its stream: the earnings email switch removes the row the
// one-click link wrote, another address's and another stream's stay, a second
// removal finds none, and the address can opt out again after.
func TestRemoveEmailUnsubscribeTakesBackOnlyItsAddressAndStream(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		const address = "reader.synthetic@example.com"
		const otherAddress = "other.synthetic@example.com"
		const stream = "epoch_earnings"
		const otherStream = "synthetic_stream"
		AddEmailUnsubscribe(ctx, address, stream, now)
		AddEmailUnsubscribe(ctx, address, otherStream, now)
		AddEmailUnsubscribe(ctx, otherAddress, stream, now)

		if !RemoveEmailUnsubscribe(ctx, " Reader.Synthetic@Example.COM", stream) {
			t.Fatal("the address written another way removed nothing")
		}
		if HasEmailUnsubscribe(ctx, address, stream) {
			t.Fatal("the opt-out is still recorded")
		}
		if !HasEmailUnsubscribe(ctx, address, otherStream) {
			t.Fatal("the address's opt-out of another stream was removed")
		}
		if !HasEmailUnsubscribe(ctx, otherAddress, stream) {
			t.Fatal("another address's opt-out was removed")
		}
		if RemoveEmailUnsubscribe(ctx, address, stream) {
			t.Fatal("a second removal found an opt-out")
		}
		if !AddEmailUnsubscribe(ctx, address, stream, now) || !HasEmailUnsubscribe(ctx, address, stream) {
			t.Fatal("the address could not opt out again after the removal")
		}
	})
}
