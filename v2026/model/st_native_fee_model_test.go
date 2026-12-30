package model

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The rows of a recorded actual fee and of a recorded conflict keep their
// effect, though nothing writes them any more: a recorded fee takes the place
// of its nonce's full ceiling in the operator's gas allowance and in what the
// signer was charged, and closes the nonce to another signature and to another
// send. A conflict restores the ceiling and holds the whole scope.
func TestStNativeFeeRecordedRowsKeepTheirEffect(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		gas, gasRoot, key, gasApprover := stGasModelApproval(tb)
		gas.MaximumIntentLiabilityWei, gas.MaximumLifetimeLiabilityWei = "1800000", "2400000"
		stGasModelSeal(tb, gas, gasRoot, gasApprover, false)
		if err := AdmitStOperatorGasPolicy(ctx, gas, gasRoot); err != nil {
			tb.Fatal(err)
		}
		intent := stGasModelIntent(gas, "synthetic-native-fee-row", []byte{1})
		unsigned := stGasModelTransaction(intent, 60_000, 10)
		if _, err := ReserveStTransactionGasAttempt(ctx, gas, gasRoot, intent.IntentId, 1, StTxAttemptExecution, unsigned); err != nil {
			tb.Fatal(err)
		}
		attempt := stGasModelCommit(tb, intent, 1, unsigned, key)
		requireBudget := func(charge string, paid string, outstanding string, settled int64, held int64) {
			tb.Helper()
			budget, err := GetStOperatorGasBudgetSnapshot(ctx, gas.Scope())
			if err != nil || budget == nil {
				tb.Fatalf("budget = %+v, %v", budget, err)
			}
			if budget.MaximumLiabilityWei != "600000" || budget.BudgetChargeWei != charge || budget.PaidFeesWei != paid || budget.OutstandingWei != outstanding || budget.SettledNonces != settled || budget.HeldNonces != held {
				tb.Fatalf("budget = %+v, want charge %s paid %s outstanding %s settled %d held %d", budget, charge, paid, outstanding, settled, held)
			}
		}
		// what another operation may still use, and what the signer's one
		// transaction cost: its recorded fee, "" for none, and the most it could
		requireLeftAndCharged := func(left int64, recorded string) {
			tb.Helper()
			_, lifetime, err := StOperatorGasRemainingLiability(ctx, gas, "synthetic-native-fee-other", server.Id{})
			if err != nil || lifetime.Cmp(big.NewInt(left)) != 0 {
				tb.Fatalf("left = %v, %v, want %d", lifetime, err, left)
			}
			charged, err := StSignerTransactionGasSince(ctx, intent.ChainId, intent.FromAddress, intent.CreateTime.Add(-time.Minute))
			if err != nil || len(charged) != 1 || charged[0].HighestFeeWei.Cmp(big.NewInt(600_000)) != 0 {
				tb.Fatalf("charged = %+v, %v, want one transaction of at most 600000", charged, err)
			}
			fee := ""
			if charged[0].RecordedFeeWei != nil {
				fee = charged[0].RecordedFeeWei.String()
			}
			if fee != recorded {
				tb.Fatalf("recorded fee = %q, want %q", fee, recorded)
			}
		}
		MarkStTransactionBroadcast(ctx, intent.IntentId, 1)
		requireBudget("600000", "0", "600000", 0, 0)
		requireLeftAndCharged(1_800_000, "")
		if err := RequireStTransactionGasUnsettled(ctx, intent.IntentId); err != nil {
			tb.Fatalf("a nonce without a recorded fee: %v", err)
		}
		if err := ValidateStTransactionGasBroadcast(ctx, gas, gasRoot, intent.IntentId, attempt); err != nil {
			tb.Fatalf("a send of a nonce without a recorded fee: %v", err)
		}

		policySha256 := strings.Repeat("d", 64)
		statementSha256 := strings.Repeat("e", 64)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO st_operator_native_fee_policy(policy_sha256,scope_key,policy_json,authority_json,create_time)
				VALUES($1,$2,'{}','{}',$3)
			`, policySha256, gas.Scope(), server.NowUtc()))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO st_operator_native_fee_settlement(intent_id,attempt,scope_key,logical_key,policy_sha256,transaction_hash,statement_sha256,statement_json,debit_rao,debit_wei,original_ceiling_wei,create_time)
				SELECT intent_id,attempt,scope_key,logical_key,$2,$3,$4,'{}',100,1000,maximum_liability_wei,$5
				FROM st_operator_gas_reservation WHERE intent_id=$1 AND attempt=1
			`, intent.IntentId, policySha256, attempt.TxHash, statementSha256, server.NowUtc()))
		})
		requireBudget("1000", "1000", "0", 1, 0)
		requireLeftAndCharged(2_399_000, "1000")
		if err := RequireStTransactionGasUnsettled(ctx, intent.IntentId); !errors.Is(err, ErrStOperatorGasAllowance) {
			tb.Fatalf("a nonce with a recorded fee: %v, want a refusal", err)
		}
		// within every limit, so only the recorded fee can refuse it
		if _, err := ReserveStTransactionGasAttempt(ctx, gas, gasRoot, intent.IntentId, 2, StTxAttemptExecution, stGasModelTransaction(intent, 60_000, 20)); !errors.Is(err, ErrStOperatorGasAllowance) {
			tb.Fatalf("another signature of a nonce with a recorded fee: %v, want a refusal", err)
		}
		if err := ValidateStTransactionGasBroadcast(ctx, gas, gasRoot, intent.IntentId, attempt); !errors.Is(err, ErrStOperatorGasAllowance) {
			tb.Fatalf("another send of a nonce with a recorded fee: %v, want a refusal", err)
		}
		requireBudget("1000", "1000", "0", 1, 0)
		if err := AdmitStOperatorGasPolicy(ctx, gas, gasRoot); err != nil {
			tb.Fatalf("a recorded fee closed the scope: %v", err)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO st_operator_native_fee_hold(intent_id,scope_key,logical_key,first_policy_sha256,first_statement_sha256,first_statement_json,first_reason,maximum_policy_sha256,maximum_statement_sha256,maximum_statement_json,create_time,update_time)
				SELECT intent_id,scope_key,logical_key,$2,$3,'{}','synthetic conflict',$2,$3,'{}',$4,$4
				FROM st_operator_gas_reservation WHERE intent_id=$1 AND attempt=1
			`, intent.IntentId, policySha256, statementSha256, server.NowUtc()))
		})
		requireBudget("600000", "0", "600000", 0, 1)
		if err := AdmitStOperatorGasPolicy(ctx, gas, gasRoot); !errors.Is(err, ErrStNativeFeeConflict) {
			tb.Fatalf("a recorded conflict: %v, want %v", err, ErrStNativeFeeConflict)
		}
	})
}
