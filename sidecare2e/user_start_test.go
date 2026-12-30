//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// START-1 as Dana lives it, on every variant that has a first phone (user_start_phone_test.go).
func TestE2eUserStart1(t *testing.T) {
	runUserStart1(t, newUserVariantRun(t, "START-1", userVariantHosted, userVariantIsland))
}

// START-2 as Dana lives it: on hosted her phone is the network's first device (user_start_laptop_test.go), and on store
// her NAS holds the network (user_start_store_test.go).
func TestE2eUserStart2(t *testing.T) {
	run := newUserVariantRun(t, "START-2", userVariantHosted, userVariantStore)
	if run.Variant == userVariantStore {
		runUserStart2Store(t, run)
		return
	}
	runUserStart2Hosted(t, run)
}

// The only signup substitute is delivery of the live verification message.
type userStart1SignupMailbox struct {
	networkName string
	address     string
	// what Dana signs in with again on another device
	password string
	codes    chan string
}

func newUserStart1SignupMailbox(t testing.TB) *userStart1SignupMailbox {
	t.Helper()
	// an id's random end: its first digits are the time, and two accounts signed up a few seconds apart then differed in
	// one digit now and then, which sign-up refuses as a name that could pass for another network's
	name := "dana" + strings.ReplaceAll(server.NewId().String(), "-", "")[20:]
	mailbox := &userStart1SignupMailbox{networkName: name, address: name + "@signup.example", password: "Da3!" + rand.Text(), codes: make(chan string, 1)}
	previous := controller.GetAWSMessageSender()
	controller.SetMessageSender(mailbox)
	t.Cleanup(func() { controller.SetMessageSender(previous) })
	return mailbox
}

func (self *userStart1SignupMailbox) SendAccountMessageTemplate(recipient string, template controller.Template, _ ...any) error {
	if recipient != self.address {
		return errors.New("the fixture mailbox has only the new account")
	}
	if verification, ok := template.(*controller.AuthVerifyTemplate); ok {
		select {
		case self.codes <- verification.VerifyCode:
		default:
			return errors.New("a second signup verification reached the fixture mailbox")
		}
	}
	return nil
}

func signUpUserStart1(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace,
	mailbox *userStart1SignupMailbox,
) (*sidecart3.T3Network, string) {
	t.Helper()
	api := space.GetApi()
	signupCallback, signupResults := connect.NewBlockingApiCallback[*sdk.NetworkCreateResult](ctx)
	api.NetworkCreate(&sdk.NetworkCreateArgs{
		UserName: "Dana", NetworkName: mailbox.networkName, UserAuth: mailbox.address,
		Password: mailbox.password, Terms: true, VerifyOtpNumeric: true, ProductUpdatesOptOut: true,
	}, signupCallback)
	var signup *sdk.NetworkCreateResult
	select {
	case reply := <-signupResults:
		if reply.Error != nil {
			var status *connect.HttpStatusError
			if errors.As(reply.Error, &status) {
				t.Fatalf("the SDK signup was refused with status %d", status.StatusCode)
			}
			t.Fatalf("the SDK signup request failed (error type %T)", reply.Error)
		}
		signup = reply.Result
	case <-ctx.Done():
		t.Fatalf("wait for the SDK signup: %v", ctx.Err())
	}
	if signup == nil || signup.Error != nil || signup.Network == nil || signup.Network.NetworkId == nil ||
		signup.Network.NetworkName != mailbox.networkName || signup.Network.ByJwt != "" ||
		signup.VerificationRequired == nil || signup.VerificationRequired.UserAuth != mailbox.address ||
		signup.VerificationRequired.SendError != nil {
		t.Fatal("the new account did not wait for its privately delivered verification")
	}
	var code string
	select {
	case code = <-mailbox.codes:
		if code == "" {
			t.Fatal("the verification delivery contained no code")
		}
	case <-ctx.Done():
		t.Fatalf("wait for Dana's verification delivery: %v", ctx.Err())
	}
	verifyCallback, verifyResults := connect.NewBlockingApiCallback[*sdk.AuthVerifyResult](ctx)
	api.AuthVerify(&sdk.AuthVerifyArgs{UserAuth: mailbox.address, VerifyCode: code}, verifyCallback)
	var credential string
	select {
	case reply := <-verifyResults:
		if reply.Error != nil || reply.Result == nil || reply.Result.Error != nil || reply.Result.Network == nil ||
			reply.Result.Network.ByJwt == "" {
			t.Fatal("the SDK did not receive a session for Dana after verification")
		}
		credential = reply.Result.Network.ByJwt
	case <-ctx.Done():
		t.Fatalf("wait for the SDK verification: %v", ctx.Err())
	}
	claims, err := session.ParseByJwt(ctx, credential)
	if err != nil || claims == nil || claims.ClientId != nil || claims.UserId == (server.Id{}) ||
		claims.NetworkId.String() != signup.Network.NetworkId.String() {
		t.Fatal("Dana's verified session does not name the new network")
	}
	network, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: mailbox.networkName, NetworkId: claims.NetworkId, OwnerUserId: claims.UserId,
		OwnerMemberId: sidecar.Id(claims.UserId), Root: "Bearer " + credential,
	})
	if err != nil {
		t.Fatalf("register Dana's new network with the private test world (error type %T)", err)
	}
	return network, credential
}

// The hosted sequencer takes genesis from the new account owner's first
// top-level Sidecar. The SDK app uses its regular child enrollment afterward.
func bootstrapUserStart1(ctx context.Context, t testing.TB, network *sidecart3.T3Network) *sidecart3.T3Device {
	t.Helper()
	devices, err := network.AddSidecars(ctx, 1, nil)
	if err != nil {
		t.Fatalf("enroll Dana's first native Sidecar: %v", err)
	}
	first := devices[0]
	if err := network.Bootstrap(ctx, first); err != nil {
		t.Fatalf("bootstrap Dana's signed genesis: %v", err)
	}
	config := first.Follower().Client()
	tip, err := model.ConfigTip(ctx, network.NetworkId)
	if err != nil || tip == nil || tip.GetVersion() == 0 {
		t.Fatalf("the hosted sequencer did not publish a first base: %v", err)
	}
	state, err := config.WaitFor(ctx, tip.GetVersion())
	if err != nil || state == nil || !state.OnChain(tip) {
		t.Fatalf("Dana's first native Sidecar did not verify the hosted authorization base: %v", err)
	}
	identity := first.Sidecar().Identity()
	genesis := state.Genesis()
	members, sidecars := state.MemberIds(), state.SidecarIds()
	if identity == nil || len(members) != 1 || members[0] != network.MemberId() ||
		len(sidecars) != 1 || sidecars[0] != identity.SidecarId ||
		!bytes.Equal(genesis.GetNetworkId(), sidecar.Id(network.NetworkId).Bytes()) ||
		!bytes.Equal(genesis.GetOwnerMemberId(), network.MemberId().Bytes()) ||
		!bytes.Equal(genesis.GetOwnerSidecarId(), identity.SidecarId.Bytes()) ||
		!bytes.Equal(genesis.GetOwnerIdentityPublicKey(), identity.IdentityPublicKey) ||
		state.Member(network.MemberId()).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER {
		t.Fatal("Dana's signed genesis did not name her member and only first device")
	}
	return first
}

type userEnrollmentCount struct {
	identities int
	bindings   int
	children   int
}

// The backing store includes every binding and child, including any left by
// a partial enrollment that does not appear in the client's device view. A
// device's own forwarding clients are no children of want: its app has one made
// at its own time after each new generation of the device's client, and the one
// before ends with the client that made it (DESIGN.md 18.6), whose row stays as
// that client's own does. So each generation has one at most, its keys turning
// over only after 90 days, and an active one is the current generation's.
func requireUserEnrollmentCount(ctx context.Context, t testing.TB, networkId server.Id, want userEnrollmentCount) {
	t.Helper()
	var got userEnrollmentCount
	var forwarding struct {
		clients int
		// beside another of the same generation
		doubled int
		// active though the device has a newer client than the one that made it
		leftover int
	}
	var err error
	server.Db(ctx, func(conn server.PgConn) {
		err = conn.QueryRow(ctx, `
			WITH forwarding AS (
				SELECT client.source_client_id, client.active
				FROM network_client client
				INNER JOIN network_client_owner owner ON owner.client_id = client.client_id
				WHERE client.network_id = $1 AND client.source_client_id IS NOT NULL AND owner.forward_only
			), newest AS (
				SELECT binding.client_id
				FROM sidecar_identity_binding binding
				INNER JOIN sidecar_identity identity ON identity.sidecar_id = binding.sidecar_id
				WHERE identity.network_id = $1 AND binding.generation = (
					SELECT max(other.generation) FROM sidecar_identity_binding other WHERE other.sidecar_id = binding.sidecar_id
				)
			)
			SELECT
				(SELECT count(*) FROM sidecar_identity WHERE network_id = $1),
				(SELECT count(*) FROM sidecar_identity_binding
					JOIN sidecar_identity USING (sidecar_id) WHERE network_id = $1),
				(SELECT count(*) FROM network_client WHERE network_id = $1 AND source_client_id IS NOT NULL),
				(SELECT count(*) FROM forwarding),
				(SELECT count(*) - count(DISTINCT source_client_id) FROM forwarding),
				(SELECT count(*) FROM forwarding WHERE active AND source_client_id NOT IN (SELECT client_id FROM newest))
		`, networkId).Scan(&got.identities, &got.bindings, &got.children, &forwarding.clients, &forwarding.doubled, &forwarding.leftover)
		got.children -= forwarding.clients
	})
	if err != nil {
		t.Fatalf("read the network's enrollment counts: %v", err)
	}
	if got != want || forwarding.doubled != 0 || forwarding.leftover != 0 {
		t.Fatalf("network enrollment counts were %+v and of forwarding clients %+v, want %+v and none doubled or left over", got, forwarding, want)
	}
}
