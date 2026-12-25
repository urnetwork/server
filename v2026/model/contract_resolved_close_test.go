package model

import (
	"testing"
	"time"
)

// The refusal reads as before it carried its party and time, and only a
// settled contract's is the benign duplicate the expiry sweep converges on.
func TestContractResolvedCloseErrorKeepsItsTextAndCause(t *testing.T) {
	resolvedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, c := range []struct {
		outcome ContractOutcome
		text    string
		settled bool
	}{
		{ContractOutcomeSettled, "Contract already closed with outcome settled: a b c->d", true},
		{ContractOutcomeDisputeResolvedToSource, "Contract already closed with outcome dispute_resolved_to_source: a b c->d", false},
	} {
		err := newContractResolvedCloseError(ContractPartySource, c.outcome, &resolvedAt, "a b c->d")
		if err.Error() != c.text {
			t.Errorf("refusal reads %q, want %q", err, c.text)
		}
		if settled := isOnlyContractAlreadySettled(err); settled != c.settled {
			t.Errorf("%s: already settled = %t, want %t", c.outcome, settled, c.settled)
		}
	}
}
