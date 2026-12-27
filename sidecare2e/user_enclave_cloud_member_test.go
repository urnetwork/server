//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-5 on a Team: a stack is the member's who made it, and nobody else's of the network, its Owner's included.

package sidecare2e

import (
	"context"
	"maps"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// Tara, a member of the Team Sam owns, makes a machine in her own cloud. Sam's laptop knows its id, cloud and region, and
// all the same reads nothing of it: each act on it and each sign-in to it, through his app, his daemon or his laptop
// itself, is refused as a stack nobody made, before a browser opens.
func TestE2eUserEnc5Member(t *testing.T) {
	runUserEnc5(t, "ENC-5 member", func(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, stock *userParStock, closing *caseClose) {
		sam, tara := newUserEnc5Clouds(world, space), newUserEnc5Clouds(world, space)
		sam.stock, tara.stock = stock, stock
		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "sam-team", 1, nil
		settings.OwnerDeviceSettings = func(_ string, settings *sidecar.SidecarSettings) { sam.configure(settings) }
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("open Sam's Team: %v", err)
		}
		sam.join(ctx, t, team.WorldNetwork)

		person, err := world.NewPerson(ctx, "tara")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, team.WorldNetwork.Owner(), person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		member, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, team.WorldNetwork.Owner(), member); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, member, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		computers, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
			Root: member.Root, MemberId: member.MemberId, Count: 1, Name: "tara",
			Settings: func(_ string, settings *sidecar.SidecarSettings) { tara.configure(settings) },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := team.AdmitMemberDevices(ctx, member, invite, computers); err != nil {
			t.Fatal(err)
		}
		tara.join(ctx, t, &WorldNetwork{T3Network: team.T3Network, Clients: computers})

		laptop, theirs := sam.openLaptop(ctx, t), tara.openComputer(ctx, t, computers[0], "colleague")
		machine := tara.begin(ctx, t, theirs, sidecar.CloudGcp)
		tara.awaitStartup(ctx, t, machine.cloud, machine.id, "")
		if resource, err := theirs.resource(ctx, t, machine.stack); err != nil || resource == nil || resource.Cloud != machine.cloud {
			t.Fatalf("Tara's own laptop reads her machine as %+v, %v", resource, err)
		}
		sam.outage(ctx, t, laptop, theirs)

		opened := laptop.browser.count()
		if resource, err := laptop.resource(ctx, t, machine.stack); userEnc5Code(err) != sidecar.CloudCodeUnknownStack {
			t.Errorf("Sam's laptop reads Tara's machine: %+v, %v", resource, err)
		}
		for what, act := range map[string]func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback){
			"sign in to a member's machine": func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
				setup.SignInTo(machine.stack, callback)
			},
			"stop a member's machine": func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
				setup.Stop(machine.stack, callback)
			},
			"delete a member's machine": func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
				setup.Delete(machine.stack, true, callback)
			},
		} {
			laptop.refused(ctx, t, what, sidecar.CloudCodeUnknownStack, act)
		}
		// the cloud and the region being right change nothing
		args := sidecar.CloudSignInBeginArgs{StackId: machine.id, Cloud: machine.cloud, Region: userEnc5GcpRegion}
		if _, err := laptop.control(ctx, t, sidecar.DaemonMethodCloudSignInBegin, &sidecar.DaemonCloudSignInBeginParams{CloudSignInBeginArgs: args}, false); userEnc5Code(err) != sidecar.CloudCodeUnknownStack {
			t.Errorf("a control session's sign-in to Tara's machine answered %v", err)
		}
		wizard, err := userEnc5Wizard(laptop.core)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := wizard.SignInBegin(ctx, &args); userEnc5Code(err) != sidecar.CloudCodeUnknownStack {
			t.Errorf("Sam's laptop began a sign-in to Tara's machine: %v", err)
		}
		if laptop.browser.count() != opened {
			t.Error("a refused sign-in to Tara's machine opened Sam's browser")
		}
		if shown := laptop.inventory(ctx, t)[machine.stack.String()]; shown != nil {
			t.Errorf("Sam's laptop lists Tara's machine: %+v", shown)
		}
		if instance, state := tara.gcp.Instance(userEnc5Instance(machine.id)); instance == nil || state != "RUNNING" {
			t.Errorf("Tara's machine after Sam's refused acts: %q", state)
		}
		tara.notes.make(machine.cloud, machine.id)
		// the Team's directory, Tara's seat and her laptop
		for _, kind := range []string{"repo_create(directory)", "member_admit", "sidecar_admit"} {
			sam.notes.sign(kind, "laptop")
		}
		sam.requirePrivate(t, laptop)
		tara.requirePrivate(t, theirs)
		tara.plant(t, closing)
		sam.notes.state(closing)
		tara.notes.state(closing)
		closing.Effects().Read(userEnc5MachineEffect, func(context.Context) ([]string, error) { return tara.machinesStanding() })
		network := sam.caseNetwork(laptop)
		maps.Copy(network.deviceNames, tara.notes.deviceNames)
		closing.expect(network)
		closing.finish(ctx, t)
	})
}
