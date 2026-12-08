package model

// GET /network/team-settings in a binary that does not link MG6: 503 for any
// caller, before anything is read.

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

func TestGetNetworkTeamSettingsWithoutTeams(t *testing.T) {
	if server.SidecarMg6Linked() {
		t.Skip("this binary links MG6; network_team_settings_model_test.go reads its tables")
	}
	tierRead := false
	tierOf := func(ctx context.Context, networkId server.Id) NetworkTier {
		tierRead = true
		return NetworkTierTeam
	}
	clientSession := &session.ClientSession{Ctx: t.Context(), ByJwt: &session.ByJwt{NetworkId: server.NewId(), UserId: server.NewId()}}
	result, err := Testing_GetNetworkTeamSettings(clientSession, nil, nil, tierOf, nil)
	if result != nil || err == nil || err.Error() != fmt.Sprintf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage) {
		t.Fatalf("answered %+v, %v, want 503", result, err)
	}
	if tierRead {
		t.Fatal("the tier was read without MG6")
	}
}
