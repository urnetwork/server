// A close report of a contract that already has its outcome changes nothing and
// is refused.
package model

import (
	"fmt"
	"time"
)

// The refusal of such a report, with what the locked contract row says of it,
// so connect control can count who sends these reports and how late
// (controller/connect_control_resolved_close.go). It reads as Err, which wraps
// errContractAlreadySettled for a settled contract.
type ContractResolvedCloseError struct {
	// The party the reporting client is. Empty for a client whose party the
	// contract no longer names (contract_origin_unlink.go).
	Party   ContractParty
	Outcome ContractOutcome
	// When the contract got its outcome, in UTC. Nil if the row holds no close
	// time, which the schema allows and no writer leaves.
	ResolvedAt *time.Time
	Err        error
}

func (self *ContractResolvedCloseError) Error() string {
	return self.Err.Error()
}

func (self *ContractResolvedCloseError) Unwrap() error {
	return self.Err
}

// The refusal of a report from party on a contract with an outcome. detail
// follows the outcome in the text.
func newContractResolvedCloseError(party ContractParty, outcome ContractOutcome, resolvedAt *time.Time, detail string) error {
	var err error
	if outcome == ContractOutcomeSettled {
		err = fmt.Errorf("%w: %s", errContractAlreadySettled, detail)
	} else {
		err = fmt.Errorf("Contract already closed with outcome %s: %s", outcome, detail)
	}
	return &ContractResolvedCloseError{Party: party, Outcome: outcome, ResolvedAt: resolvedAt, Err: err}
}
