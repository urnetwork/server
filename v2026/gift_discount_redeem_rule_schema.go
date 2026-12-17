// Discounted gift packs' redeem rule (owner, 2026-11-30: "No self-redeem of
// discounted gifts"; model/gift_discount_redeem_rule.go).
//
// gift_order gains discount_redeem_rule: the order's codes may not be redeemed
// by the network that bought them, or by a network that was issued the
// welcome offer. The purchase sets it, for an order whose gifts sell below a
// single gift's price (packs of 2 and more). An order stored before this
// change keeps its terms: the column's default is false, so every order
// already sold, and every order the running release stores until the new
// release replaces it, reads as sold without the rule.
//
// The column is added only when absent, with a constant default, which
// PostgreSQL keeps in the catalog: no row is rewritten. It runs under a
// five-second lock bound, so a failed lock wait is safe to retry. The running
// release names the columns it reads and writes, so it neither sees nor needs
// it.
//
// Deploy order: apply this on Main before deploying the api and alt that sell
// gifts (they write it) and the api that redeems them (it reads it). Packs
// sold between the migration and that deploy keep the old terms.
package server

// The migration's statement.
const GiftDiscountRedeemRuleSchemaSql = `
	DO $gift_discount_redeem_rule$
	BEGIN
		PERFORM set_config('lock_timeout', '5s', true);
		ALTER TABLE gift_order
			ADD COLUMN IF NOT EXISTS discount_redeem_rule boolean NOT NULL DEFAULT false;
	END
	$gift_discount_redeem_rule$
`

var giftDiscountRedeemRuleSchemaMigration = newSqlMigration(GiftDiscountRedeemRuleSchemaSql)

// The migration's version: its position in the list, from 1.
func GiftDiscountRedeemRuleSchemaVersion() int {
	for i, migration := range migrations {
		if migration == giftDiscountRedeemRuleSchemaMigration {
			return i + 1
		}
	}
	return 0
}
