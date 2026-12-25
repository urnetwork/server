package model

import (
	"context"

	"github.com/urnetwork/server"
)

// What a network's storage with us costs it beyond its plan (owner decision 1341): the plan's storage takes no credit,
// and what lies above it is paid from the credit.
type NetworkStorageCredit struct {
	// a plan with storage runs now: Pro, a compute plan or a Team
	Paid bool
	// what is stored, and what of it takes no credit, -1 for no end
	StoredByteCount   int64
	IncludedByteCount int64
	// what the credit lacks for what is stored and added
	MissingNanoUsd int64
	// how many more bytes fit, those that take no credit among them
	RoomByteCount int64
}

// The credit addByteCount more bytes need. seatCount above zero judges the network as a Team of so many paid seats, for
// a purchase that is still to come.
//
// TODO site-private: the body (decision 1341). Until then nothing is paid and nothing is missing.
func ReadNetworkStorageCredit(ctx context.Context, networkId server.Id, addByteCount int64, seatCount int64) (*NetworkStorageCredit, error) {
	return &NetworkStorageCredit{}, nil
}
