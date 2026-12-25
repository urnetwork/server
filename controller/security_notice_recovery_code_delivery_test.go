//go:build sidecar_pending

package controller

// The recovery code notice's delivery, on Postgres with MG0, MG1 and MG6 and the sender's fake: it goes out once, at
// once, and names the Team and not the Owner's own network.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func TestSecurityRecoveryCodeNoticeIsDeliveredOnceAndNamesTheTeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		ownNetworkId, ownerUserId := server.NewId(), server.NewId()
		ownNetworkName, teamName := securityNoticeTestNetworkName("recovery-owner"), securityNoticeTestNetworkName("recovery-team")
		address, _ := model.NormalUserAuth(model.Testing_CreateNetwork(ctx, ownNetworkId, ownNetworkName, ownerUserId))
		personal := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: ownNetworkId, UserId: ownerUserId, NetworkName: ownNetworkName})
		created, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: teamName}, personal)
		if err != nil || created.Error != nil || created.NetworkId == nil {
			t.Fatalf("team-create: %v %+v", err, created)
		}
		templateJson, err := json.Marshal(&model.SecurityRecoveryCodeNotice{ActivateTime: time.Date(2026, 12, 28, 12, 30, 0, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
		// as the log's effects owe it, twice
		for range 2 {
			server.Tx(ctx, func(tx server.PgTx) {
				model.AddAccountMessageInTx(ctx, tx, &model.AccountMessageArgs{
					Key: "synthetic recovery", NetworkId: created.NetworkId, UserAuth: address,
					TemplateName: model.SecurityRecoveryCodeTemplateName, TemplateJson: string(templateJson),
				})
			})
		}
		sends := deliverSecurityNoticesOf(t, ctx, model.SecurityRecoveryCodeTemplateName)
		if len(sends) != 1 || sends[0].userAuth != address {
			t.Fatalf("delivered %+v, want one to the Owner", sends)
		}
		subject, bodyHtml, bodyText, err := RenderEmailTemplate(sends[0].template)
		if err != nil {
			t.Fatal(err)
		}
		if want := "Somebody used your recovery code to get into the Team " + teamName; subject != want {
			t.Fatalf("subject = %q, want %q", subject, want)
		}
		for part, body := range map[string]string{"html": bodyHtml, "text": bodyText} {
			if !strings.Contains(body, "the Team "+teamName+". The new device gets in on December 28, 2026, 12:30 UTC.") || strings.Contains(body, ownNetworkName) {
				t.Fatalf("the %s part:\n%s", part, body)
			}
		}
		if again := deliverSecurityNoticesOf(t, ctx, model.SecurityRecoveryCodeTemplateName); len(again) != 0 {
			t.Fatalf("delivered again: %+v", again)
		}
	})
}
