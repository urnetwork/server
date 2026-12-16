package controller

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A zip of entries, as the sdk uploads one.
func testingLogZip(t testing.TB, entryNameContents map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	zipWriter := zip.NewWriter(&buffer)
	for name, content := range entryNameContents {
		w, err := zipWriter.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// "Send feedback with logs" from an app released before the sdk masked its
// uploads: the zip's glog files hold ids, an email, a wallet, addresses, and
// the owner's host and account, as written. The server keeps only a scrubbed
// copy: no identifier, address, host or account is stored, every identifier
// is the token the services' own logs give it, and the lines keep their
// structure (owner 2026-12-08: "Make no logs true - logs should not include
// unhashed ids").
func TestLogFileUploadStoresAScrubbedCopy(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newFakeMinio(t)
		pop := server.Vault.PushSimpleResource("minio.yml", []byte(fakeMinioYml(fake, "feedback-logs")))
		defer pop()
		logIdKey := []byte("synthetic-log-id-key-for-tests-only-0123456789")
		popLog := server.Vault.PushSimpleResource("log.yml", []byte("id_hash_key: "+base64.StdEncoding.EncodeToString(logIdKey)+"\n"))
		defer popLog()

		networkId := server.NewId()
		clientId := server.NewId()
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
		})
		feedbackId := testFeedback(t, userSession)

		contractId := connect.NewId()
		email := "synthetic.owner@example.com"
		wallet := strings.Repeat("Syn7hetic", 5)[:44]
		host := "Synthetic-Owners-Laptop"
		account := "synthetic_owner"
		glogName := "urnetwork." + host + "." + account + ".log.INFO.20261208-120000.101"
		content := "Log file created at: 2026/12/08 12:00:00\n" +
			"Running on machine: " + host + "\n" +
			"Previous log: /Users/" + account + "/Library/Logs/urnetwork." + host + "." + account + ".log.INFO.20261208-110000.100\n" +
			"I1208 12:00:00.000000 1 device.go:10] [device]client " + clientId.String() + " network " + networkId.String() + " up\n" +
			"I1208 12:00:00.000000 1 contract.go:10] [contract]" + contractId.String() + " opened\n" +
			"I1208 12:00:00.000000 1 api.go:10] [api]signed in as " + email + "\n" +
			"I1208 12:00:00.000000 1 wallet.go:10] [wvc]error validating address " + wallet + " on SOL\n" +
			"I1208 12:00:00.000000 1 net.go:10] [net]dial 203.0.113.5:443\n"
		body := testingLogZip(t, map[string]string{"app/" + glogName: content})

		uploadArgs := UploadLogFileArgs{
			FeedbackId:  &feedbackId,
			ContentType: "application/zip",
			NetworkId:   userSession.ByJwt.NetworkId,
			UserId:      userSession.ByJwt.UserId,
			ClientId:    userSession.ByJwt.ClientId,
			Now:         server.NowUtc(),
		}
		before := server.NowUtc()
		result, err := UploadLogFile(userSession, io.NopCloser(bytes.NewReader(body)), uploadArgs)
		after := server.NowUtc()
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error, nil)

		writes := fake.Writes()
		connect.AssertEqual(t, len(writes), 1)
		stored := writes[0].body
		for _, raw := range []string{networkId.String(), clientId.String(), contractId.String(), email, wallet, host, account, "203.0.113.5"} {
			if bytes.Contains(stored, []byte(raw)) {
				t.Errorf("the stored log holds %q", raw)
			}
		}

		reader, err := zip.NewReader(bytes.NewReader(stored), int64(len(stored)))
		if err != nil {
			t.Fatalf("the stored log is not a zip: %v", err)
		}
		connect.AssertEqual(t, len(reader.File), 1)
		connect.AssertEqual(t, reader.File[0].Name, "app/urnetwork.host.user.log.INFO.20261208-120000.101")
		entry, err := reader.File[0].Open()
		if err != nil {
			t.Fatal(err)
		}
		storedContent, err := io.ReadAll(entry)
		entry.Close()
		if err != nil {
			t.Fatal(err)
		}

		// each identifier is the token the services' logs give it under the
		// deployment's key
		hasher := connect.NewLogIdHasher(&connect.LogIdHashSettings{Key: logIdKey, RotationPeriod: 7 * 24 * time.Hour})
		tokenIn := func(kind connect.LogIdKind, value []byte) bool {
			for _, at := range []time.Time{before, after} {
				if bytes.Contains(storedContent, hasher.Token(kind, value, at)) {
					return true
				}
			}
			return false
		}
		if !tokenIn(connect.LogIdKindId, clientId[:]) || !tokenIn(connect.LogIdKindId, networkId[:]) || !tokenIn(connect.LogIdKindId, contractId[:]) || !tokenIn(connect.LogIdKindEmail, []byte(email)) || !tokenIn(connect.LogIdKindWallet, []byte(wallet)) {
			t.Errorf("the stored log lacks an identifier's token: %q", storedContent)
		}
		for _, want := range []string{
			"Log file created at: 2026/12/08 12:00:00\n",
			"Running on machine: <host>\n",
			"Previous log: urnetwork.host.user.log.INFO.20261208-110000.100\n",
			"] [device]client ",
			"] [net]dial [scrubbed]:443\n",
		} {
			if !strings.Contains(string(storedContent), want) {
				t.Errorf("the stored log lacks %q: %q", want, storedContent)
			}
		}

		// the metadata keeps the size received
		uploads := model.GetFeedbackLogUploads(ctx, networkId)
		connect.AssertEqual(t, len(uploads), 1)
		connect.AssertEqual(t, uploads[0].ByteCount, int64(len(body)))
		connect.AssertEqual(t, uploads[0].Complete, true)
	})
}
