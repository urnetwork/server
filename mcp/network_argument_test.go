package mcp

// The network an agent names is the token's own by its id in either spelling,
// and another network's id is refused in both.

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

func TestNetworkArgumentIsAnIdInEitherSpelling(t *testing.T) {
	own, other := server.NewId(), server.NewId()
	clientSession := &session.ClientSession{Ctx: context.Background(), ByJwt: &session.ByJwt{NetworkId: own}}
	spellings := func(id server.Id) []string {
		return []string{id.String(), strings.ReplaceAll(id.String(), "-", ""), strings.ToUpper(id.String())}
	}
	for _, network := range append(spellings(own), "") {
		if !usageNetworkIsOwn(clientSession, network) {
			t.Errorf("usage refused the token's own network as %q", network)
		}
		if refused := refuseOtherNetwork(clientSession, network); refused != nil {
			t.Errorf("proxy_create refused the token's own network as %q", network)
		}
	}
	for _, network := range spellings(other) {
		if usageNetworkIsOwn(clientSession, network) {
			t.Errorf("usage took another network as %q", network)
		}
	}
}
