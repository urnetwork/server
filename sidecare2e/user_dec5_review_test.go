//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// DEC-5's review as Ana, the Owner, makes it (QD-1754, QD-1801): at her own terminal `ur admin settings
// --feature=implicit_tag_owners` shows the network's tags, and only her yes to exactly those lets one of her devices
// admit a tagged server by itself. Cleo, a Member, is refused before anything is asked. user_dec5_test.go holds the rest
// of the case.

package sidecare2e

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// Ana's review of the setting at her terminal, and Cleo's refusal.
func TestE2eUserDec5Review(t *testing.T) {
	run := newUserVariantRun(t, "DEC-5", "default")
	closing := newCaseClose(t, "DEC-5", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantHosted)
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.Configure = append(settings.Configure, closing.join, func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "dec-quay", 1, nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.World.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatalf("open Ana's team: %v", err)
		}
		laptop := team.Owner.Devices()[0]
		cleo := userTeam4Enroll(ctx, t, world.World, team, laptop, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, false)
		// no command takes a Team's starting document away or names a tag without one, so the laptop saves both
		saveUserDecFile(ctx, t, team, laptop, sidecar.ConfigHeadPolicyPath, nil)
		const scale, crane = "weighbridge", "gantry-crane"
		scaleId, craneId := sidecar.NewId(), sidecar.NewId()
		scaleRow := &protocol.ConfigAtomName{Name: scale, AtomId: scaleId.Bytes()}
		version := saveUserDecFile(ctx, t, team, laptop, sidecar.ConfigHeadTagsPath, userDecTags(t, scaleRow))
		servers, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
			Root: team.Owner.Root, Tags: []string{hex.EncodeToString(scaleId.Bytes())}, Count: 1, Name: "server",
		})
		if err != nil {
			t.Fatalf("enroll the server: %v", err)
		}
		admit := func() error {
			return WorldAdmitTagged(ctx, team.T3Network, laptop, servers[0], scaleId, teamSettings.TaggedAdmissionLife)
		}

		terminal := func(name string, member *WorldTeamMember, approver *sidecart3.T3Device) *userVariantNative {
			t.Helper()
			side := *world
			side.Network, side.Credential = team.T3Network, strings.TrimPrefix(member.Root, "Bearer ")
			native := side.openNative(ctx, t, name)
			approveUserStartSelectionDevice(ctx, t, approver, native.Binding, member.MemberId)
			native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
			native.AwaitConfig(ctx, t, version)
			// it makes its member's vault as it stands, which moves the log
			awaitWorldMemberVault(ctx, t, laptop.Follower(), member.MemberId)
			// what the services implement comes with the daemon's next answer from api
			if err := s5Wait(ctx, func() error {
				shown, err := native.run(ctx, "admin", "settings")
				if err != nil || !strings.Contains(shown, "implicit_tag_owners: off: turns on only when an Owner or Admin activates") {
					return fmt.Errorf("ur admin settings: %v\n%s", err, shown)
				}
				return nil
			}); err != nil {
				t.Fatalf("%s does not offer the review: %v", name, err)
			}
			return native
		}
		anas, cleos := terminal("ana-laptop", team.Owner, laptop), terminal("cleo-laptop", cleo.member, cleo.device)
		command := []string{"admin", "settings", "--feature=implicit_tag_owners"}
		const question = "[y/N] "
		position := func() uint64 {
			t.Helper()
			client := laptop.Follower().Client()
			if err := client.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			return client.Pin().GetVersion()
		}
		unsigned := func(what string, before uint64) {
			t.Helper()
			if after := position(); after != before {
				t.Errorf("%s moved the log from %d to %d", what, before, after)
			}
			requireUserDecRefused(ctx, t, "a direct admission after "+what, laptop, admit)
		}

		before := position()
		if words, err := cleos.Terminal(ctx, t, command...).End(); err == nil || strings.Contains(words, question) || strings.Contains(words, scale) {
			t.Errorf("a Member's review: %v\n%s", err, words)
		}
		unsigned("a Member's review", before)

		// Ana reads the tags and says no, then yes to tags that changed while she read
		declined := anas.Terminal(ctx, t, command...)
		declined.Await("tag:" + scale + " " + scaleId.String())
		declined.Await(question)
		declined.Answer("no")
		if words, err := declined.End(); err == nil || !strings.Contains(words, "nothing was signed") {
			t.Errorf("Ana's no: %v\n%s", err, words)
		}
		unsigned("Ana's no", before)
		stale := anas.Terminal(ctx, t, command...)
		stale.Await("tag:" + scale + " " + scaleId.String())
		stale.Await(question)
		version = saveUserDecFile(ctx, t, team, laptop, sidecar.ConfigHeadTagsPath,
			userDecTags(t, &protocol.ConfigAtomName{Name: crane, AtomId: craneId.Bytes()}, scaleRow))
		anas.AwaitConfig(ctx, t, version)
		before = position()
		stale.Answer("yes")
		if words, err := stale.End(); err == nil || !strings.Contains(words, "changed since its review") {
			t.Errorf("Ana's yes to tags that have changed: %v\n%s", err, words)
		}
		unsigned("Ana's yes to tags that have changed", before)

		// what she is shown now is what she turns on
		turnsOn := func() (string, error) {
			t.Helper()
			reviewing := anas.Terminal(ctx, t, command...)
			shown := reviewing.Await("tag:" + crane + " " + craneId.String())
			shown += reviewing.Await("tag:" + scale + " " + scaleId.String())
			shown += reviewing.Await(question)
			reviewing.Answer("yes")
			words, err := reviewing.End()
			return shown + words, err
		}
		if run.Picks(0, 1) {
			// Under chaos api's answer to the base she files is lost. She is told that it failed and says yes again, which
			// finds her own base in force and files no second one.
			disturbed := run.Disturb(t, world.World, 0, 1, userLostConfigBase())
			words, err := turnsOn()
			disturbed()
			if err == nil || strings.Contains(words, "is filed") {
				t.Errorf("Ana's yes whose answer was lost: %v\n%s", err, words)
			}
			anas.AwaitConfig(ctx, t, version+1)
		}
		shown, err := turnsOn()
		if err != nil {
			t.Fatalf("Ana's yes: %v\n%s", err, shown)
		}
		if after := position(); after != before+1 {
			t.Errorf("Ana's one yes moved the log from %d to %d", before, after)
		}
		closing.Screens().Showed("Ana's terminal", "the tags' review", shown)
		closing.Screens().Says("Ana's terminal", "the tags' review", crane, scale, "implicit_tag_owners is filed")
		if err := team.Sync(ctx, position()); err != nil {
			t.Fatal(err)
		}
		for name, tagId := range map[string]sidecar.Id{scale: scaleId, crane: craneId} {
			if listed, owned := userDecTagStanding(t, laptop, tagId); !listed || owned {
				t.Errorf("Ana's yes left %s listed=%t, owned=%t", name, listed, owned)
			}
		}
		if err := admit(); err != nil {
			t.Fatalf("Ana's laptop admits the server by itself: %v", err)
		}
		if on, err := anas.run(ctx, "admin", "settings"); err != nil || !strings.Contains(on, "implicit_tag_owners: on\n") {
			t.Errorf("Ana's settings after her yes: %v\n%s", err, on)
		}

		capture := closing.currentCapture()
		closing.Plant(capture, "tag name", scale)
		closing.Plant(capture, "other tag name", crane)
		closing.expect(&caseNetwork{
			network: team.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				laptop.Sidecar().Identity().SidecarId: "laptop", cleo.device.Sidecar().Identity().SidecarId: "Cleo's laptop",
				anas.Binding.SidecarId: "Ana's terminal", cleos.Binding.SidecarId: "Cleo's terminal",
				servers[0].Sidecar().Identity().SidecarId: "server",
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: []string{
				"repo_create(directory) by laptop", "member_admit by laptop", "sidecar_admit by laptop",
				"sidecar_admit by laptop", "sidecar_admit by Cleo's laptop", "sidecar_admit by laptop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
