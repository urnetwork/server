package controller

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// What the server stores of a report carries nothing of who sent it: not the
// caller's network, user, client or device, not its address, and none of the
// extra fields a request carries; only the allow list.
func TestClientCrashReportsSendStoresNoUserData(t *testing.T) {
	ctx := context.Background()
	store := server.NewLocalBlobStore(t.TempDir(), model.CrashReportKeyPrefix)
	previousStore, previousLimit := loadCrashReportStore, checkCrashReportsRateLimit
	loadCrashReportStore = func() (server.BlobStore, bool) { return store, true }
	checkCrashReportsRateLimit = func(*session.ClientSession) error { return nil }
	defer func() { loadCrashReportStore, checkCrashReportsRateLimit = previousStore, previousLimit }()

	networkId, userId, clientId, deviceId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	byJwt := &session.ByJwt{
		NetworkId:   networkId,
		NetworkName: "janesnetwork",
		UserId:      userId,
		ClientId:    &clientId,
		DeviceId:    &deviceId,
	}
	clientSession := session.NewLocalClientSession(ctx, "198.51.100.23:4433", byJwt)

	// a request as an app sends it, with fields the server does not read
	request := `{"network_id": "` + networkId.String() + `", "user": "jane@example.com", "reports": [{
		"report_id": "0123456789abcdef0123456789abcdef", "platform": "ios", "source": "metrickit", "kind": "crash",
		"day": "2026-12-07", "app_version": "2026.12.8", "device_type": "iPhone14,5", "signal": 11,
		"client_id": "` + clientId.String() + `", "address": "198.51.100.23", "region": "CA",
		"call_stack_per_thread": true,
		"call_stacks": [{"thread_attributed": true, "thread_name": "jane's thread", "frames": [
			{"binary_name": "URnetwork", "binary_uuid": "3983C40F-EE4F-3AC1-B771-E83A79D9521E", "offset": 7733064, "address": 4334493712, "path": "/Users/jane"}
		]}]
	}]}`
	var args ClientCrashReportsSendArgs
	if err := json.Unmarshal([]byte(request), &args); err != nil {
		t.Fatal(err)
	}
	result, err := ClientCrashReportsSend(&args, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	if result.Accepted != 1 {
		t.Fatalf("accepted %d, want 1", result.Accepted)
	}

	objects, err := store.List(ctx, model.CrashReportKeyPrefix+"/")
	if err != nil || len(objects) != 1 {
		t.Fatalf("stored objects %+v %v", objects, err)
	}
	if strings.Contains(objects[0].Key, networkId.String()) || strings.Contains(objects[0].Key, clientId.String()) {
		t.Fatalf("the key names the caller: %s", objects[0].Key)
	}
	reader, err := store.Get(ctx, objects[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := io.ReadAll(reader)
	reader.Close()
	text := string(content)
	for _, private := range []string{
		networkId.String(), userId.String(), clientId.String(), deviceId.String(), "janesnetwork",
		"198.51.100.23", "jane", "example.com", "\"CA\"", "4334493712", "thread_name", "address", "path",
	} {
		if strings.Contains(text, private) {
			t.Errorf("the stored report holds %q: %s", private, text)
		}
	}
	allowed := map[string]bool{
		"stored_day": true, "report": true,
		"report_id": true, "platform": true, "source": true, "kind": true, "day": true,
		"app_version": true, "app_build": true, "os_version": true, "device_type": true,
		"architecture": true, "bundle_id": true, "exception_type": true, "exception_code": true,
		"signal": true, "exception_name": true, "exception_class": true, "termination_reason": true,
		"hang_duration": true, "call_stack_per_thread": true, "call_stacks": true, "truncated": true,
		"thread_attributed": true, "frames": true, "binary_name": true, "binary_uuid": true,
		"offset": true, "sample_count": true, "sub_frames": true,
	}
	var walk func(value any)
	walk = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			for key, child := range v {
				if !allowed[key] {
					t.Errorf("stored a field not in the allow list: %s", key)
				}
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	var value any
	if err := json.Unmarshal(content, &value); err != nil {
		t.Fatal(err)
	}
	walk(value)
	if !strings.Contains(text, "7733064") || !strings.Contains(text, "3983C40F-EE4F-3AC1-B771-E83A79D9521E") {
		t.Errorf("the stored report lost its stack: %s", text)
	}
}

// A request is refused whole when a report is not one, or it sends too many;
// while storage is off the reports are taken and dropped.
func TestClientCrashReportsSendRefusals(t *testing.T) {
	ctx := context.Background()
	previousStore, previousLimit := loadCrashReportStore, checkCrashReportsRateLimit
	defer func() { loadCrashReportStore, checkCrashReportsRateLimit = previousStore, previousLimit }()
	checkCrashReportsRateLimit = func(*session.ClientSession) error { return nil }
	clientSession := session.NewLocalClientSession(ctx, "198.51.100.23:4433", &session.ByJwt{NetworkId: server.NewId()})
	report := func(id string) *model.CrashReport {
		return &model.CrashReport{ReportId: id, Platform: "macos", Source: model.CrashReportSourceMetricKit, Kind: model.CrashReportKindHang, HangDuration: "1 sec"}
	}

	store := server.NewLocalBlobStore(t.TempDir(), model.CrashReportKeyPrefix)
	loadCrashReportStore = func() (server.BlobStore, bool) { return store, true }
	if _, err := ClientCrashReportsSend(&ClientCrashReportsSendArgs{Reports: []*model.CrashReport{report("bad")}}, clientSession); err == nil || !strings.HasPrefix(err.Error(), "400 ") {
		t.Fatalf("a bad report: %v", err)
	}
	many := []*model.CrashReport{}
	for i := 0; i < 11; i += 1 {
		many = append(many, report("0123456789abcdef0123456789abcdef"))
	}
	if _, err := ClientCrashReportsSend(&ClientCrashReportsSendArgs{Reports: many}, clientSession); err == nil || !strings.HasPrefix(err.Error(), "400 ") {
		t.Fatalf("too many reports: %v", err)
	}
	if objects, _ := store.List(ctx, model.CrashReportKeyPrefix+"/"); len(objects) != 0 {
		t.Fatalf("a refused request stored %d reports", len(objects))
	}

	loadCrashReportStore = func() (server.BlobStore, bool) { return nil, false }
	result, err := ClientCrashReportsSend(&ClientCrashReportsSendArgs{Reports: []*model.CrashReport{report("0123456789abcdef0123456789abcdef")}}, clientSession)
	if err != nil || result.Accepted != 1 {
		t.Fatalf("storage off: %+v %v", result, err)
	}
}

// The root cause for the empty reports that reached the store: a call with a
// report of an id, a platform, a source and a kind, and nothing of what
// happened, was answered as accepted and stored. It is refused for good (400:
// the sdk forgets the report), and nothing of the call is stored.
func TestClientCrashReportsSendStoresNoEmptyReport(t *testing.T) {
	ctx := context.Background()
	store := server.NewLocalBlobStore(t.TempDir(), model.CrashReportKeyPrefix)
	previousStore, previousLimit := loadCrashReportStore, checkCrashReportsRateLimit
	loadCrashReportStore = func() (server.BlobStore, bool) { return store, true }
	checkCrashReportsRateLimit = func(*session.ClientSession) error { return nil }
	defer func() { loadCrashReportStore, checkCrashReportsRateLimit = previousStore, previousLimit }()
	clientSession := session.NewLocalClientSession(ctx, "198.51.100.23:4433", &session.ByJwt{NetworkId: server.NewId()})

	const empty = `{"report_id": "0123456789abcdef0123456789abcdef", "platform": "ios", "source": "metrickit", "kind": "crash"}`
	const full = `{"report_id": "00000000000000000000000000000001", "platform": "ios", "source": "metrickit", "kind": "crash", "signal": 11}`
	for _, request := range []string{
		`{"reports": [` + empty + `]}`,
		`{"reports": [` + full + `, ` + empty + `]}`,
	} {
		var args ClientCrashReportsSendArgs
		if err := json.Unmarshal([]byte(request), &args); err != nil {
			t.Fatal(err)
		}
		if result, err := ClientCrashReportsSend(&args, clientSession); err == nil || !strings.HasPrefix(err.Error(), "400 ") {
			t.Errorf("an empty report was not refused: %+v %v", result, err)
		}
		if objects, err := store.List(ctx, model.CrashReportKeyPrefix+"/"); err != nil || len(objects) != 0 {
			t.Errorf("a call with an empty report stored %d reports: %v", len(objects), err)
		}
	}
}
