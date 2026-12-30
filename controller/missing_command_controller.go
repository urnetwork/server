package controller

// POST /bash/missing-commands (sidecar DESIGN-COMPUTE §61.4, CO-235; test SHL-11): once a day a device whose
// person turned it on sends the names of the commands that scripts asked `ur bash` for and that it doesn't have, and
// how often. We count them by day, to know what to add.
//
// The request reads no credential, and nothing kept from it says who sent it: the caller's address is counted for the
// limit alone, by its peppered hash, apart from the names. A name can be private, such as a script's or a password
// pasted in the wrong place, so a device sends only names that are on the public list of known commands. We don't trust
// it to: a name that isn't on the list is counted as "other", and is neither stored, logged nor answered back.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar/knowncommands"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Tunables of the report.
type MissingCommandsSettings struct {
	// Names in one report. A report with more is refused. Positive.
	MaxNameCount int
	// The most one report adds to a name's count, and to that of "other", so that no caller outweighs the rest: a higher
	// count is taken as this one. Positive.
	MaxCount int64
	// The body's bytes, enough for MaxNameCount names. A longer one is refused with 413. Positive.
	MaxBodyByteCount int64
	// One caller address's reports in AddressLookback. A device sends one a day, and an address can stand for a whole
	// office. Positive.
	AddressLimit    int
	AddressLookback time.Duration
}

// A new instance on every call.
func DefaultMissingCommandsSettings() *MissingCommandsSettings {
	return &MissingCommandsSettings{
		MaxNameCount:     100,
		MaxCount:         1000,
		MaxBodyByteCount: 16 * 1024,
		AddressLimit:     100,
		AddressLookback:  24 * time.Hour,
	}
}

// The prefix of the report's IP rate-limit histories.
const missingCommandsRateLimitKeyPrefix = "missing_commands."

// Every malformed report's refusal. It says nothing of what the body held.
var errMissingCommandsMalformed = fmt.Errorf("%d Not a report of missing commands.", http.StatusBadRequest)

type MissingCommandCount struct {
	Name string `json:"name"`
	// at least 1
	Count int64 `json:"count"`
}

type MissingCommandsArgs struct {
	// each name once
	Commands []MissingCommandCount `json:"commands"`
	// how often scripts asked for a name that isn't on the public list
	Other int64 `json:"other"`
}

// Refuses a field that a report doesn't have, so that a device which sends more than it should is noticed. The error
// holds nothing of the body, since the router may log it.
func (self *MissingCommandsArgs) UnmarshalJSON(data []byte) error {
	type fields MissingCommandsArgs
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode((*fields)(self)); err != nil {
		return errMissingCommandsMalformed
	}
	return nil
}

type MissingCommandsResult struct {
}

// Takes one report.
func ReportMissingCommands(report *MissingCommandsArgs, clientSession *session.ClientSession) (*MissingCommandsResult, error) {
	// the list that ships with ur: a device with an older one sends "other" for a newer name
	return reportMissingCommands(report, clientSession, knowncommands.IsKnown, DefaultMissingCommandsSettings())
}

func reportMissingCommands(
	report *MissingCommandsArgs,
	clientSession *session.ClientSession,
	isKnown func(name string) bool,
	settings *MissingCommandsSettings,
) (*MissingCommandsResult, error) {
	if err := limitMissingCommands(clientSession, settings); err != nil {
		return nil, err
	}
	nameCounts, err := missingCommandCounts(report, isKnown, settings)
	if err != nil {
		return nil, err
	}
	model.AddMissingCommands(clientSession.Ctx, server.NowUtc(), nameCounts)
	return &MissingCommandsResult{}, nil
}

// Counts one report against the caller's address hash, and refuses past the limit. An address that can't be read counts
// as one caller for everybody without one, and a count that isn't kept refuses the report, which the device doesn't miss.
func limitMissingCommands(clientSession *session.ClientSession, settings *MissingCommandsSettings) error {
	rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
	if err != nil {
		rateLimitClient = server.NewStoredRateLimitClient([32]byte{})
	}
	_, allowed, err := server.CheckIpRateLimitAttempt(clientSession.Ctx, rateLimitClient, "", server.NowUtc(), server.IpRateLimitAttemptSettings{
		KeyPrefix:       missingCommandsRateLimitKeyPrefix,
		AddressLookback: settings.AddressLookback,
		// the history holds this attempt and refuses at its limit
		AddressLimit: settings.AddressLimit + 1,
		// with no identity there is no global history, though the settings still need its window and count
		GlobalLookback: settings.AddressLookback,
		GlobalLimit:    settings.AddressLimit + 1,
	})
	if err != nil {
		if glog.V(1) {
			glog.Infof("[bash]a report's count was not kept, so it is refused: %s\n", err)
		}
		return fmt.Errorf("%d Reports are not taken right now.", http.StatusServiceUnavailable)
	}
	if !allowed {
		return fmt.Errorf("%d Too many reports. Try again later.", http.StatusTooManyRequests)
	}
	return nil
}

// What a report adds to each name's count, "other" included. A malformed report adds nothing.
func missingCommandCounts(
	report *MissingCommandsArgs,
	isKnown func(name string) bool,
	settings *MissingCommandsSettings,
) (map[string]int64, error) {
	if settings.MaxNameCount < len(report.Commands) || report.Other < 0 {
		return nil, errMissingCommandsMalformed
	}
	names := map[string]bool{}
	nameCounts := map[string]int64{}
	other := min(report.Other, settings.MaxCount)
	for _, command := range report.Commands {
		if command.Name == "" || command.Count < 1 || names[command.Name] {
			return nil, errMissingCommandsMalformed
		}
		names[command.Name] = true
		count := min(command.Count, settings.MaxCount)
		if command.Name != model.MissingCommandOther && isKnown(command.Name) {
			nameCounts[command.Name] = count
		} else {
			other = min(other+count, settings.MaxCount)
		}
	}
	if 0 < other {
		nameCounts[model.MissingCommandOther] = other
	}
	return nameCounts, nil
}
