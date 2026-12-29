package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// An upload is stored under its feedback's id alone: nothing in the bucket
// names a network, and the feedback's row still links the upload to the
// network it came from (owner, 2026-12-08: "By feedback id only").
func TestLogFileUploadKeyNamesNoNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newFakeMinio(t)
		pop := server.Vault.PushSimpleResource("minio.yml", []byte(fakeMinioYml(fake, "feedback-logs")))
		defer pop()

		networkId := server.NewId()
		clientId := server.NewId()
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
		})
		feedbackId := testFeedback(t, userSession)

		result, err := UploadLogFile(userSession, testBody(t), UploadLogFileArgs{
			FeedbackId: &feedbackId,
			NetworkId:  userSession.ByJwt.NetworkId,
			UserId:     userSession.ByJwt.UserId,
			ClientId:   userSession.ByJwt.ClientId,
			Now:        server.NowUtc(),
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error, nil)

		writes := fake.Writes()
		connect.AssertEqual(t, len(writes), 1)
		connect.AssertEqual(t, writes[0].path, "/feedback-logs/logs/feedback_"+feedbackId.String()+".zip")
		if strings.Contains(writes[0].path, networkId.String()) || strings.Contains(writes[0].path, "network_") {
			t.Fatalf("the stored key %q names the network", writes[0].path)
		}

		// support finds the network from the feedback
		feedback, err := model.GetFeedbackById(&feedbackId, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, feedback.NetworkId, networkId)
	})
}
