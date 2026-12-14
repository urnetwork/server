//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-3's late tablet uses the deployed socket registry and verified
// configuration. The immutable object responder is the HOME-3 test fixture.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// An enrolled tablet discovers and reads from the same NAS registration that
// accepted the laptop's sealed object before the tablet existed.
func TestE2eUserHome3LateTabletDiscoversPrivateHolder(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the private tablet discovery fixture requires a namespace with only loopback up")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		settings.KeyResyncInterval = time.Second
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam-home-tablet", 3, nil)
		if err != nil {
			world.FailProgress(t, "admit the initial HOME-3 devices", err, nil)
		}
		if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("Sam's storage network must be on Community, got %s", tier)
		}
		laptop, phone, nas := network.Clients[0], network.Clients[1], network.Clients[2]
		material := configureUserHomeStore(ctx, t, world, network, laptop, phone, nas)
		nasIdentity, laptopIdentity := nas.Sidecar().Identity(), laptop.Sidecar().Identity()
		visits := make(chan *protocol.SocketTicket, 2)
		holder := startUserHome3LiveDiscoveryHolder(ctx, t, world, nas, laptopIdentity.ClientId, material.repoId, t.TempDir(), visits)
		defer holder.close(t)

		writer := newUserHomeStoreClient(laptop.Sidecar(), nasIdentity)
		defer writer.CloseIdleConnections()
		text := strings.Repeat("Sam's workshop plans were saved before this tablet was enrolled.\n", 40)
		object := sealUserHomeStoreObject(t, material.laptopKey, text)
		requireUserHomeStorePut(ctx, t, writer, object, http.StatusCreated)
		firstVisit := requireUserHome3StoreVisit(ctx, t, visits, laptopIdentity.ClientId)
		requireUserHomeStoreDisk(ctx, t, holder.store, object)

		tablet, name, nameToken, grantVersion := admitUserHome3Tablet(ctx, t, world, network, laptop, phone, nas, material.repoId)
		tabletIdentity := tablet.Sidecar().Identity()

		generation := material.laptopKey.Generation()
		if _, err := worldKeysAwaitGeneration(ctx, tablet, material.repoId, generation, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("wait for the tablet's reader key: %v", err)
		}
		tabletKey, err := tablet.Gkm.RepoKey(ctx, material.repoId, generation)
		if err != nil || tabletKey == nil || !bytes.Equal(tabletKey.Commitment(), material.laptopKey.Commitment()) {
			t.Fatalf("the tablet did not receive its own key for the pre-existing object: %v", err)
		}
		tabletTicketIds := make(chan []byte, 1)
		reader := &http.Client{Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				conn, err := dialUserHome3ListedStore(ctx, tablet.Sidecar(), name)
				if err != nil {
					return nil, err
				}
				ticket := conn.Ticket()
				if ticket == nil || !bytes.Equal(ticket.GetNetworkId(), nasIdentity.NetworkId.Bytes()) ||
					!bytes.Equal(ticket.GetListenerClientId(), nasIdentity.ClientId.Bytes()) ||
					!bytes.Equal(ticket.GetListenId(), firstVisit.GetListenId()) || !bytes.Equal(ticket.GetNameToken(), nameToken) {
					conn.Close()
					return nil, errors.New("the tablet's discovery did not select the original NAS registration")
				}
				if ticket.GetPolicyVersion() < grantVersion {
					conn.Close()
					return nil, fmt.Errorf("tablet ticket policy version %d precedes the signed grant at %d", ticket.GetPolicyVersion(), grantVersion)
				}
				select {
				case tabletTicketIds <- ticket.GetTicketId():
					return conn, nil
				default:
					conn.Close()
					return nil, errors.New("the tablet read opened a second socket")
				}
			},
		}}
		defer reader.CloseIdleConnections()
		sealed := requireUserHomeStoreGet(ctx, t, reader, object)
		requireUserHomeStoreContent(t, tabletKey, object, sealed, text)
		var tabletTicketId []byte
		select {
		case tabletTicketId = <-tabletTicketIds:
		default:
			t.Fatal("the tablet read completed without a verified socket ticket")
		}
		lastVisit := requireUserHome3StoreVisit(ctx, t, visits, tabletIdentity.ClientId)
		if !bytes.Equal(firstVisit.GetListenId(), lastVisit.GetListenId()) || bytes.Equal(firstVisit.GetTicketId(), lastVisit.GetTicketId()) {
			t.Fatal("the NAS did not verify a distinct tablet ticket on the original registration")
		}
		if !bytes.Equal(lastVisit.GetTicketId(), tabletTicketId) || !bytes.Equal(lastVisit.GetNameToken(), nameToken) {
			t.Fatal("the NAS did not verify the same ticket and listed name used by the tablet")
		}
		if lastVisit.GetPolicyVersion() < grantVersion {
			t.Fatalf("the NAS verified policy version %d, before the tablet's signed grant at %d", lastVisit.GetPolicyVersion(), grantVersion)
		}
		requireUserHomeStoreDisk(ctx, t, holder.store, object)
		t.Log("the newly admitted tablet unsealed the private socket listing, verified the NAS safety number, and opened the pre-enrollment segment on the same live registration")
	})
}

// Admits Sam's tablet normally. Its private socket stays denied until the signed
// grant, and its independent verified configuration names the same NAS.
func admitUserHome3Tablet(ctx context.Context, t testing.TB, world *World, network *WorldNetwork,
	laptop, phone, nas *sidecart3.T3Device, repoId sidecar.Id,
) (*sidecart3.T3Device, string, []byte, uint64) {
	t.Helper()
	laptopIdentity, nasIdentity := laptop.Sidecar().Identity(), nas.Sidecar().Identity()
	added, err := network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Count: 1, Name: "sam-tablet"})
	if err != nil {
		t.Fatalf("enroll the new tablet while the NAS serves: %v", err)
	}
	tablet := added[0]
	tabletIdentity := tablet.Sidecar().Identity()
	if tabletIdentity == nil || tablet.Sidecar().Admitted() || tabletIdentity.NetworkId != nasIdentity.NetworkId ||
		laptop.Follower().VerifiedState().SidecarRow(tabletIdentity.SidecarId) != nil {
		t.Fatal("the new tablet must start with its own enrolled identity and no signed admission")
	}
	if err := network.Admit(ctx, added); err != nil {
		t.Fatalf("approve the new tablet on Sam's verified config: %v", err)
	}
	if err := world.StartSockets(ctx, tablet); err != nil {
		t.Fatal(err)
	}
	if err := world.AwaitSockets(ctx, tablet, nil); err != nil {
		t.Fatal(err)
	}
	name, nameToken := discoverUserHome3StoreName(ctx, t, world, tablet)
	conn, err := tablet.Sidecar().Dial(ctx, name, nil)
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, sidecar.ErrSocketDenied) {
		t.Fatalf("dialing the listed name before the tablet's socket grant should be denied: %v", err)
	}

	if _, err := network.Grant(ctx, laptop, repoId, tabletIdentity.SidecarId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
		t.Fatalf("give the admitted tablet read access to the workshop repo: %v", err)
	}
	policy := fmt.Sprintf(`{"grants":[
		{"src":["sidecar:%s"],"dst":["sock:%s"],"allow":["listen"]},
		{"src":["sidecar:%s","sidecar:%s","sidecar:%s"],"dst":["sock:%s"],"allow":["dial"]}
	]}`, nasIdentity.SidecarId, userHomeStoreSocket, laptopIdentity.SidecarId, phone.Sidecar().Identity().SidecarId, tabletIdentity.SidecarId, userHomeStoreSocket)
	pin, err := world.SaveAclPolicy(ctx, network, laptop, policy)
	if err != nil || pin == nil {
		t.Fatalf("approve the tablet's socket grant while retaining the NAS listener: %v", err)
	}
	state := tablet.Follower().VerifiedState()
	if state == nil || !state.OnChain(pin) || !bytes.Equal(state.IdentityKey(tabletIdentity.SidecarId), tabletIdentity.IdentityPublicKey) {
		t.Fatal("the tablet did not verify its signed admission and the socket policy")
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	access := acl.EvsAccess(sidecar.AclSidecarSubject(tabletIdentity.SidecarId), repoId, sidecar.AclTokenAudienceEvs, time.Now())
	if !access.Rights.Has(sidecar.AclEvsRead) || access.Rights.Has(sidecar.AclEvsWrite) {
		t.Fatal("the tablet did not verify read-only access to the pre-existing workshop repo")
	}
	anchor, err := tablet.Sidecar().Anchor()
	if err != nil || anchor == nil {
		t.Fatalf("the admitted tablet does not have a verified anchor: %v", err)
	}
	nasNumber, err := nas.Sidecar().SafetyNumber()
	if err != nil {
		t.Fatal(err)
	}
	tabletNumber, err := userHomeHolderSafetyNumber(anchor.GenesisSha256, state.IdentityKey(nasIdentity.SidecarId))
	if err != nil || tabletNumber != nasNumber {
		t.Fatalf("the NAS safety number did not match the tablet's independent config: %v", err)
	}
	return tablet, name, nameToken, pin.GetVersion()
}

// Waits for the authorized application dial before any HTTP bytes are sent.
// A new signed base can briefly leave the socket policy waiting for its local installation.
func dialUserHome3ListedStore(ctx context.Context, device *sidecar.Sidecar, name string) (*sidecar.SocketConn, error) {
	wait, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	retryInterval := DefaultWorldTlsSettings().RetryInterval
	for {
		conn, err := device.Dial(wait, name, nil)
		if !errors.Is(err, sidecar.ErrSocketUnavailable) {
			return conn, err
		}
		retryAfter := retryInterval
		var refusal *sidecar.SocketCodeError
		if errors.As(err, &refusal) {
			retryAfter = max(retryAfter, refusal.RetryAfter)
		}
		select {
		case <-wait.Done():
			return nil, fmt.Errorf("the device could not dial the listed store after its signed socket grant: %w (last dial: %v)", wait.Err(), err)
		case <-time.After(retryAfter):
		}
	}
}

// Reads the device's own socket listing with its actual service token, then
// opens the blinded name with keys from its verified config.
func discoverUserHome3StoreName(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device) (string, []byte) {
	t.Helper()
	api := world.T3().Api()
	origin := api.ServiceOrigin("sockets")
	token, err := device.Sidecar().ServiceToken(ctx, origin, nil)
	if err != nil {
		t.Fatalf("get the device's own sockets service credential: %v", err)
	}
	ring := device.Sidecar().SocketKeyRing()
	if ring == nil {
		t.Fatal("the admitted device did not receive the socket key ring")
	}
	cursor := ""
	storeName := ""
	var storeNameToken []byte
	for range 8 {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/socket/list?cursor="+url.QueryEscape(cursor), nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := api.Transport().RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		listing := &sidecar.SocketListResult{}
		err = json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(listing)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || listing.Error != nil {
			t.Fatalf("the device could not list registered names: %s, %v, %v", response.Status, listing.Error, err)
		}
		for _, row := range listing.Names {
			if row == nil {
				continue
			}
			if row.Name == userHomeStoreSocket {
				t.Fatal("the registry listed the private application name in the clear")
			}
			if name, ok := ring.OpenName(row.NameToken, row.SealedName); ok && name == userHomeStoreSocket {
				storeName, storeNameToken = name, row.NameToken
			}
		}
		if listing.NextCursor == "" {
			if storeName == "" {
				t.Fatal("the device's socket listing did not contain the sealed store name")
			}
			return storeName, storeNameToken
		}
		cursor = listing.NextCursor
	}
	t.Fatal("the private fixture's socket listing exceeded eight pages")
	return "", nil
}

// Waits for the NAS's independently verified receipt for this actual dial.
func requireUserHome3StoreVisit(ctx context.Context, t testing.TB, visits <-chan *protocol.SocketTicket, clientId sidecar.Id) *protocol.SocketTicket {
	t.Helper()
	select {
	case ticket := <-visits:
		if !bytes.Equal(ticket.GetDialerClientId(), clientId.Bytes()) || len(ticket.GetListenId()) == 0 || len(ticket.GetTicketId()) == 0 {
			t.Fatal("the NAS's verified ticket did not name the expected new connection")
		}
		return ticket
	case <-ctx.Done():
		t.Fatalf("the NAS did not receive a verified socket ticket: %v", ctx.Err())
		return nil
	}
}

// Reuses the immutable disk handler with the normal listener's signed ticket.
// A newly authorized reader can join while the holder serves or after restart.
func startUserHome3LiveDiscoveryHolder(ctx context.Context, t testing.TB, world *World, nas *sidecart3.T3Device, writerId, repoId sidecar.Id,
	root string, visits chan<- *protocol.SocketTicket,
) *userHomeStoreHolder {
	t.Helper()
	keys := userHomeStoreTicketKeys(ctx, t, world)
	listener, err := world.Listen(ctx, nas, userHomeStoreSocket, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	identity := nas.Sidecar().Identity()
	holder := &userHomeStoreHolder{
		store: server.NewLocalBlobStore(root, userHomeStoreObjectPrefix),
		done:  make(chan struct{}),
	}
	staging := t.TempDir()
	holder.server = &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			socket, ok := conn.(*sidecar.SocketConn)
			if !ok {
				return ctx
			}
			ticket, err := sidecar.VerifySocketTicket(socket.SignedTicket(), keys, uint64(time.Now().UnixMilli()))
			if err != nil || ticket == nil || !bytes.Equal(ticket.GetNetworkId(), identity.NetworkId.Bytes()) ||
				!bytes.Equal(ticket.GetDialerNetworkId(), identity.NetworkId.Bytes()) || !bytes.Equal(ticket.GetListenerClientId(), identity.ClientId.Bytes()) {
				return ctx
			}
			return context.WithValue(ctx, userHomeStoreTicketKey{}, ticket)
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ticket, _ := r.Context().Value(userHomeStoreTicketKey{}).(*protocol.SocketTicket)
			if ticket == nil || r.Method == http.MethodPut && !bytes.Equal(ticket.GetDialerClientId(), writerId.Bytes()) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			select {
			case visits <- ticket:
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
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
