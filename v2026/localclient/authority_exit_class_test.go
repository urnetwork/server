package localclient

import (
	"encoding/json"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// A residential-locked proxy's device discovers through its authority, which
// sets the lock on every request whatever the request carries: the device's
// windows cannot draw outside it, and a request cannot clear or change it.
// An authority without a lock passes requests through unchanged.
func TestAuthorityExitClassIsSetOnEveryDiscovery(t *testing.T) {
	plain := &Authority{}
	args := &model.FindProviders2Args{}
	plain.withExitClass(args)
	connect.AssertEqual(t, args.ExitClass, "")

	locked := &Authority{}
	locked.SetExitClass(model.ExitClassResidential)
	for _, requested := range []string{"", "something else"} {
		args := &model.FindProviders2Args{ExitClass: requested}
		locked.withExitClass(args)
		connect.AssertEqual(t, args.ExitClass, model.ExitClassResidential)
	}

	// the hosted request reaches the model through JSON (convert) and then
	// takes the lock, as Authority.FindProviders2 does
	request, err := convert[model.FindProviders2Args](&connect.FindProviders2Args{Count: 6})
	connect.AssertEqual(t, err, nil)
	locked.withExitClass(request)
	encoded, err := json.Marshal(request)
	connect.AssertEqual(t, err, nil)
	var decoded model.FindProviders2Args
	connect.AssertEqual(t, json.Unmarshal(encoded, &decoded), nil)
	connect.AssertEqual(t, decoded.ExitClass, model.ExitClassResidential)

	// an empty lock requires none
	locked.SetExitClass("")
	args = &model.FindProviders2Args{}
	locked.withExitClass(args)
	connect.AssertEqual(t, args.ExitClass, "")
}
