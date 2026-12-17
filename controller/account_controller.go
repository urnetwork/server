package controller

import (
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

type ChangeNetworkNameArgs struct {
	NetworkName string `json:"network_name"`
	NewName     string `json:"new_name"`
}

type ChangeNetworkNameError struct {
	Message string `json:"message"`
}

type ChangeNetworkNameResult struct {
	NetworkName string                  `json:"network_name"`
	Error       *ChangeNetworkNameError `json:"error,omitempty"`
}

type ClaimNetworkNameArgs = ChangeNetworkNameArgs
type ClaimNetworkNameError = ChangeNetworkNameError
type ClaimNetworkNameResult = ChangeNetworkNameResult

func ChangeNetworkName(
	args ChangeNetworkNameArgs,
	session *session.ClientSession,
) (*ChangeNetworkNameResult, error) {
	return changeNetworkName(args, session, false)
}

func ClaimNetworkName(
	args ClaimNetworkNameArgs,
	session *session.ClientSession,
) (*ClaimNetworkNameResult, error) {
	return changeNetworkName(args, session, true)
}

// Sets the name of the session's network, through the rename every rename
// route shares (model.NetworkUpdate, over §7.12's model.RenameNetwork): a
// verified identity bound, the network's owner or a team Admin renaming, the
// name free and out of its reclaim cooldown, no other network's name within
// one edit of it, one of the day's attempts spent, and the old name held in
// its cooldown. A claim spends the claim budget, a change the change budget.
// A name the network already has is no change and succeeds. The name is read
// from network_name, or new_name.
func changeNetworkName(
	args ChangeNetworkNameArgs,
	session *session.ClientSession,
	claim bool,
) (*ChangeNetworkNameResult, error) {
	name := args.NetworkName
	if name == "" {
		name = args.NewName
	}
	result, err := model.NetworkUpdate(
		model.NetworkUpdateArgs{
			NetworkName: name,
			Claim:       claim,
		},
		session,
	)
	if err != nil {
		return nil, err
	}
	if result.Error != nil {
		return &ChangeNetworkNameResult{
			Error: &ChangeNetworkNameError{
				Message: result.Error.Message,
			},
		}, nil
	}
	return &ChangeNetworkNameResult{
		NetworkName: result.NetworkName,
	}, nil
}
