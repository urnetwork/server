// The cost of a request id's record on the contract create path, which every
// data transfer starts. Measured against the test Redis, so ns/op is mostly
// its round trips: a new id's claim and its record write, and a repeat's
// claim, which reads the record. Allocations are the record's own and the
// Redis client's.
package controller

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Asserts each call's outcome and logs each case's cost. A measurement, which
// -short skips.
func TestContractCreateRequestRecordCost(t *testing.T) {
	if testing.Short() {
		t.Skip("a measurement")
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := withContractCreateRequestSettings(t.Context(), DefaultContractCreateRequestSettings())
		clientId := server.NewId()
		destinationId := server.NewId()
		created := contractCreated{
			contractId:        server.NewId(),
			transferByteCount: model.ByteCount(MinContractTransferByteCount),
			expirationTime:    server.NowUtc().Add(time.Hour),
			provideMode:       model.ProvideModePublic,
		}
		// what CreateContract does with the record of one request: begins it,
		// writes a created contract's record when it claimed, then finishes it
		call := func(request *protocol.CreateContract) (contractCreateClaim, error) {
			record, claim, _, err := beginContractCreateRecord(ctx, clientId, request)
			if err != nil {
				return claim, err
			}
			if claim == contractCreateClaimed {
				record.created(ctx, created)
			}
			record.finish(ctx)
			return claim, nil
		}
		repeated := contractCreateRequestTestCreate(destinationId, server.NewId())
		if claim, err := call(repeated); err != nil || claim != contractCreateClaimed {
			t.Fatalf("the repeated request's first call was %d (%v), want claimed", claim, err)
		}
		withoutId := contractCreateRequestTestCreate(destinationId, server.NewId())
		withoutId.RequestId = nil

		for _, c := range []struct {
			name string
			// the request of one call, built before the timer starts
			request func() *protocol.CreateContract
			want    contractCreateClaim
		}{
			{
				name:    "create",
				request: func() *protocol.CreateContract { return contractCreateRequestTestCreate(destinationId, server.NewId()) },
				want:    contractCreateClaimed,
			},
			{
				name:    "repeat",
				request: func() *protocol.CreateContract { return repeated },
				want:    contractCreateRepeat,
			},
			{
				name:    "no_id",
				request: func() *protocol.CreateContract { return withoutId },
				want:    contractCreateUnrecorded,
			},
		} {
			var failed atomic.Bool
			result := testing.Benchmark(func(b *testing.B) {
				requests := make([]*protocol.CreateContract, b.N)
				for i := range requests {
					requests[i] = c.request()
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					if claim, err := call(requests[i]); err != nil || claim != c.want {
						failed.Store(true)
						return
					}
				}
			})
			if failed.Load() || result.N == 0 {
				t.Fatalf("%s: a call was not answered %d", c.name, c.want)
			}
			t.Logf("%s: %d ns/op %d allocs/op %d B/op over %d calls", c.name, result.NsPerOp(), result.AllocsPerOp(), result.AllocedBytesPerOp(), result.N)
		}
	})
}
