// Where failed providers are exempt from the client limit in their address
// group (provider_intent_model.go): two fields of the runtime control hash
// `{connect_move}control` (connect_move_control.go), which ops set without a
// deploy.
//
//   - `providerFailedExempt`: the connect groups (WARP_BLOCK) whose connections
//     may be exempt: off, all, or groups separated by commas or spaces.
//   - `providerFailedExemptShare`: the share of address groups, a whole percent
//     from 1 to 100. An address group's lot is read from its address hash, so
//     it is the same in every process, and a larger share keeps every group of
//     a smaller one.
//
// The exemption needs both. A field that is missing or does not parse turns it
// off everywhere: a failed provider then takes the normal slot decision.
//
// The fields are read with each slot decision of a failed provider and each
// observation of an exempt one, so a change reaches new connections at once and
// a held exemption at its connection's next observation. A read that fails
// grants nothing and takes no held exemption away.
package model

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The fields of the control hash. No other reader uses them.
const (
	ConnectMoveControlFieldProviderFailedExempt      = "providerFailedExempt"
	ConnectMoveControlFieldProviderFailedExemptShare = "providerFailedExemptShare"
)

// How long one read or write of the fields may take.
const providerFailedExemptControlTimeout = 5 * time.Second

// The connect groups and address groups in which one rule for failed providers
// applies: their exemption here, or their kept slots
// (provider_intent_slot_keep.go). The zero value allows none.
type ProviderIntentControl struct {
	// every connect group
	AllConnectGroups bool
	// the connect groups, when not all
	ConnectGroups map[string]bool
	// the percent of the address groups, 0 for none
	SharePercent int
}

// The two fields of the control hash that set one control.
type providerIntentControlFields struct {
	connectGroups string
	share         string
}

// The control the two fields set. Either one missing or not parsing allows
// none.
func parseProviderIntentControl(connectGroups string, share string) ProviderIntentControl {
	sharePercent, err := strconv.Atoi(strings.TrimSpace(share))
	if err != nil || sharePercent < 1 || 100 < sharePercent {
		return ProviderIntentControl{}
	}
	all, groups := parseConnectControlBlocks(connectGroups)
	if !all && len(groups) == 0 {
		return ProviderIntentControl{}
	}
	return ProviderIntentControl{
		AllConnectGroups: all,
		ConnectGroups:    groups,
		SharePercent:     sharePercent,
	}
}

// Whether a failed provider connected to `connectGroup` from `addressGroup`
// (ProviderIntentAddressGroup) may be exempt in its address group. An unknown
// connect group or address group never is.
func (self ProviderIntentControl) Allows(connectGroup string, addressGroup string) bool {
	if connectGroup == "" || !(self.AllConnectGroups || self.ConnectGroups[connectGroup]) {
		return false
	}
	lot, ok := providerFailedExemptLot(addressGroup)
	return ok && lot*100 < self.SharePercent*providerFailedExemptLotCount
}

// The values an address group's lot can take.
const providerFailedExemptLotCount = 1 << 16

// An address group's lot, from 0 to providerFailedExemptLotCount-1: the last
// two bytes of its address hash, big-endian. The hash is keyed, so a provider
// can't tell the lot of an address, and a report reads it back from a recorded
// client address hash. False for a group that is no address hash.
func providerFailedExemptLot(addressGroup string) (lot int, ok bool) {
	addressHash, err := hex.DecodeString(addressGroup)
	if err != nil || len(addressHash) != 32 {
		return 0, false
	}
	return int(addressHash[30])<<8 | int(addressHash[31]), true
}

var providerFailedExemptControlFields = providerIntentControlFields{
	connectGroups: ConnectMoveControlFieldProviderFailedExempt,
	share:         ConnectMoveControlFieldProviderFailedExemptShare,
}

// Reads where failed providers may be exempt.
func GetProviderFailedExemptControl(ctx context.Context) (ProviderIntentControl, error) {
	return getProviderIntentControl(ctx, providerFailedExemptControlFields)
}

// Sets where failed providers may be exempt and reads it back
// (setProviderIntentControl).
func SetProviderFailedExemptControl(ctx context.Context, connectGroups string, sharePercent int) (ProviderIntentControl, error) {
	return setProviderIntentControl(ctx, providerFailedExemptControlFields, connectGroups, sharePercent)
}

// Turns the exemption off and reads it back (removeProviderIntentControl).
func RemoveProviderFailedExemptControl(ctx context.Context) (ProviderIntentControl, error) {
	return removeProviderIntentControl(ctx, providerFailedExemptControlFields)
}

// Reads a control's two fields.
func getProviderIntentControl(ctx context.Context, fields providerIntentControlFields) (control ProviderIntentControl, returnErr error) {
	readCtx, cancel := context.WithTimeout(ctx, providerFailedExemptControlTimeout)
	defer cancel()
	returnErr = server.RedisWithDeadline(readCtx, func(r server.RedisClient) error {
		values, err := r.HMGet(
			readCtx,
			connectMoveControlKey,
			fields.connectGroups,
			fields.share,
		).Result()
		if err != nil {
			return err
		}
		// a missing field is nil, and reads as empty
		connectGroups, _ := values[0].(string)
		share, _ := values[1].(string)
		control = parseProviderIntentControl(connectGroups, share)
		return nil
	}, server.OptRedisNoPreflight())
	if returnErr != nil {
		return ProviderIntentControl{}, returnErr
	}
	return
}

// Sets a control's two fields and reads them back; every other field of the hash is
// left as it is. Refuses values that would read as off, so a mistyped change
// never turns a control off by accident: removeProviderIntentControl does.
func setProviderIntentControl(ctx context.Context, fields providerIntentControlFields, connectGroups string, sharePercent int) (control ProviderIntentControl, returnErr error) {
	share := strconv.Itoa(sharePercent)
	if parseProviderIntentControl(connectGroups, share).SharePercent == 0 {
		return ProviderIntentControl{}, fmt.Errorf("connect groups %q with a share of %s%% allow none", connectGroups, share)
	}
	writeCtx, cancel := context.WithTimeout(ctx, providerFailedExemptControlTimeout)
	defer cancel()
	returnErr = SetConnectMoveControl(writeCtx, map[string]string{
		fields.connectGroups: connectGroups,
		fields.share:         share,
	})
	if returnErr != nil {
		return ProviderIntentControl{}, returnErr
	}
	return getProviderIntentControl(ctx, fields)
}

// Removes a control's two fields, which turns it off, and reads them back;
// every other field of the hash is left as it is.
func removeProviderIntentControl(ctx context.Context, fields providerIntentControlFields) (control ProviderIntentControl, returnErr error) {
	writeCtx, cancel := context.WithTimeout(ctx, providerFailedExemptControlTimeout)
	defer cancel()
	returnErr = server.RedisWithDeadline(writeCtx, func(r server.RedisClient) error {
		return r.HDel(
			writeCtx,
			connectMoveControlKey,
			fields.connectGroups,
			fields.share,
		).Err()
	}, server.OptRedisNoPreflight())
	if returnErr != nil {
		return ProviderIntentControl{}, returnErr
	}
	return getProviderIntentControl(ctx, fields)
}

// The control as ops read it.
func (self ProviderIntentControl) String() string {
	if self.SharePercent == 0 {
		return "off"
	}
	connectGroups := "all connect groups"
	if !self.AllConnectGroups {
		names := make([]string, 0, len(self.ConnectGroups))
		for name := range self.ConnectGroups {
			names = append(names, name)
		}
		slices.Sort(names)
		connectGroups = "connect groups " + strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s, %d%% of the address groups", connectGroups, self.SharePercent)
}
