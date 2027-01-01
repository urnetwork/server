package controller

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A network's Embed request notifies support@ur.io once through the account
// message outbox: the delivery sends it with the subject "Embed request:
// <network name> (<account email>)", and neither a later run nor an edit of
// the pending request sends it again.
func TestEmbedRequestNotificationIsSentOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		userAuth := model.Testing_CreateNetwork(ctx, networkId, "embed-request-notice", userId)
		signin := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "embed-request-notice", false, false))
		args := &model.NetworkEmbedRequestArgs{
			AppName:              "Synthetic App",
			Website:              "https://app.synthetic.example",
			UseCase:              "Private browsing for the app's users.",
			ExpectedMonthlyUsers: 40_000,
			ExpectedMonthlyBytes: 2_000_000_000_000,
			CountryCode:          "de",
			ContactEmail:         "owner@app.synthetic.example",
		}
		if result, err := model.RequestNetworkEmbed(args, signin); err != nil || result.Error != nil {
			t.Fatal("request", result, err)
		}
		sender := newOutboxTestSender()
		deliverAccountMessagesAt(ctx, sender, server.NowUtc())
		sent := sender.sent()
		if len(sent) != 1 || sent[0].userAuth != model.EmbedRequestNotifyAddress {
			t.Fatalf("sends: %+v", sent)
		}
		template, ok := sent[0].template.(*EmbedRequestTemplate)
		if !ok {
			t.Fatalf("sent %T", sent[0].template)
		}
		subject, bodyHtml, bodyText, err := RenderEmailTemplate(template)
		if err != nil {
			t.Fatal(err)
		}
		if subject != "Embed request: embed-request-notice ("+userAuth+")" {
			t.Fatalf("subject %q", subject)
		}
		for _, want := range []string{"Synthetic App", "https://app.synthetic.example", "40000", "2 TB (2000000000000 bytes)", "Germany (DE)", "owner@app.synthetic.example", networkId.String()} {
			if !strings.Contains(bodyText, want) || !strings.Contains(bodyHtml, want) {
				t.Errorf("the notification lacks %q", want)
			}
		}

		args.AppName = "Synthetic App 2"
		if result, err := model.RequestNetworkEmbed(args, signin); err != nil || result.Error != nil {
			t.Fatal("edit", result, err)
		}
		deliverAccountMessagesAt(ctx, sender, server.NowUtc())
		if sent := sender.sent(); len(sent) != 1 {
			t.Fatalf("an edit sent again: %+v", sent)
		}
	})
}
