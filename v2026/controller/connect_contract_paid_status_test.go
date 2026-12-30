// Contracts once carried the payer's priority, for the old idea that paid
// traffic earned the provider more and should be prioritized, which no longer
// holds. No contract the platform issues carries paid status: not the one a
// payer's client opens to its provider, and not the companion the provider
// opens back to carry its return traffic.
package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The StoredContract field number that carried the payer's priority.
const retiredStoredContractPriorityFieldNumber = protowire.Number(6)

// One payer network with one device and a balance, paid when netRevenue is
// positive. The device provides Stream, so its provider can open the
// companion that carries return traffic.
func paidStatusTestPayer(ctx context.Context, t testing.TB, name string, netRevenue model.NanoCents) server.Id {
	t.Helper()
	networkId := server.NewId()
	clientId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
	model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, name+" device", "test")
	model.SetProvide(ctx, clientId, map[model.ProvideMode][]byte{
		model.ProvideModeStream: []byte("synthetic-" + name + "-stream-key"),
	})
	now := server.NowUtc()
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             now.Add(-time.Hour),
		EndTime:               now.Add(24 * time.Hour),
		StartBalanceByteCount: model.Gib,
		BalanceByteCount:      model.Gib,
		NetRevenue:            netRevenue,
	})
	return clientId
}

// Issues one contract through the real creation path and returns its stored
// contract bytes, the copy that travels to the contract's destination.
func paidStatusTestIssue(ctx context.Context, t testing.TB, clientId server.Id, createContract *protocol.CreateContract) []byte {
	t.Helper()
	frames, err := CreateContract(ctx, clientId, createContract, connect.DefaultContractManagerSettings())
	defer returnConnectControlFrames(frames)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 {
		t.Fatalf("reply frames=%d", len(frames))
	}
	message, err := connect.FromFrame(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	result, ok := message.(*protocol.CreateContractResult)
	if !ok || result.Error != nil || result.Contract == nil {
		t.Fatalf("no contract issued: %v", result.GetError())
	}
	return slices.Clone(result.Contract.StoredContractBytes)
}

// The field numbers an encoded message holds, whatever their values: a zero
// priority set explicitly is still paid status.
func paidStatusTestFieldNumbers(t testing.TB, b []byte) []protowire.Number {
	t.Helper()
	numbers := []protowire.Number{}
	for 0 < len(b) {
		number, wireType, n := protowire.ConsumeTag(b)
		if n < 0 {
			t.Fatal(protowire.ParseError(n))
		}
		b = b[n:]
		n = protowire.ConsumeFieldValue(number, wireType, b)
		if n < 0 {
			t.Fatal(protowire.ParseError(n))
		}
		b = b[n:]
		numbers = append(numbers, number)
	}
	slices.Sort(numbers)
	return numbers
}

// A paid and a free payer each open a contract to the same provider, and the
// provider opens the companion back to each. None of the four contracts
// carries the priority field, and a paid and a free payer's contracts of each
// kind carry the same fields.
func TestCreateContractCarriesNoPaidStatus(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		providerNetworkId := server.NewId()
		providerId := server.NewId()
		model.Testing_CreateNetwork(ctx, providerNetworkId, "paid-status-provider", server.NewId())
		model.Testing_CreateDevice(ctx, providerNetworkId, server.NewId(), providerId, "paid status provider device", "test")
		model.SetProvide(ctx, providerId, map[model.ProvideMode][]byte{
			model.ProvideModePublic: []byte("synthetic-paid-status-provider-key"),
		})

		fieldNumbers := map[string][]protowire.Number{}
		for _, payer := range []struct {
			name       string
			netRevenue model.NanoCents
		}{
			{name: "paid", netRevenue: model.UsdToNanoCents(10.00)},
			{name: "free", netRevenue: 0},
		} {
			payerId := paidStatusTestPayer(ctx, t, "paid-status-"+payer.name, payer.netRevenue)
			issued := map[string][]byte{
				// the payer's client to the provider
				"contract": paidStatusTestIssue(ctx, t, payerId, &protocol.CreateContract{
					DestinationId:     providerId.Bytes(),
					TransferByteCount: uint64(MinContractTransferByteCount),
				}),
			}
			// the provider's return traffic, on the origin above
			issued["companion"] = paidStatusTestIssue(ctx, t, providerId, &protocol.CreateContract{
				DestinationId:     payerId.Bytes(),
				TransferByteCount: uint64(MinContractTransferByteCount),
				Companion:         true,
			})
			for kind, storedContractBytes := range issued {
				numbers := paidStatusTestFieldNumbers(t, storedContractBytes)
				// each contract reports on its own, so a leak in any shows
				if slices.Contains(numbers, retiredStoredContractPriorityFieldNumber) {
					t.Errorf("the %s payer's %s carries paid status (field %d)", payer.name, kind, retiredStoredContractPriorityFieldNumber)
				}
				fieldNumbers[kind+" "+payer.name] = numbers
			}
		}
		for _, kind := range []string{"contract", "companion"} {
			if paid, free := fieldNumbers[kind+" paid"], fieldNumbers[kind+" free"]; !slices.Equal(paid, free) {
				t.Errorf("a paid payer's %s carries fields %v and a free payer's %v", kind, paid, free)
			}
		}
	})
}
