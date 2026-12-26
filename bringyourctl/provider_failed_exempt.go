package main

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/model"
)

// `bringyourctl provider failed-exempt`: where failed providers may be exempt
// from the client limit in their address group
// (model/provider_failed_exempt_control.go). Without options it prints the
// control. With both options it sets it, with --off it turns it off, and prints
// it before and as read back after. It sets and removes its two fields only.
func providerFailedExempt(opts docopt.Opts) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	control, err := model.GetProviderFailedExemptControl(ctx)
	if err != nil {
		panic(err)
	}
	connectGroups, share, off, change, err := parseProviderFailedExemptOpts(opts)
	if err != nil {
		panic(err)
	}
	if !change {
		fmt.Printf("%s\n", control)
		return
	}
	fmt.Printf("before: %s\n", control)
	if off {
		control, err = model.RemoveProviderFailedExemptControl(ctx)
	} else {
		control, err = model.SetProviderFailedExemptControl(ctx, connectGroups, share)
	}
	if err != nil {
		panic(err)
	}
	fmt.Printf("after:  %s\n", control)
}

// What the options ask for. Without a change the command only prints.
func parseProviderFailedExemptOpts(opts docopt.Opts) (connectGroups string, share int, off bool, change bool, returnErr error) {
	if off, _ := opts.Bool("--off"); off {
		return "", 0, true, true, nil
	}
	connectGroups, _ = opts.String("--connect_groups")
	shareText, _ := opts.String("--share")
	if connectGroups == "" && shareText == "" {
		return "", 0, false, false, nil
	}
	if connectGroups == "" || shareText == "" {
		return "", 0, false, false, fmt.Errorf("--connect_groups and --share are set together")
	}
	share, err := strconv.Atoi(shareText)
	if err != nil {
		return "", 0, false, false, fmt.Errorf("--share must be a whole percent: %q", shareText)
	}
	return connectGroups, share, false, true, nil
}
