//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_rest_test.go -- support, feedback and the end of an account in the server of the journeys
// (alone_world_test.go).
//
//	/feedback         what the feedback form brought here, with how much of the logs
//	/deleted          what is left of an account two days after its deletion
//	/support/entries  what a person's words brought to support, read as our team reads it
//	/support/answer   our team's answer to one
//
// The support service is the one that a release runs, on this server's stores. Whether an app may reach it is the
// release's to say and the signed policy's (aloneSupportPolicy): nothing here opens it.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/pushservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/feedback"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/task"
)

// Where the signed policy says support is: a service of our own domain, as every one that a device's credential is exchanged
// for (server/oauth/exchange.go).
const aloneSupportHost = "feedback.store-five.example"

// The policy's line about support: our own service, and no other company that reads it.
func aloneSupportPolicy() json.RawMessage {
	return json.RawMessage(`{"host":"` + aloneSupportHost + `","subprocessors":[]}`)
}

type aloneRest struct {
	support *feedback.FeedbackService
	files   *aloneSupportFiles
	// our team's own credential
	triage string
}

func newAloneRest(t testing.TB, world *World) *aloneRest {
	t.Helper()
	ctx := world.t3.Context()
	key := make([]byte, sha256.Size)
	rand.Read(key)
	digest := sha256.Sum256(key)
	host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{Postgres: true, ServiceTokens: world.t3.ServiceTokens()})
	push, err := pushservice.NewHintWriter(host.Redis, nil, aloneSupportClients{}, host.Metrics)
	if err != nil {
		t.Fatal(err)
	}
	self := &aloneRest{files: &aloneSupportFiles{files: map[string][]byte{}}, triage: feedback.TriageAuthorizationPrefix + base64.RawURLEncoding.EncodeToString(key)}
	self.support, err = feedback.NewFeedbackService(ctx, nil, &feedback.FeedbackServiceDeps{Authenticator: host.Authenticator,
		TriageDigest: feedback.TriageDigest(hex.EncodeToString(digest[:])), Blobs: self.files, Redis: host.Redis, Push: push})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.support.Close)
	return self
}

// The files that came with messages.
type aloneSupportFiles struct {
	stateLock sync.Mutex
	files     map[string][]byte
}

func (self *aloneSupportFiles) Put(_ context.Context, key string, data []byte, _ string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.files[key] = bytes.Clone(data)
	return nil
}

func (self *aloneSupportFiles) Delete(_ context.Context, key string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.files, key)
	return nil
}

// Where a member's devices hear that support has answered, as the service's block finds them.
type aloneSupportClients struct{}

func (self aloneSupportClients) PushClientIds(ctx context.Context, sidecarIds []connect.Id) (map[connect.Id]connect.Id, error) {
	ids := []server.Id{}
	for _, sidecarId := range sidecarIds {
		ids = append(ids, server.Id(sidecarId))
	}
	clients, err := model.GetSidecarCurrentClients(ctx, ids)
	if err != nil {
		return nil, err
	}
	clientIds := map[connect.Id]connect.Id{}
	for sidecarId, client := range clients {
		clientIds[connect.Id(sidecarId)] = connect.Id(client.ClientId)
	}
	return clientIds, nil
}

// One call of our team's, over the service's own routes.
func (self *aloneRest) team(ctx context.Context, method string, path string, args any, result any) error {
	body, err := json.Marshal(args)
	if err != nil {
		return err
	}
	request := httptest.NewRequestWithContext(ctx, method, "https://"+aloneSupportHost+path, bytes.NewReader(body))
	request.Header.Set("Authorization", self.triage)
	request.Header.Set("Content-Type", "application/json")
	id := make([]byte, 16)
	rand.Read(id)
	request.Header.Set("Idempotency-Key", hex.EncodeToString(id))
	answered := httptest.NewRecorder()
	self.support.Handler().ServeHTTP(answered, request)
	response := answered.Result()
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode/100 != 2 {
		return fmt.Errorf("%s: %s: %s", path, response.Status, answer)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(answer, result)
}

type aloneSupportEntry struct {
	Id      string          `json:"id"`
	Network string          `json:"network"`
	Status  string          `json:"status"`
	Seq     int             `json:"seq"`
	Body    json.RawMessage `json:"body,omitempty"`
	Events  []struct {
		Seq        int             `json:"seq"`
		Type       string          `json:"type"`
		By         string          `json:"by"`
		Body       json.RawMessage `json:"body,omitempty"`
		Attachment string          `json:"attachment,omitempty"`
		ByteCount  int64           `json:"bytes,omitempty"`
	} `json:"events"`
}

func (self *aloneRest) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	encoded := func(value any, err error) (string, error) {
		if err != nil {
			return "", err
		}
		text, err := json.Marshal(value)
		return string(text), err
	}
	of("/feedback", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := server.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		return encoded(aloneFeedback(ctx, networkId))
	})
	of("/deleted", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := server.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		return encoded(aloneDeleted(ctx, networkId))
	})
	of("/support/entries", func(ctx context.Context, value func(name string) string) (string, error) {
		if value("words") == "" {
			return "", errors.New("whose message?")
		}
		page := struct {
			Entries []*aloneSupportEntry `json:"entries"`
		}{}
		entries := []*aloneSupportEntry{}
		for after := "0"; ; after = page.Entries[len(page.Entries)-1].Id {
			page.Entries = nil
			if err := self.team(ctx, http.MethodGet, "/v1/triage/entries?after="+after, nil, &page); err != nil {
				return "", err
			}
			if len(page.Entries) == 0 {
				return encoded(entries, nil)
			}
			for _, found := range page.Entries {
				entry := &aloneSupportEntry{}
				if err := self.team(ctx, http.MethodGet, "/v1/triage/entries/"+url.PathEscape(found.Id), nil, entry); err != nil {
					return "", err
				}
				said := string(entry.Body)
				for _, event := range entry.Events {
					said += string(event.Body)
				}
				if strings.Contains(said, value("words")) {
					entries = append(entries, entry)
				}
			}
		}
	})
	of("/support/answer", func(ctx context.Context, value func(name string) string) (string, error) {
		path := "/v1/triage/entries/" + url.PathEscape(value("id"))
		entry := &aloneSupportEntry{}
		if err := self.team(ctx, http.MethodGet, path, nil, entry); err != nil {
			return "", err
		}
		return "", self.team(ctx, http.MethodPost, path+"/notes", &feedback.TriageWrite{Author: "rota", ExpectedSeq: entry.Seq, Note: value("words")}, nil)
	})
}

type aloneFeedbackRow struct {
	Id    string `json:"id"`
	Text  string `json:"text"`
	Stars int    `json:"stars"`
	// of the logs that came with it, 0 for none
	LogByteCount int64 `json:"log_byte_count"`
}

func aloneFeedback(ctx context.Context, networkId server.Id) (rows []*aloneFeedbackRow, returnErr error) {
	server.HandleError(func() {
		logs := map[string]int64{}
		for _, upload := range model.GetFeedbackLogUploads(ctx, networkId) {
			if upload.Complete {
				logs[upload.FeedbackId.String()] += upload.ByteCount
			}
		}
		server.Db(ctx, func(conn server.PgConn) {
			rows = []*aloneFeedbackRow{}
			result, err := conn.Query(ctx, `SELECT feedback_id, COALESCE(needs_other, ''), star_count FROM account_feedback WHERE network_id = $1`, networkId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var id server.Id
					row := &aloneFeedbackRow{}
					server.Raise(result.Scan(&id, &row.Text, &row.Stars))
					row.Id, row.LogByteCount = id.String(), logs[id.String()]
					rows = append(rows, row)
				}
			})
		})
	}, func(err error) {
		returnErr = err
	})
	return
}

// What is left of an account.
type aloneDeletedAccount struct {
	// the network itself
	Stands bool `json:"stands"`
	// the deletion has asked for the cleanup
	Queued bool `json:"queued"`
	// the rows that name it, its people or devices, by table
	Rows    map[string]int64 `json:"rows"`
	Devices int64            `json:"devices"`
}

// Runs what the deletion queued, as the task worker does over the two days after it, and counts what it has left. The
// server hard deletes a device's rows only a day after the deletion.
func aloneDeleted(ctx context.Context, networkId server.Id) (left *aloneDeletedAccount, returnErr error) {
	server.HandleError(func() {
		left = &aloneDeletedAccount{Rows: map[string]int64{}}
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM network WHERE network_id = $1)`, networkId).Scan(&left.Stands))
		})
		var deleted *model.DeletedNetwork
		for _, queued := range task.GetTasks(ctx, task.ListPendingTasks(ctx)...) {
			args := &controller.RemoveDeletedNetworkDataArgs{}
			if strings.HasSuffix(queued.FunctionName, ".RemoveDeletedNetworkData") && json.Unmarshal([]byte(queued.ArgsJson), args) == nil &&
				args.DeletedNetwork != nil && args.DeletedNetwork.NetworkId == networkId {
				deleted = args.DeletedNetwork
			}
		}
		if left.Queued = deleted != nil; !left.Queued {
			return
		}
		settings, later := controller.DefaultDeletedNetworkCleanupSettings(), server.NowUtc()
		for range 8 {
			if model.RemoveDeletedNetworkData(ctx, deleted, later, settings).Complete {
				break
			}
			later = later.Add(12 * time.Hour)
		}
		data := model.CountDeletedNetworkData(ctx, []server.Id{networkId}, deleted.UserIds, later, settings)
		left.Rows, left.Devices = data.RowCounts, data.ActiveClientCount+data.DueClientCount+data.WaitingClientCount+data.DeviceCount
	}, func(err error) {
		returnErr = err
	})
	return
}

var (
	_ feedback.FeedbackBlobs         = (*aloneSupportFiles)(nil)
	_ pushservice.PushClientResolver = aloneSupportClients{}
)
