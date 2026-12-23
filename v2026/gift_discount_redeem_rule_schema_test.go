// The discounted gift packs' redeem rule migration
// (gift_discount_redeem_rule_schema.go), read back from the migration list.
package server

import (
	"strings"
	"testing"
)

// The migration is appended after the gift gamma schema's, and its version is
// its position.
func TestGiftDiscountRedeemRuleSchemaMigrationIsAppended(t *testing.T) {
	version := GiftDiscountRedeemRuleSchemaVersion()
	if version < 1 || len(migrations) < version || migrations[version-1] != giftDiscountRedeemRuleSchemaMigration {
		t.Fatalf("gift discount redeem rule migration version %d is not its position", version)
	}
	if version <= GiftGammaSchemaVersion() {
		t.Fatalf("gift discount redeem rule migration %d is not after the gift gamma schema's %d", version, GiftGammaSchemaVersion())
	}
}

// The column is added only when absent, not null with the constant default
// false (no rewrite, and every order stored before reads as sold without the
// rule), under a five-second lock bound set first; nothing else is altered,
// and nothing is updated or deleted.
func TestGiftDiscountRedeemRuleSchemaMigrationIsBoundedAndAdditive(t *testing.T) {
	sql := giftDiscountRedeemRuleSchemaMigration.sql
	for _, marker := range []string{
		`PERFORM set_config('lock_timeout', '5s', true);`,
		`ALTER TABLE gift_order`,
		`ADD COLUMN IF NOT EXISTS discount_redeem_rule boolean NOT NULL DEFAULT false;`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("the migration does not contain %q", marker)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "ALTER TABLE") {
		t.Errorf("the lock bound is set after the alter")
	}
	upper := strings.ToUpper(sql)
	for _, forbidden := range []string{"UPDATE ", "DELETE ", "DROP ", "TRUNCATE", "RENAME"} {
		if strings.Contains(upper, forbidden) {
			t.Errorf("the migration contains %q", forbidden)
		}
	}
	if strings.Count(upper, "ALTER TABLE") != 1 {
		t.Errorf("the migration alters more than gift_order")
	}
}
