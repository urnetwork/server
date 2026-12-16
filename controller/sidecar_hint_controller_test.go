package controller

// POST /sidecar/hint's form, its 429 and its switch (D-PROTO-24, §6.8's Local stores): a body in any form but 1 to 64
// items of a sidecar, an evs:<repo_id> topic, a canonical decimal version and EVS_HEAD_CHANGED is 400 before anything
// is read, counted or written; an item naming any other field, hint bytes among them, does not decode; the items a
// sidecar marshals are the ones this decodes; a call past the rate answers 429 with Retry-After and its wait in the
// body; a bearer that is no client is refused; and the route stays dark without MG1 or the wake switch. The route on
// real bindings, which need MG1's tables, is sidecar_hint_controller_pending_test.go's.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The status a refusal declares, 0 for none.
func sidecarHintStatus(err error) int {
	if err == nil {
		return 0
	}
	text, _, _ := strings.Cut(err.Error(), " ")
	status, _ := strconv.Atoi(text)
	return status
}

// An item for sidecarId of a repo at version, as a holder's sidecar writes one.
func sidecarHintTestItem(sidecarId server.Id, repoId sidecar.Id, version uint64) *SidecarHintItem {
	return &SidecarHintItem{
		SidecarId: sidecarId,
		Topic:     sidecar.PushTopicEvs(repoId),
		Version:   strconv.FormatUint(version, 10),
		Kind:      sidecar.SidecarHintKindEvsHeadChanged,
	}
}

// Fails the test if the route reads its targets or writes a hint, until the returned restore.
func sidecarHintTestNothingReadOrWritten(t testing.TB) (restore func()) {
	t.Helper()
	targets, write := sidecarHintTargets, sidecarHintWrite
	sidecarHintTargets = func(ctx context.Context, networkId server.Id, sidecarIds []server.Id) (map[server.Id]server.Id, error) {
		t.Errorf("the targets of %d sidecars were read", len(sidecarIds))
		return nil, errors.New("no read in this test")
	}
	sidecarHintWrite = func(ctx context.Context, clientId server.Id, topic string, version uint64) error {
		t.Errorf("a hint at %d was written", version)
		return errors.New("no write in this test")
	}
	return func() {
		sidecarHintTargets, sidecarHintWrite = targets, write
	}
}

func TestSidecarHintTakesItsOneFormAlone(t *testing.T) {
	defer sidecarHintTestNothingReadOrWritten(t)()
	clientId := server.NewId()
	clientSession := session.Testing_CreateClientSession(context.Background(), &session.ByJwt{NetworkId: server.NewId(), UserId: server.NewId(), ClientId: &clientId})
	defer clientSession.Cancel()
	settings := DefaultSidecarHintSettings()
	if settings.ItemMaxCount != 64 || settings.Rate.ItemsPerWindow != 600 {
		t.Fatalf("the defaults: %d items a call, %d a window", settings.ItemMaxCount, settings.Rate.ItemsPerWindow)
	}

	repoId := sidecar.NewId()
	valid := func() *SidecarHintItem {
		return sidecarHintTestItem(server.NewId(), repoId, 9)
	}
	edited := func(edit func(item *SidecarHintItem)) *SidecarHintArgs {
		item := valid()
		edit(item)
		return &SidecarHintArgs{Hints: []*SidecarHintItem{valid(), item}}
	}
	tooMany := &SidecarHintArgs{}
	for range 65 {
		tooMany.Hints = append(tooMany.Hints, valid())
	}
	refused := map[string]*SidecarHintArgs{
		"no body":        nil,
		"no hints":       {},
		"an empty list":  {Hints: []*SidecarHintItem{}},
		"65 hints":       tooMany,
		"a null item":    {Hints: []*SidecarHintItem{valid(), nil}},
		"no sidecar":     edited(func(item *SidecarHintItem) { item.SidecarId = server.Id{} }),
		"no topic":       edited(func(item *SidecarHintItem) { item.Topic = "" }),
		"a core topic":   edited(func(item *SidecarHintItem) { item.Topic = sidecar.PushTopicCore }),
		"a team topic":   edited(func(item *SidecarHintItem) { item.Topic = sidecar.PushTopicTeam }),
		"a mail topic":   edited(func(item *SidecarHintItem) { item.Topic = sidecar.PushTopicMail }),
		"a gkm topic":    edited(func(item *SidecarHintItem) { item.Topic = sidecar.PushTopicGkm }),
		"a gkm group":    edited(func(item *SidecarHintItem) { item.Topic = sidecar.PushTopicGkmGroup(repoId) }),
		"evs and 32 hex": edited(func(item *SidecarHintItem) { item.Topic = "evs:" + sidecar.EvsKeyId(repoId) }),
		"evs upper case": edited(func(item *SidecarHintItem) { item.Topic = "evs:ABCDEF01-2345-6789-ABCD-EF0123456789" }),
		"evs zero repo":  edited(func(item *SidecarHintItem) { item.Topic = sidecar.PushTopicEvs(sidecar.Id{}) }),
		"evs no repo":    edited(func(item *SidecarHintItem) { item.Topic = "evs:" }),
		"evs and a path": edited(func(item *SidecarHintItem) { item.Topic = sidecar.PushTopicEvs(repoId) + "/main" }),
		"version empty":  edited(func(item *SidecarHintItem) { item.Version = "" }),
		"version 0":      edited(func(item *SidecarHintItem) { item.Version = "0" }),
		"version 01":     edited(func(item *SidecarHintItem) { item.Version = "01" }),
		"version +1":     edited(func(item *SidecarHintItem) { item.Version = "+1" }),
		"version -1":     edited(func(item *SidecarHintItem) { item.Version = "-1" }),
		"version 1.0":    edited(func(item *SidecarHintItem) { item.Version = "1.0" }),
		"version 1e3":    edited(func(item *SidecarHintItem) { item.Version = "1e3" }),
		"version spaced": edited(func(item *SidecarHintItem) { item.Version = " 1" }),
		"version hex":    edited(func(item *SidecarHintItem) { item.Version = "0x10" }),
		"version 2^64":   edited(func(item *SidecarHintItem) { item.Version = "18446744073709551616" }),
		"no kind":        edited(func(item *SidecarHintItem) { item.Kind = "" }),
		"another kind":   edited(func(item *SidecarHintItem) { item.Kind = "MAIL_NEW" }),
		// the kind T83 named for the paired mail wake, which the owner dropped on 2026-12-08: that wake is
		// EVS_HEAD_CHANGED on the mailbox's evs topic, the form every valid item here has
		"MAIL_RECEIVED":  edited(func(item *SidecarHintItem) { item.Kind = "MAIL_RECEIVED" }),
		"kind as number": edited(func(item *SidecarHintItem) { item.Kind = "1" }),
		"kind lowercase": edited(func(item *SidecarHintItem) { item.Kind = "evs_head_changed" }),
	}
	for name, args := range refused {
		result, err := SidecarHint(args, clientSession)
		if result != nil || sidecarHintStatus(err) != http.StatusBadRequest {
			t.Errorf("%s: %+v, %v", name, result, err)
		}
	}

	// what passes the form: 64 items, and the largest version
	full := &SidecarHintArgs{}
	for range 64 {
		full.Hints = append(full.Hints, valid())
	}
	full.Hints[63].Version = "18446744073709551615"
	versions, ok := sidecarHintVersions(full, settings)
	if !ok || len(versions) != 64 || versions[0] != 9 || versions[63] != ^uint64(0) {
		t.Fatalf("64 valid items: %v %t", versions, ok)
	}
	// every limit a setting: a route set to 2 items refuses a third
	if _, ok := sidecarHintVersions(&SidecarHintArgs{Hints: full.Hints[:3]}, &SidecarHintSettings{ItemMaxCount: 2}); ok {
		t.Error("3 items passed a limit of 2")
	}
}

// An item names its four fields and no other, so no hint bytes, ref or chain reaches api; and what a sidecar's
// SidecarHint marshals is what the route decodes.
func TestSidecarHintItemDecodesItsFourFieldsAlone(t *testing.T) {
	sidecarId, repoId := sidecar.NewId(), sidecar.NewId()
	body, err := json.Marshal(&sidecar.SidecarHintArgs{Hints: []*sidecar.SidecarHintItem{
		sidecar.NewSidecarHintItem(sidecarId, repoId, 1_800_000_000_000_000_123),
	}})
	if err != nil {
		t.Fatal(err)
	}
	args := &SidecarHintArgs{}
	if err := json.Unmarshal(body, args); err != nil {
		t.Fatalf("a sidecar's body %s: %v", body, err)
	}
	if len(args.Hints) != 1 {
		t.Fatalf("%d items decoded of %s", len(args.Hints), body)
	}
	item := args.Hints[0]
	if item.SidecarId != server.Id(sidecarId) || item.Topic != "evs:"+repoId.String() || item.Version != "1800000000000000123" || item.Kind != "EVS_HEAD_CHANGED" {
		t.Fatalf("decoded %+v of %s", item, body)
	}
	if versions, ok := sidecarHintVersions(args, DefaultSidecarHintSettings()); !ok || versions[0] != 1_800_000_000_000_000_123 {
		t.Fatalf("a sidecar's body does not pass the form: %v %t", versions, ok)
	}

	itemText := fmt.Sprintf(`"sidecar_id":%q,"topic":%q,"version":"9","kind":"EVS_HEAD_CHANGED"`, sidecarId.String(), sidecar.PushTopicEvs(repoId))
	if err := json.Unmarshal([]byte(`{"hints":[{`+itemText+`}]}`), &SidecarHintArgs{}); err != nil {
		t.Fatalf("the four fields: %v", err)
	}
	for name, extra := range map[string]string{
		"hint bytes":   `"hint":"AAECAw=="`,
		"a body":       `"body":"AAECAw=="`,
		"a ref":        `"ref":"refs/heads/main"`,
		"a push id":    `"push_id":"0123456789abcdef"`,
		"forced":       `"forced":true`,
		"a client id":  `"client_id":"` + sidecar.NewId().String() + `"`,
		"a null field": `"hint":null`,
	} {
		if err := json.Unmarshal([]byte(`{"hints":[{`+itemText+`,`+extra+`}]}`), &SidecarHintArgs{}); err == nil {
			t.Errorf("%s decoded in a hint item", name)
		}
		if err := json.Unmarshal([]byte(`{"hints":[{`+itemText+`}],`+extra+`}`), &SidecarHintArgs{}); err == nil {
			t.Errorf("%s decoded in the request envelope", name)
		}
	}
	// a version as a JSON number is no decimal string
	numbered := strings.Replace(itemText, `"version":"9"`, `"version":9`, 1)
	if err := json.Unmarshal([]byte(`{"hints":[{`+numbered+`}]}`), &SidecarHintArgs{}); err == nil {
		t.Error("a version as a JSON number decoded")
	}
}

// A call past the rate is 429 with Retry-After in whole seconds, rounded up, and the wait in ms in a coded body, which
// a holder's batcher reads.
func TestSidecarHintRateErrorIsA429WithItsWait(t *testing.T) {
	for retryAfterMs, wantSeconds := range map[uint32]string{47_655: "48", 1: "1", 1_000: "1", 1_001: "2", 60_000: "60"} {
		var err error = &SidecarHintRateError{RetryAfterMs: retryAfterMs}
		if sidecarHintStatus(err) != http.StatusTooManyRequests {
			t.Fatalf("the error's status: %v", err)
		}
		w := httptest.NewRecorder()
		if !router.RaiseHttpError(err, w) || w.Code != http.StatusTooManyRequests {
			t.Fatalf("%d ms: answered %d", retryAfterMs, w.Code)
		}
		if got := w.Header().Get("Retry-After"); got != wantSeconds {
			t.Errorf("%d ms: Retry-After %q, want %q", retryAfterMs, got, wantSeconds)
		}
		body := struct {
			Error        string `json:"error"`
			Code         string `json:"code"`
			RetryAfterMs uint32 `json:"retry_after_ms"`
		}{}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%d ms: body %q: %v", retryAfterMs, w.Body.String(), err)
		}
		if body.Code != "rate_limited" || body.RetryAfterMs != retryAfterMs || body.Error == "" {
			t.Errorf("%d ms: body %+v", retryAfterMs, body)
		}
	}
}

// A bearer that names no client is refused before anything is read, counted or written.
func TestSidecarHintRefusesABearerThatIsNoClient(t *testing.T) {
	defer sidecarHintTestNothingReadOrWritten(t)()
	clientSession := session.Testing_CreateClientSession(context.Background(), &session.ByJwt{NetworkId: server.NewId(), UserId: server.NewId()})
	defer clientSession.Cancel()
	args := &SidecarHintArgs{Hints: []*SidecarHintItem{sidecarHintTestItem(server.NewId(), sidecar.NewId(), 1)}}
	if result, err := SidecarHint(args, clientSession); result != nil || sidecarHintStatus(err) != http.StatusForbidden {
		t.Fatalf("a network's bearer: %+v, %v", result, err)
	}
	noBearer := session.Testing_CreateClientSession(context.Background(), nil)
	defer noBearer.Cancel()
	if result, err := SidecarHint(args, noBearer); result != nil || sidecarHintStatus(err) != http.StatusForbidden {
		t.Fatalf("no bearer: %+v, %v", result, err)
	}
}

// Dark until M8: the route is open only with MG1 in the binary and sidecar.yml's wake switch on.
func TestSidecarHintOpensWithMg1AndTheWakeSwitchAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		off := server.Testing_PushSidecarConfig("sidecar:\n  wake: {enabled: false}\n")
		if SidecarHintOpen() {
			t.Error("open with the wake switch off")
		}
		off()
		on := server.Testing_PushSidecarConfig("sidecar:\n  wake: {enabled: true}\n")
		defer on()
		if open := SidecarHintOpen(); open != server.SidecarMg1Linked() {
			t.Errorf("with the wake switch on: open %t, MG1 linked %t", open, server.SidecarMg1Linked())
		}
	})
}
