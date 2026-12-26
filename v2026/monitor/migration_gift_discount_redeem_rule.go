// Discounted gift packs' redeem rule (server gift_discount_redeem_rule_schema.go,
// model/gift_discount_redeem_rule.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// Without the column the api that sells gifts cannot store an order, and the
// api that redeems them cannot read whether a code follows the rule. Its
// default is false, so every order stored before the rule reads as sold
// without it.
var giftDiscountRedeemRuleSchemaMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.GiftDiscountRedeemRuleSchemaVersion(),
		"discounted gift packs' redeem rule",
		snMainnetMigrationColumns("gift_order",
			snMainnetMigrationColumn{name: "discount_redeem_rule", kind: "boolean", notNull: true, defaultExpression: "false"}))
})
