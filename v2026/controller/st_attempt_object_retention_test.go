package controller

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/startifact"
)

// The attempt objects expire 72 days after their upload, once their epoch's
// 63-day claim window has closed: one 7-day epoch, the 48-hour finalize
// offset and 8 + 1 epochs of claims. Their noncurrent versions go a day after
// that (owner decisions 51 and 55, 2026-12-12). The rule reaches every kind
// of attempt object and nothing else of the store. Only a process with the
// st subsystem and st.yml attempt_object_expiry on sets it.
func TestStAttemptObjectRuleCoversOnlyTheAttemptObjects(t *testing.T) {
	SetStConfig(&StConfig{Enabled: true, AttemptObjectsExpire: true})
	t.Cleanup(func() { SetStConfig(nil) })
	ctx := t.Context()
	store := server.NewLocalBlobStore(t.TempDir(), "blob")
	rules := stAttemptObjectLifecycleRules(store)
	if len(rules) != 1 {
		t.Fatalf("rules = %+v, want one", rules)
	}
	rule := rules[0]
	if rule.KeyPrefix != "blob/st/v2/attempt/" || rule.TTL != 72*24*time.Hour || rule.NoncurrentTTL != 24*time.Hour {
		t.Fatalf("rule = %+v, want blob/st/v2/attempt/ for 72 days, noncurrent versions a day", rule)
	}
	data := []byte("{\"sequence\":1}\n")
	hash := fmt.Sprintf("0x%x", sha256.Sum256(data))
	bounds := startifact.AttemptObjectBounds{MetadataBytes: 128, RecordBytes: 256, ProofBytes: 192}
	for _, kind := range []string{"metadata", "records", "proofs"} {
		if err := startifact.PublishAttemptObject(ctx, store, bounds, kind, hash, data); err != nil {
			t.Fatal(err)
		}
	}
	// a ledger object, as the store holds it, is kept
	if _, err := startifact.PutLedgerObject(ctx, store, []byte("a ledger object")); err != nil {
		t.Fatal(err)
	}
	objects, err := store.List(ctx, "blob/st/v2/")
	if err != nil {
		t.Fatal(err)
	}
	reached := 0
	for _, object := range objects {
		if strings.HasPrefix(object.Key, rule.KeyPrefix) {
			reached += 1
		} else if !strings.Contains(object.Key, "/st/v2/") {
			t.Fatalf("listed an object outside the st store: %s", object.Key)
		}
	}
	if len(objects) != 4 || reached != 3 {
		t.Fatalf("the rule reaches %d of %d objects, want the 3 attempt objects and not the ledger object", reached, len(objects))
	}

	SetStConfig(&StConfig{AttemptObjectsExpire: true})
	if rules := stAttemptObjectLifecycleRules(store); len(rules) != 0 {
		t.Fatalf("an st config that is not enabled produced %+v", rules)
	}
	SetStConfig(&StConfig{Enabled: true})
	if rules := stAttemptObjectLifecycleRules(store); len(rules) != 0 {
		t.Fatalf("expiry off produced %+v", rules)
	}
	SetStConfig(&StConfig{Enabled: true, AttemptObjectsExpire: true})
	if rules := stAttemptObjectLifecycleRules(nil); len(rules) != 0 {
		t.Fatalf("no store produced %+v", rules)
	}
}
