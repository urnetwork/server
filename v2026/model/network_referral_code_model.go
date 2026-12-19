package model

import (
	"context"
	"crypto/rand"
	"strings"

	"github.com/urnetwork/server/v2026"
)

type NetworkReferralCode struct {
	NetworkId    server.Id
	ReferralCode string
}

func generateAlphanumericCode(length int) string {
	const charset = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	code := make([]byte, length)

	randomBytes := make([]byte, length)
	if _, err := rand.Read(randomBytes); err != nil {
		panic(err)
	}

	for i := range randomBytes {
		code[i] = charset[randomBytes[i]%byte(len(charset))]
	}

	return string(code)
}

func CreateNetworkReferralCodeInTx(ctx context.Context, tx server.PgTx, networkId server.Id) *NetworkReferralCode {

	code := generateAlphanumericCode(6)

	networkReferralCode := &NetworkReferralCode{
		NetworkId:    networkId,
		ReferralCode: code,
	}

	server.RaisePgResult(tx.Exec(
		ctx,
		`
					INSERT INTO network_referral_code (
							network_id,
							referral_code
					)
					VALUES ($1, $2)
			`,
		networkReferralCode.NetworkId,
		networkReferralCode.ReferralCode,
	))

	return networkReferralCode

}

func CreateNetworkReferralCode(ctx context.Context, networkId server.Id) *NetworkReferralCode {

	var networkReferralCode *NetworkReferralCode

	server.Tx(ctx, func(tx server.PgTx) {

		networkReferralCode = CreateNetworkReferralCodeInTx(ctx, tx, networkId)

	})

	return networkReferralCode

}

func GetNetworkReferralCode(ctx context.Context, networkId server.Id) *NetworkReferralCode {

	var networkReferralCode *NetworkReferralCode

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
						SELECT
								network_id,
								referral_code
						FROM network_referral_code
						WHERE
								network_id = $1
				`,
			networkId,
		)

		server.WithPgResult(result, err, func() {
			if result.Next() {
				networkReferralCode = &NetworkReferralCode{}
				server.Raise(result.Scan(
					&networkReferralCode.NetworkId,
					&networkReferralCode.ReferralCode,
				))
			}
		})
	})

	return networkReferralCode

}

// The network's referral code, made when it has none: every network create
// path makes one, but a guest network from before guest sign-up was retired
// and a lag guest network have none, and the account's referral read used to
// fail for them. Nil when the network is gone. The network's row is held in
// the creating transaction, so a deletion, whose cleanup removes the code
// (network_deletion_cleanup.go), waits for the code to commit and then
// removes it. Two first reads that race keep one code, which both answer; a
// code another network holds is drawn again by the transaction's rerun of a
// unique violation.
func GetOrCreateNetworkReferralCode(ctx context.Context, networkId server.Id) *NetworkReferralCode {
	if networkReferralCode := GetNetworkReferralCode(ctx, networkId); networkReferralCode != nil {
		return networkReferralCode
	}

	var networkReferralCode *NetworkReferralCode
	server.Tx(ctx, func(tx server.PgTx) {
		networkReferralCode = nil

		exists := false
		result, err := tx.Query(
			ctx,
			`
				SELECT network_id FROM network
				WHERE network_id = $1
				FOR KEY SHARE
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			exists = result.Next()
		})
		if !exists {
			return
		}

		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_referral_code (
					network_id,
					referral_code
				)
				VALUES ($1, $2)
				ON CONFLICT (network_id) DO NOTHING
			`,
			networkId,
			generateAlphanumericCode(6),
		))

		// the code this transaction made, or the one a racing read committed
		result, err = tx.Query(
			ctx,
			`
				SELECT
					network_id,
					referral_code
				FROM network_referral_code
				WHERE
					network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				networkReferralCode = &NetworkReferralCode{}
				server.Raise(result.Scan(
					&networkReferralCode.NetworkId,
					&networkReferralCode.ReferralCode,
				))
			}
		})
		// read committed: the read after the insert sees a racing read's code
	}, server.TxReadCommitted)

	return networkReferralCode
}

func GetNetworkIdByReferralCode(referralCode string) *server.Id {

	var networkId *server.Id = nil

	referralCode = strings.ToUpper(referralCode)

	server.Tx(context.Background(), func(tx server.PgTx) {
		result, err := tx.Query(
			context.Background(),
			`
						SELECT
								network_id
						FROM network_referral_code
						WHERE
								referral_code = $1
				`,
			referralCode,
		)

		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
			}
		})
	})

	return networkId

}

type ValidateReferralCodeResult struct {
	Valid    bool `json:"valid"`
	IsCapped bool `json:"is_capped"`
}

func ValidateReferralCode(
	ctx context.Context,
	referralCode string,
) ValidateReferralCodeResult {

	validateResult := ValidateReferralCodeResult{
		Valid:    false,
		IsCapped: false,
	}

	referralCode = strings.ToUpper(referralCode)
	var referralNetworkId *server.Id

	server.Tx(ctx, func(tx server.PgTx) {

		/**
		 * check existence
		 */
		result, err := tx.Query(
			ctx,
			`
				SELECT
					network_id
				FROM network_referral_code
				WHERE
					referral_code = $1
			`,
			referralCode,
		)

		server.WithPgResult(result, err, func() {

			if result.Next() {
				server.Raise(result.Scan(&referralNetworkId))
				validateResult.Valid = true
			}

		})

		if validateResult.Valid {

			/**
			 * Check cap: the referrer's links that have not ended
			 * (network_referral_terms.go)
			 */

			count := activeReferralCountInTx(ctx, tx, *referralNetworkId, server.NowUtc())

			// Ask ReferralsCapped, never MaxReferrals directly: with no pro.yml the
			// raw cap is 0 and `count >= 0` is always true, so EVERY code would come
			// back capped. No spec means no cap.
			if Pro().ReferralsCapped(count) {
				validateResult.IsCapped = true
			}

		}

	})

	return validateResult

}
