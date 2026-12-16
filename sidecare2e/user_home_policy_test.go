//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-10 runs the signed policy and socket transport in the private hosted
// world. The NAS's immutable object handler evaluates that same verified repo
// policy independently, before accessing its own disk.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The independent NAS checks a read-only guest that can still reach it. A
// signed narrowing closes that path, and removing the tablet retires its client.
func TestE2eUserHome10PrivateHolderPolicy(t *testing.T) {
	runUserHome10PrivateHolderPolicy(t, false, nil)
}

// Runs the existing narrowing and retirement sequence. The exact scenario
// keeps an independently admitted reader for the signed continuation.
func runUserHome10PrivateHolderPolicy(t *testing.T, withSignedContinuation bool, stock *userHome10StockRun) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the private holder policy scenario needs a namespace with only loopback up")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		settings.KeyResyncInterval = time.Second
		deviceCount := 4
		if withSignedContinuation {
			deviceCount++
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		}
		world := NewWorld(t, settings)
		defer world.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) { stock.storeFaults.Add(1) })
		}
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam-holder-policy", deviceCount, nil)
		if err != nil {
			world.FailProgress(t, "admit the private holder and its clients", err, nil)
		}
		if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("the policy scenario must use the free tier, got %s", tier)
		}
		laptop, tablet, nas, guest := network.Clients[0], network.Clients[1], network.Clients[2], network.Clients[3]
		guestIdentity := guest.Sidecar().Identity()
		tabletIdentity := tablet.Sidecar().Identity()
		if guestIdentity == nil || tabletIdentity == nil || guestIdentity.SidecarId == tabletIdentity.SidecarId {
			t.Fatal("the guest and tablet do not have independent signed identities")
		}
		nasIdentity := nas.Sidecar().Identity()
		guestId, tabletId, nasId := guestIdentity.SidecarId, tabletIdentity.SidecarId, nasIdentity.SidecarId
		api := world.T3().Api()
		guestBearer, tabletBearer := guest.Bearer(), tablet.Bearer()
		material := configureUserHomeStore(ctx, t, world, network, laptop, tablet, nas)
		var survivor *sidecart3.T3Device
		holderClients := []*sidecart3.T3Device{laptop, guest, tablet}
		if withSignedContinuation {
			survivor = network.Clients[4]
			identity := survivor.Sidecar().Identity()
			if identity == nil || identity.SidecarId == guestId || identity.SidecarId == tabletId || identity.SidecarId == laptop.Sidecar().Identity().SidecarId {
				t.Fatal("the surviving reader must have its own admitted device identity")
			}
			if _, err := network.Grant(ctx, laptop, material.repoId, identity.SidecarId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
				t.Fatalf("file the surviving phone's read-only repo grant: %v", err)
			}
			holderClients = append(holderClients, survivor)
		}
		if _, err := network.Grant(ctx, laptop, material.repoId, guestId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
			t.Fatalf("file the guest's read-only repo grant: %v", err)
		}
		initial := pushUserHome10SocketPolicy(ctx, t, world, network, laptop, tablet, nas, survivor, guestId, true)
		if survivor != nil {
			identity := survivor.Sidecar().Identity()
			awaitUserHome10Policy(ctx, t, survivor, initial, nasId, identity.SidecarId, material.repoId, userHome10Rights{dial: true, read: true})
			t.Log("the surviving phone installed the signed private socket policy and verified its read-only grant")
			if err := world.StartSockets(ctx, survivor); err != nil {
				t.Fatal(err)
			}
			if err := world.AwaitSockets(ctx, survivor, nil); err != nil {
				t.Fatal(err)
			}
		}
		generation := material.laptopKey.Generation()
		if _, err := worldKeysAwaitGeneration(ctx, guest, material.repoId, generation, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("wait for the guest's private reader access: %v", err)
		}
		guestKey, err := guest.Gkm.RepoKey(ctx, material.repoId, generation)
		if err != nil || guestKey == nil || !bytes.Equal(guestKey.Commitment(), material.laptopKey.Commitment()) {
			t.Fatalf("the guest did not receive its own approved reader generation: %v", err)
		}
		if err := world.StartSockets(ctx, guest); err != nil {
			t.Fatal(err)
		}
		if err := world.AwaitSockets(ctx, guest, nil); err != nil {
			t.Fatal(err)
		}
		if listener, err := guest.Sidecar().Listen(ctx, userHomeStoreSocket, nil); !errors.Is(err, sidecar.ErrSocketDenied) {
			if listener != nil {
				listener.Close()
			}
			t.Fatalf("the guest's dial grant did not refuse its attempt to listen: %v", err)
		}

		holder := startUserHome10PolicyHolder(ctx, t, world, nas, material.repoId, holderClients...)
		defer holder.close(t)
		uploader := newUserHomeStoreClient(laptop.Sidecar(), nasIdentity)
		defer uploader.CloseIdleConnections()
		tabletReader := newUserHomeStoreClient(tablet.Sidecar(), nasIdentity)
		defer tabletReader.CloseIdleConnections()
		text := strings.Repeat("Sam's private workshop checklist for the read-only guest.\n", 24)
		object := sealUserHomeStoreObject(t, material.laptopKey, text)
		other := sealUserHomeStoreObject(t, material.laptopKey, strings.Repeat("A different valid checkpoint for the write refusal.\n", 24))
		requireUserHomeStorePut(ctx, t, uploader, object, http.StatusCreated)
		requireUserHomeStoreContent(t, material.phoneKey, object, requireUserHomeStoreGet(ctx, t, tabletReader, object), text)

		conn, err := guest.Sidecar().Dial(ctx, userHomeStoreSocket, nil)
		if err != nil {
			t.Fatalf("open the guest's permitted connection to the NAS: %v", err)
		}
		defer conn.Close()
		ticket := conn.Ticket()
		if ticket == nil || !bytes.Equal(ticket.GetListenerClientId(), nasIdentity.ClientId.Bytes()) || len(ticket.GetNameToken()) == 0 {
			t.Fatal("the guest's stream did not identify the admitted NAS and socket")
		}
		reader := bufio.NewReader(conn)
		guestRights := userHome10Rights{dial: true, read: true}
		awaitUserHome10Policy(ctx, t, guest, initial, nasId, guestId, material.repoId, guestRights)
		nasPolicy := awaitUserHome10Policy(ctx, t, nas, initial, nasId, guestId, material.repoId, guestRights)
		inbound := &sidecar.AclInbound{Source: sidecar.AclSidecarSubject(guestId), SocketName: userHomeStoreSocket, NameToken: ticket.GetNameToken()}
		if !nasPolicy.AllowInbound(inbound, time.Now()).Allowed {
			t.Fatal("the NAS's installed socket policy refused the expected guest candidate")
		}
		read := requestUserHome10Object(ctx, t, conn, reader, http.MethodGet, object, http.StatusOK)
		requireUserHomeStoreContent(t, guestKey, object, read, text)
		requestUserHome10Object(ctx, t, conn, reader, http.MethodPut, other, http.StatusForbidden)
		requireUserHomeStoreDisk(ctx, t, holder.store, object)
		requireUserLife4Identity(ctx, t, api, guestId, guestBearer, true)

		// Keep the transport grant while removing read access. The next request
		// reaches this same stream and the NAS answers using the new repo policy.
		readRemoved, err := network.FileStatement(ctx, laptop, bridge.SignedType_SIGNED_REPO_REVOKE, &protocol.RepoRevoke{
			RepoId: material.repoId.Bytes(), Subject: guestId.Bytes(),
		})
		if err != nil {
			t.Fatalf("sign the removal of the guest's repo grant: %v", err)
		}
		transportOnly := userHome10Rights{dial: true}
		awaitUserHome10Policy(ctx, t, guest, readRemoved, nasId, guestId, material.repoId, transportOnly)
		nasPolicy = awaitUserHome10Policy(ctx, t, nas, readRemoved, nasId, guestId, material.repoId, transportOnly)
		if !nasPolicy.AllowInbound(inbound, time.Now()).Allowed {
			t.Fatal("the NAS lost the guest's separate socket grant during the repo narrowing")
		}
		requestUserHome10Object(ctx, t, conn, reader, http.MethodGet, object, http.StatusForbidden)
		requireUserLife4Identity(ctx, t, api, guestId, guestBearer, true)
		requireUserHomeStoreContent(t, material.laptopKey, object, requireUserHomeStoreGet(ctx, t, uploader, object), text)
		t.Log("the NAS refused the guest's write and later its read on the same admitted socket. The owner's read and the guest's API standing continued")

		socketRemoved := pushUserHome10SocketPolicy(ctx, t, world, network, laptop, tablet, nas, survivor, guestId, false)
		awaitUserHome10Policy(ctx, t, guest, socketRemoved, nasId, guestId, material.repoId, userHome10Rights{})
		nasPolicy = awaitUserHome10Policy(ctx, t, nas, socketRemoved, nasId, guestId, material.repoId, userHome10Rights{})
		if nasPolicy.AllowInbound(inbound, time.Now()).Allowed {
			t.Fatal("the holder's local socket policy still accepted the previously allowed guest")
		}
		requireUserHome10Reset(ctx, t, conn, reader)
		requireUserHome10DialRefused(ctx, t, guest, false)
		requireUserLife4Identity(ctx, t, api, guestId, guestBearer, true)
		awaitUserHome10Policy(ctx, t, tablet, socketRemoved, nasId, tabletId, material.repoId, userHome10Rights{dial: true, read: true, write: true})
		revalidatedReader := newUserHome10RevalidatedStoreClient(tablet.Sidecar(), nasIdentity, holder.done, ticket, socketRemoved.GetVersion())
		defer revalidatedReader.CloseIdleConnections()
		requireUserHomeStoreContent(t, material.phoneKey, object, requireUserHomeStoreGet(ctx, t, revalidatedReader, object), text)
		t.Log("the narrower socket document reset the guest's existing stream and refused a fresh dial while the tablet still read the NAS")

		var tabletKey *sidecar.EvsRepoKey
		if survivor != nil {
			tabletKey, err = tablet.Gkm.CurrentRepoKey(ctx, material.repoId)
			if err != nil || tabletKey == nil || tabletKey.GroupId() != material.laptopKey.GroupId() {
				t.Fatalf("retain the tablet's legitimately held generation before normal device removal: %v", err)
			}
		}
		// Removing a client at the API is independent of filing its signed
		// device revoke. Observe the former before changing the local log.
		removeUserHome10Client(ctx, t, world, network, tabletIdentity, tabletBearer)
		state := nas.Follower().VerifiedState()
		if state == nil || state.SidecarRow(tabletId) == nil || state.SidecarRow(tabletId).GetRevokedAt() != 0 {
			t.Fatal("the API retirement witness must precede the signed device revoke")
		}
		requireUserHome10DialRefused(ctx, t, tablet, true)
		network.Retire(tablet)
		revoked, err := network.FileStatement(ctx, laptop, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: tabletId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		})
		if err != nil {
			t.Fatalf("file the tablet's signed local revocation: %v", err)
		}
		for _, observer := range []*sidecart3.T3Device{nas, laptop, guest} {
			policy := awaitUserHome10Policy(ctx, t, observer, revoked, nasId, tabletId, material.repoId, userHome10Rights{})
			row := observer.Follower().VerifiedState().SidecarRow(tabletId)
			access := policy.State().EvsAccess(sidecar.AclSidecarSubject(tabletId), material.repoId, sidecar.AclTokenAudienceEvs, time.Now())
			if row == nil || row.GetRevokedAt() != revoked.GetVersion() || access.Reason != sidecar.AclReasonRevoked {
				t.Fatal("a separate device did not verify the tablet's signed revocation and local refusal")
			}
		}
		requireUserLife4Identity(ctx, t, api, tabletId, tabletBearer, false)
		requireUserHomeStoreContent(t, material.laptopKey, object, requireUserHomeStoreGet(ctx, t, uploader, object), text)
		requireUserHomeStoreDisk(ctx, t, holder.store, object)
		t.Log("the API retired only the tablet before the signed removal reached the devices. The authorized laptop still read the unchanged sealed object")
		if survivor != nil {
			requireUserHome10SignedContinuation(ctx, t, world, laptop, nas, survivor, holder, object, text, material.laptopKey, tabletKey, revoked, stock)
		}
	})
}

// Applies the same confirmed document and test operations as the stock ACL CLI.
func pushUserHome10SocketPolicy(ctx context.Context, t testing.TB, world *World, network *WorldNetwork,
	laptop, tablet, nas, survivor *sidecart3.T3Device, guestId sidecar.Id, guestDial bool,
) *bridge.AuthPin {
	t.Helper()
	laptopSubject := "sidecar:" + laptop.Sidecar().Identity().SidecarId.String()
	tabletSubject := "sidecar:" + tablet.Sidecar().Identity().SidecarId.String()
	nasSubject := "sidecar:" + nas.Sidecar().Identity().SidecarId.String()
	guestSubject := "sidecar:" + guestId.String()
	resource := "sock:" + userHomeStoreSocket
	dialers := []string{laptopSubject, tabletSubject}
	guestTest := map[string]any{"src": guestSubject, "deny": []string{resource + "#listen", resource + "#dial"}}
	if guestDial {
		dialers = append(dialers, guestSubject)
		guestTest["accept"] = []string{resource + "#dial"}
		guestTest["deny"] = []string{resource + "#listen"}
	}
	policyTests := []map[string]any{
		{"src": nasSubject, "accept": []string{resource + "#listen"}},
		{"src": laptopSubject, "accept": []string{resource + "#dial"}},
		{"src": tabletSubject, "accept": []string{resource + "#dial"}},
		guestTest,
	}
	checkCount := 5
	if survivor != nil {
		subject := "sidecar:" + survivor.Sidecar().Identity().SidecarId.String()
		dialers = append(dialers, subject)
		policyTests = append(policyTests, map[string]any{
			"src": subject, "accept": []string{resource + "#dial"}, "deny": []string{resource + "#listen"},
		})
		checkCount += 2
	}
	source, err := json.Marshal(map[string]any{
		"grants": []map[string][]string{
			{"src": {nasSubject}, "dst": {resource}, "allow": {"listen"}},
			{"src": dialers, "dst": {resource}, "allow": {"dial"}},
		},
		"tests": policyTests,
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := laptop.Sidecar().TestAclPolicy(ctx, source)
	if err != nil || report == nil || report.DocumentAlone || report.TestCount != len(policyTests) || report.CheckCount != checkCount || !report.Passed() {
		t.Fatalf("the candidate ACL did not pass its authorized and prohibited cases over the verified config: %v", err)
	}
	pin, err := world.SaveAclPolicy(ctx, network, laptop, string(source))
	if err != nil || pin == nil {
		t.Fatalf("apply the confirmed signed socket policy: %v", err)
	}
	return pin
}

// The small matrix is independently evaluated from each device's installed ACL.
type userHome10Rights struct {
	dial  bool
	read  bool
	write bool
}

// Waits for the signed entry and its private socket details. The unchanged
// NAS listener rule is a positive check independent of the tested subject.
func awaitUserHome10Policy(ctx context.Context, t testing.TB, device *sidecart3.T3Device, pin *bridge.AuthPin,
	nasId, subjectId, repoId sidecar.Id, want userHome10Rights,
) *sidecar.AclEngine {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	follower := device.Follower()
	nasSubject, subject := sidecar.AclSidecarSubject(nasId), sidecar.AclSidecarSubject(subjectId)
	resource := sidecar.AclResource{Kind: sidecar.AclResourceSocket, Name: userHomeStoreSocket}
	var installedVersion uint64
	var listenCheck sidecar.AclCheck
	for {
		engine, client := follower.StandingPolicy()
		if engine != nil && client != nil {
			verified, acl := client.State(), engine.State()
			if acl != nil {
				installedVersion = acl.Pin().GetVersion()
			}
			if verified != nil && acl != nil && installedVersion >= pin.GetVersion() && verified.OnChain(pin) && verified.OnChain(acl.Pin()) {
				now := time.Now()
				// ACL rows can reach this pin while the encrypted document is
				// still compiling. Its listener check requires the local rule.
				listenCheck = engine.Check(nasSubject, protocol.AclAction_ACL_ACTION_LISTEN, resource, now)
				if listenCheck.Allowed && len(listenCheck.GrantId) != 0 {
					dial := engine.Check(subject, protocol.AclAction_ACL_ACTION_DIAL, resource, now)
					access := acl.EvsAccess(subject, repoId, sidecar.AclTokenAudienceEvs, now)
					if engine.State() == acl {
						got := userHome10Rights{dial: dial.Allowed, read: access.Rights.Has(sidecar.AclEvsRead), write: access.Rights.Has(sidecar.AclEvsWrite)}
						if got != want {
							t.Fatalf("%s's installed signed policy at %d: got %+v, want %+v (dial reason %v)", device.Name, installedVersion, got, want, dial.Reason)
						}
						return engine
					}
				}
			}
		}
		select {
		case <-wait.Done():
			t.Fatalf("%s did not install the signed private socket policy at %d (installed at %d, NAS listener check %v): %v",
				device.Name, pin.GetVersion(), installedVersion, listenCheck.Reason, wait.Err())
		case <-poll.C:
		}
	}
}

// A NAS request takes its peer from the verified connection, never its headers.
type userHome10PeerKey struct{}

// Uses HOME-3's immutable disk handler behind a per-call check of the NAS's
// actual installed ACL. An established session cannot retain old repo rights.
func startUserHome10PolicyHolder(ctx context.Context, t testing.TB, world *World, nas *sidecart3.T3Device, repoId sidecar.Id,
	devices ...*sidecart3.T3Device,
) *userHomeStoreHolder {
	t.Helper()
	keys := userHomeStoreTicketKeys(ctx, t, world)
	listener, err := world.Listen(ctx, nas, userHomeStoreSocket, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	nasIdentity := nas.Sidecar().Identity()
	peers := map[sidecar.Id]sidecar.Id{}
	for _, device := range devices {
		identity := device.Sidecar().Identity()
		peers[identity.ClientId] = identity.SidecarId
	}
	holder := &userHomeStoreHolder{
		store: server.NewLocalBlobStore(t.TempDir(), userHomeStoreObjectPrefix),
		done:  make(chan struct{}),
	}
	staging := t.TempDir()
	follower := nas.Follower()
	holder.server = &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			socket, ok := conn.(*sidecar.SocketConn)
			if !ok {
				return ctx
			}
			ticket, err := sidecar.VerifySocketTicket(socket.SignedTicket(), keys, uint64(time.Now().UnixMilli()))
			if err != nil || ticket == nil || !bytes.Equal(ticket.GetNetworkId(), nasIdentity.NetworkId.Bytes()) ||
				!bytes.Equal(ticket.GetDialerNetworkId(), nasIdentity.NetworkId.Bytes()) ||
				!bytes.Equal(ticket.GetListenerClientId(), nasIdentity.ClientId.Bytes()) {
				return ctx
			}
			clientId, err := sidecar.IdFromBytes(ticket.GetDialerClientId())
			peerId, known := peers[clientId]
			if err != nil || !known || len(ticket.GetDialerSidecarId()) != 0 && !bytes.Equal(ticket.GetDialerSidecarId(), peerId.Bytes()) {
				return ctx
			}
			return context.WithValue(ctx, userHome10PeerKey{}, peerId)
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			peerId, known := r.Context().Value(userHome10PeerKey{}).(sidecar.Id)
			engine, _ := follower.StandingPolicy()
			if !known || engine == nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			acl := engine.State()
			if acl == nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			var right sidecar.AclEvsRights
			switch r.Method {
			case http.MethodGet:
				right = sidecar.AclEvsRead
			case http.MethodPut:
				right = sidecar.AclEvsWrite
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			access := acl.EvsAccess(sidecar.AclSidecarSubject(peerId), repoId, sidecar.AclTokenAudienceEvs, time.Now())
			if !access.Rights.Has(right) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			holder.serveObject(w, r, repoId, staging)
		}),
	}
	go func() {
		holder.serveErr = holder.server.Serve(listener)
		close(holder.done)
	}()
	return holder
}

// The original private listener's server has returned and can no longer carry the read.
var errUserHome10HolderEnded = errors.New("the original private NAS listener ended")

// The verified new policy can reach a device before the original blinded listener's
// registration returns. The authenticated connection that succeeds carries the GET.
func newUserHome10RevalidatedStoreClient(tablet *sidecar.Sidecar, nas *sidecar.SidecarIdentity, holderDone <-chan struct{},
	original *protocol.SocketTicket, minimumPolicyVersion uint64,
) *http.Client {
	client := newUserHomeStoreClient(tablet, nas)
	transport := client.Transport.(*http.Transport)
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		wait, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		poll := time.NewTicker(DefaultWorldTlsSettings().RetryInterval)
		defer poll.Stop()
		conn, err := awaitUserHome10StoreDial(wait, holderDone, poll.C, func() (net.Conn, error) {
			return dial(wait, network, address)
		})
		if err != nil {
			return nil, err
		}
		socket, ok := conn.(*sidecar.SocketConn)
		if !ok {
			conn.Close()
			return nil, errors.New("the tablet did not receive an authenticated NAS socket")
		}
		ticket := socket.Ticket()
		if !bytes.Equal(ticket.GetListenId(), original.GetListenId()) || !bytes.Equal(ticket.GetNameToken(), original.GetNameToken()) ||
			ticket.GetPolicyVersion() < minimumPolicyVersion {
			conn.Close()
			return nil, fmt.Errorf("the tablet did not reach the original NAS registration at policy %d or later", minimumPolicyVersion)
		}
		return conn, nil
	}
	return client
}

// Waits only on a missing listener before a connection is handed to HTTP.
func awaitUserHome10StoreDial(ctx context.Context, holderDone <-chan struct{}, retry <-chan time.Time, dial func() (net.Conn, error)) (net.Conn, error) {
	for {
		select {
		case <-holderDone:
			return nil, errUserHome10HolderEnded
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		conn, err := dial()
		if !errors.Is(err, sidecar.ErrSocketNoListener) {
			return conn, err
		}
		select {
		case <-holderDone:
			return nil, errUserHome10HolderEnded
		case <-ctx.Done():
			return nil, errors.Join(err, ctx.Err())
		case <-retry:
		}
	}
}

// Requests a normal fixture object on the caller's already authenticated socket.
func requestUserHome10Object(ctx context.Context, t testing.TB, conn *sidecar.SocketConn, reader *bufio.Reader,
	method string, object *userHomeStoreObject, status int,
) []byte {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	deadline, _ := step.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	defer conn.SetDeadline(time.Time{})
	var body io.Reader
	if method == http.MethodPut {
		body = bytes.NewReader(object.sealed)
	}
	request, err := http.NewRequestWithContext(step, method, "http://nas.invalid/objects/"+hex.EncodeToString(object.id[:]), body)
	if err != nil {
		t.Fatal(err)
	}
	if err := request.Write(conn); err != nil {
		t.Fatalf("send the authorized fixture request on the existing socket: %v", err)
	}
	reply, err := http.ReadResponse(reader, request)
	if err != nil {
		t.Fatalf("read the holder's verdict on the existing socket: %v", err)
	}
	defer reply.Body.Close()
	data, err := io.ReadAll(io.LimitReader(reply.Body, int64(len(object.sealed))+1))
	if err != nil || reply.Close || reply.StatusCode != status || status == http.StatusForbidden && len(data) != 0 {
		t.Fatalf("the holder's %s returned HTTP %d and %d bytes, want HTTP %d: %v", method, reply.StatusCode, len(data), status, err)
	}
	return data
}

// Requires the documented socket reset when the installed policy withdraws reach.
func requireUserHome10Reset(ctx context.Context, t testing.TB, conn *sidecar.SocketConn, reader *bufio.Reader) {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	deadline, _ := step.Deadline()
	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	count, err := reader.Read(make([]byte, 1))
	var reset *sidecar.SocketCodeError
	if count != 0 || !errors.Is(err, sidecar.ErrSocketReset) || !errors.As(err, &reset) || reset.ResetCode != protocol.StreamResetCode_RST_REVOKED {
		t.Fatalf("the narrower socket policy did not reset the existing stream as revoked: %v", err)
	}
}

// A new dial must be refused while an independent device still reaches the NAS.
func requireUserHome10DialRefused(ctx context.Context, t testing.TB, device *sidecart3.T3Device, retiredClient bool) {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := device.Sidecar().Dial(step, userHomeStoreSocket, nil)
	if conn != nil {
		conn.Close()
		t.Fatal("the narrowed or retired device opened a new socket")
	}
	if step.Err() != nil || !(errors.Is(err, sidecar.ErrSocketDenied) || errors.Is(err, sidecar.ErrSocketNoListener) ||
		retiredClient && errors.Is(err, sidecar.ErrSocketUnavailable)) {
		t.Fatalf("the new dial did not receive a definitive socket refusal: %v", err)
	}
}

// Calls the ordinary owner API and witnesses its separate live-client fence.
func removeUserHome10Client(ctx context.Context, t testing.TB, world *World, network *WorldNetwork,
	identity *sidecar.SidecarIdentity, oldBearer string,
) {
	t.Helper()
	claims, err := session.ParseByJwt(ctx, strings.TrimPrefix(oldBearer, "Bearer "))
	if err != nil || claims == nil || claims.ClientId == nil || *claims.ClientId != server.Id(identity.ClientId) || claims.IssuedAt == nil {
		t.Fatalf("read the tablet's actual issued credential: %v", err)
	}
	root := session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign()
	api := world.T3().Api()
	status, body, err := api.Call(ctx, http.MethodPost, "/network/remove-client", "Bearer "+root,
		&model.RemoveNetworkClientArgs{ClientId: server.Id(identity.ClientId)})
	var result model.RemoveNetworkClientResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &result) != nil || result.Error != nil {
		t.Fatalf("the owner's remove-client request was refused: HTTP %d, %v", status, err)
	}
	if model.GetNetworkClient(ctx, server.Id(identity.ClientId)) != nil {
		t.Fatal("the acknowledged device removal left the tablet's client active")
	}
	revoked, err := world.revocations().Revocation(ctx, sidecar.Id(network.NetworkId), sidecar.RevocationKindClient, identity.ClientId)
	if err != nil || revoked == nil || !revoked.Voids(claims.IssuedAt.Time) {
		t.Fatalf("the API did not persist a revocation of the tablet's issued client: %v", err)
	}
	requireUserLife4Identity(ctx, t, api, identity.SidecarId, oldBearer, false)
}
