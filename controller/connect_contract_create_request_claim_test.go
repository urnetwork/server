// The request id's record keeps the rule of the API's idempotency keys
// (router/idempotency.go) through the Redis claim primitive both use
// (server/redis_claim.go): a created contract is also recorded where nothing
// holds the id, as when its claim ended while it still created. Each test
// forces its ordering with a hook, not a sleep.
package controller

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A creation that outlived its claim (its ClaimTimeout passed while it
// created: here its key is deleted) still records its contract while no other
// request holds the id, as a slow API handler records its answer
// (TestIdempotentSlowHandlerIsRecordedAfterItsClaimEnds): a repeat after it is
// answered with that contract and creates nothing. A record write that needed
// its claim to still hold the id left the id free, and the repeat created a
// second contract.
func TestCreateContractOutlivingItsClaimIsRecorded(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		sourceId, destinationId, secret := committedExpirationTestClients(ctx, t)
		holder := newContractCreateRequestTestHolder()
		defer holder.close()
		requestId := server.NewId()
		request := contractCreateRequestTestCreate(destinationId, requestId)

		holder.sendFirst(ctx, sourceId, request)
		// the claim ends while the first copy creates
		expireContractCreateRequestTestClaim(ctx, t, sourceId, requestId)
		holder.release()
		firstResult := holder.firstAnswer()
		if firstResult.err != nil {
			returnConnectControlFrames(firstResult.frames)
			t.Fatal(firstResult.err)
		}
		createdId := contractCreateRequestTestAnswer(t, firstResult.frames, secret, request)

		frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
		if err != nil {
			returnConnectControlFrames(frames)
			t.Fatal(err)
		}
		if repeatId := contractCreateRequestTestAnswer(t, frames, secret, request); repeatId != createdId {
			t.Fatal("a creation that outlived its claim was not recorded: its repeat created another contract")
		}
		if contractIds := contractCreateRequestTestContracts(ctx, t, sourceId, destinationId); len(contractIds) != 1 {
			t.Fatalf("a creation that outlived its claim and its repeat created %d contracts, want one", len(contractIds))
		}
	})
}
