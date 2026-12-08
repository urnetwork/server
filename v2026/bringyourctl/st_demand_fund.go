package main

// st demand-fund and st demand-transfer-stake, the operator's make-good commands
// (controller/st_demand_fund.go). demand-fund makes the alpha wallet hold at least
// --alpha_rao on its deposit hotkey with the deposit path's own funder;
// demand-transfer-stake moves exactly --alpha_rao of that stake to settlement vault2's
// coldkey through the durable sender. Neither stages nor deposits. --dry-run prints
// the plan and sends nothing.

import (
	"context"
	"fmt"
	"io"
	"math/big"
	"os"
	"regexp"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026/controller"
)

// stDemandAlphaRaoText is --alpha_rao as the commands take it: decimal digits only.
var stDemandAlphaRaoText = regexp.MustCompile(`^[0-9]{1,20}$`)

// stDemandAlphaRao is --alpha_rao, a positive whole number of rao below 2^64.
func stDemandAlphaRao(opts docopt.Opts) (*big.Int, error) {
	text, _ := opts.String("--alpha_rao")
	value, ok := new(big.Int).SetString(text, 10)
	if !stDemandAlphaRaoText.MatchString(text) || !ok || value.Sign() <= 0 || !value.IsUint64() {
		return nil, fmt.Errorf("bad --alpha_rao %q: a positive whole number of rao, in decimal digits, below 2^64", text)
	}
	return value, nil
}

// stDemandCommand runs one of the two commands: 2 for arguments that do not parse,
// before anything is read, 1 for a command that refused or failed, 0 when it is done.
func stDemandCommand(name string, opts docopt.Opts, run func(context.Context, *big.Int, bool, io.Writer) error, stdout io.Writer, stderr io.Writer) int {
	alphaRao, err := stDemandAlphaRao(opts)
	if err != nil {
		fmt.Fprintf(stderr, "st %s: %s\n", name, err)
		return 2
	}
	dryRun, _ := opts.Bool("--dry-run")
	if err := run(context.Background(), alphaRao, dryRun, stdout); err != nil {
		fmt.Fprintf(stderr, "st %s: %s\n", name, err)
		return 1
	}
	return 0
}

func stDemandFund(opts docopt.Opts) {
	if code := stDemandCommand("demand-fund", opts, controller.StDemandFund, os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

func stDemandTransferStake(opts docopt.Opts) {
	if code := stDemandCommand("demand-transfer-stake", opts, controller.StDemandTransferStake, os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}
