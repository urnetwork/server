// The public device response carries current sidecar ids only where present.
package model

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/urnetwork/server"
)

// Devices on older servers and those with no binding omit the optional
// collection. This preserves pagination order and the existing ids.
func TestNetworkClientSidecarsJson(t *testing.T) {
	first, second := server.NewId(), server.NewId()
	ids := []server.Id{server.NewId(), server.NewId()}
	result := newNetworkClientsResult([]*NetworkClientInfo{
		{NetworkClient: NetworkClient{ClientId: first}},
		{NetworkClient: NetworkClient{ClientId: second}, SidecarIds: ids},
	})
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Clients []struct {
			ClientId   server.Id       `json:"client_id"`
			SidecarIds json.RawMessage `json:"sidecar_ids"`
		} `json:"clients"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Clients) != 2 || response.Clients[0].ClientId != first || response.Clients[0].SidecarIds != nil || response.Clients[1].ClientId != second {
		t.Fatal("unexpected device list shape")
	}
	var got []server.Id
	if err := json.Unmarshal(response.Clients[1].SidecarIds, &got); err != nil || !slices.Equal(ids, got) {
		t.Fatalf("sidecar ids: got %v, want %v: %v", got, ids, err)
	}
}
