package main

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026/model"
)

// `bringyourctl provider failed-exempt`: where failed providers may be exempt
// from the client limit in their address group
// (model/provider_failed_exempt_control.go).
func providerFailedExempt(opts docopt.Opts) {
	providerIntentControl(
		opts,
		model.GetProviderFailedExemptControl,
		model.SetProviderFailedExemptControl,
		model.RemoveProviderFailedExemptControl,
	)
}

// `bringyourctl provider slot-keep`: where a failed provider's normal slot is
// kept after its connection ends (model/provider_intent_slot_keep.go).
func providerSlotKeep(opts docopt.Opts) {
	providerIntentControl(
		opts,
		model.GetProviderSlotKeepControl,
		model.SetProviderSlotKeepControl,
		model.RemoveProviderSlotKeepControl,
	)
}

// Prints or changes one control of the rules for failed providers. Without
// options it prints the control. With both options it sets it, with --off it
// turns it off, and prints it before and as read back after. It sets and
// removes the control's two fields only.
func providerIntentControl(
	opts docopt.Opts,
	get func(ctx context.Context) (model.ProviderIntentControl, error),
	set func(ctx context.Context, connectGroups string, sharePercent int) (model.ProviderIntentControl, error),
	remove func(ctx context.Context) (model.ProviderIntentControl, error),
) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	control, err := get(ctx)
	if err != nil {
		panic(err)
	}
	connectGroups, share, off, change, err := parseProviderIntentControlOpts(opts)
	if err != nil {
		panic(err)
	}
	if !change {
		fmt.Printf("%s\n", control)
		return
	}
	fmt.Printf("before: %s\n", control)
	if off {
		control, err = remove(ctx)
	} else {
		control, err = set(ctx, connectGroups, share)
	}
	if err != nil {
		panic(err)
	}
	fmt.Printf("after:  %s\n", control)
}

// What the options ask for. Without a change the command only prints.
func parseProviderIntentControlOpts(opts docopt.Opts) (connectGroups string, share int, off bool, change bool, returnErr error) {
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
