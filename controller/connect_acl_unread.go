package controller

// A network that keeps no policy passes the contract gate as it did before there was one, also while the gate can't tell
// (R-ACL-8; owner decision 1593). The gate refuses what it can't judge: with no heads snapshot any network might have a
// policy. So a process whose switch opened before its gate could load, or against a database without the tables, would
// refuse every customer's connection. Where the gate refuses for that alone (sidecar.AclContractVerdict.Unread), the one
// network's own head row is asked:
//
//	no head row    today's path. So it is for every network that never used Sidecar
//	no such table  the same: no network has a policy at api
//	a head row     refused, as the gate said: its policy stands and nobody here can read it
//	no answer      refused
//
// The answer that a network has none is kept for headlessKeepTimeout, so a process that waits for its gate reads one row
// for each network and not for each contract or peer list. A network whose first policy arrives in that time goes by it
// once the gate has loaded, or the time is up. A gate that has loaded never comes here for the networks it knows.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const (
	headlessKeepTimeout  = 30 * time.Second
	headlessKeepMaxCount = 100000
)

// The networks read to have no head row, and when.
type aclHeadlessNetworks struct {
	stateLock sync.Mutex
	readTimes map[server.Id]time.Time
}

var aclHeadless = &aclHeadlessNetworks{readTimes: map[server.Id]time.Time{}}

func (self *aclHeadlessNetworks) kept(networkId server.Id, now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	readTime, found := self.readTimes[networkId]
	return found && now.Before(readTime.Add(headlessKeepTimeout))
}

func (self *aclHeadlessNetworks) keep(networkId server.Id, now time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if headlessKeepMaxCount <= len(self.readTimes) {
		clear(self.readTimes)
	}
	self.readTimes[networkId] = now
}

// Whether the network has no head row, by its own row (the file header). False where it does not read.
func networkWithoutAclHead(ctx context.Context, networkId server.Id) bool {
	if !server.SidecarMg2Linked() {
		return true
	}
	now := time.Now()
	if aclHeadless.kept(networkId, now) {
		return true
	}
	headless := false
	if r := server.HandleError(func() {
		head, err := model.GetNetworkAclHead(ctx, networkId)
		headless = err == nil && head == nil || errors.Is(err, model.ErrNetworkAclHeadUnavailable)
	}); r != nil {
		glog.Infof("[acl]%s: its head row did not read: %v\n", networkId, r)
		return false
	}
	if headless {
		aclHeadless.keep(networkId, now)
	}
	return headless
}

// verdict, or today's path in its place where the gate refused for want of knowing and the source's network keeps no
// policy (the file header).
func contractAclUnread(
	ctx context.Context,
	config *server.SidecarConfig,
	clientId server.Id,
	destinationId server.Id,
	createContract *protocol.CreateContract,
	details *model.ProvideRelationshipDetails,
	verdict sidecar.AclContractVerdict,
) sidecar.AclContractVerdict {
	if !verdict.Unread() || details.SourceNetworkId == nil || !networkWithoutAclHead(ctx, *details.SourceNetworkId) {
		return verdict
	}
	request := contractAclRequest(config, clientId, destinationId, createContract, details)
	return sidecar.AclContractWithoutPolicy(&request)
}

// How the contract gate sees the network's peer lists now (§8.19): from memory, but for a network without a policy while
// the gate has no heads snapshot, whose lists go out whole as they did before the gate.
func NetworkPeerAclView(ctx context.Context, networkId server.Id) sidecar.AclPeerView {
	gate := ActiveAclContractGate()
	if gate == nil {
		return sidecar.AclPeerViewWithoutPolicy()
	}
	view := gate.PeerView(sidecar.Id(networkId))
	if view.Listing == sidecar.AclPeerListingUnavailable && !gate.Ready() && networkWithoutAclHead(ctx, networkId) {
		return sidecar.AclPeerViewWithoutPolicy()
	}
	return view
}
