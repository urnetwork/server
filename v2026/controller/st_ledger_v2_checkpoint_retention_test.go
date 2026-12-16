// The settlement v2 usage checkpoints expire 30 days after they are written,
// and their noncurrent versions a day after that (owner decision
// 2026-11-30). The rule reaches the checkpoints and nothing else of the
// ledger object store, and joins the bucket's code-owned rules by id, so
// every other rule of the bucket stays.
package controller

import (
	"bytes"
	"context"
	"encoding/xml"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/minio/minio-go/v7/pkg/lifecycle"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/startifact"
)

func stLedgerV2CheckpointRetentionConfigTest(t *testing.T) {
	t.Helper()
	SetStConfig(&StConfig{SettlementV2: common.HexToAddress("0x00000000000000000000000000000000000000f2")})
	t.Cleanup(func() { SetStConfig(nil) })
}

// One rule: every checkpoint object, under any epoch and inputs, and no
// ledger object.
func TestStLedgerV2UsageCheckpointRuleCoversOnlyTheCheckpoints(t *testing.T) {
	stLedgerV2CheckpointRetentionConfigTest(t)
	ctx := t.Context()
	store := server.NewLocalBlobStore(t.TempDir(), "blob")
	rules := stLedgerV2UsageCheckpointLifecycleRules(store)
	if len(rules) != 1 {
		t.Fatalf("rules = %+v, want one", rules)
	}
	rule := rules[0]
	if rule.KeyPrefix != "blob/st/v2/usage-checkpoint/" || rule.TTL != 30*24*time.Hour || rule.NoncurrentTTL != 24*time.Hour {
		t.Fatalf("rule = %+v, want blob/st/v2/usage-checkpoint/ for 30 days, noncurrent versions a day", rule)
	}
	for _, key := range []string{"8/0123abcd", "3/ffff"} {
		checkpoint := stLedgerV2CheckpointPrefix(store, key) + "00000000000000000001" + stLedgerV2CheckpointSuffix
		if !strings.HasPrefix(checkpoint, rule.KeyPrefix) {
			t.Fatalf("the rule misses the checkpoint %s", checkpoint)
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
	if len(objects) != 1 {
		t.Fatalf("listed %d objects, want the ledger object", len(objects))
	}
	if strings.HasPrefix(objects[0].Key, rule.KeyPrefix) {
		t.Fatalf("the rule reaches the ledger object %s", objects[0].Key)
	}
}

// Without settlement v2 nothing writes checkpoints, and no rule is set.
func TestStLedgerV2UsageCheckpointRuleNeedsSettlementV2(t *testing.T) {
	store := server.NewLocalBlobStore(t.TempDir(), "blob")
	SetStConfig(nil)
	if rules := stLedgerV2UsageCheckpointLifecycleRules(store); len(rules) != 0 {
		t.Fatalf("no st config produced %+v", rules)
	}
	SetStConfig(&StConfig{DeploymentId: "test-deployment", Netuid: 7})
	t.Cleanup(func() { SetStConfig(nil) })
	if rules := stLedgerV2UsageCheckpointLifecycleRules(store); len(rules) != 0 {
		t.Fatalf("an st config without settlement v2 produced %+v", rules)
	}
	stLedgerV2CheckpointRetentionConfigTest(t)
	if rules := stLedgerV2UsageCheckpointLifecycleRules(nil); len(rules) != 0 {
		t.Fatalf("no store produced %+v", rules)
	}
}

// The taskworker's bucket write carries the checkpoint rule as MinIO ILM,
// 30-day expiration and 1-day noncurrent version expiration, beside the stats
// rules, and keeps a foreign rule byte for byte. A second apply merges by id:
// the same rules, none twice.
func TestApplyBlobRetentionAddsTheUsageCheckpointRule(t *testing.T) {
	stLedgerV2CheckpointRetentionConfigTest(t)
	fake := newFakeMinio(t)
	foreign := lifecycle.Rule{ID: "synthetic-operator-rule", Status: "Enabled", RuleFilter: lifecycle.Filter{Prefix: "operator-archive/"}, Expiration: lifecycle.Expiration{Days: 31}}
	initial := lifecycle.NewConfiguration()
	initial.Rules = []lifecycle.Rule{foreign}
	raw, err := xml.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	fake.lifecycleConfigs = map[string][]byte{"blob": raw}
	pop := server.Vault.PushSimpleResource("minio.yml", []byte(fakeMinioYml(fake, "blob")))
	defer pop()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	ApplyBlobRetention(ctx)
	writes := fake.Writes()
	if len(writes) != 1 {
		t.Fatalf("retention wrote %d configurations, want one complete write", len(writes))
	}
	rules := blobRetentionRulesTest(t, writes[0].body)
	id := "urnetwork-ttl-blob-st-v2-usage-checkpoint"
	rule, ok := rules[id]
	if !ok || rule.Status != "Enabled" || rule.RuleFilter.Prefix != "blob/st/v2/usage-checkpoint/" || rule.Expiration.Days != 30 || rule.NoncurrentVersionExpiration.NoncurrentDays != 1 {
		t.Fatalf("checkpoint rule = %+v (present %t), want an enabled 30-day expiration of blob/st/v2/usage-checkpoint/ with 1-day noncurrent expiration", rule, ok)
	}
	env, _ := server.Env()
	if rules["urnetwork-ttl-logs"].RuleFilter.Prefix != "logs/" || rules["urnetwork-ttl-blob-"+strings.ReplaceAll(env, "/", "-")+"-findproviders2"].RuleFilter.Prefix != "blob/"+env+"/findproviders2/" {
		t.Fatal("the write lost a stats rule", rules)
	}
	before, _ := xml.Marshal(foreign)
	after, _ := xml.Marshal(rules[foreign.ID])
	if !bytes.Equal(before, after) {
		t.Fatal("the write changed the foreign rule")
	}

	ApplyBlobRetention(ctx)
	writes = fake.Writes()
	if len(writes) != 2 {
		t.Fatalf("retention wrote %d configurations, want a second complete write", len(writes))
	}
	again := blobRetentionRulesTest(t, writes[1].body)
	if len(again) != len(rules) {
		t.Fatalf("the second apply holds %d rules, want the same %d", len(again), len(rules))
	}
	for ruleId, first := range rules {
		want, _ := xml.Marshal(first)
		got, _ := xml.Marshal(again[ruleId])
		if !bytes.Equal(want, got) {
			t.Fatalf("the second apply changed rule %s", ruleId)
		}
	}
}
