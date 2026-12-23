//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-3 exercises the authorized household path and separate read and build
// runs over hosted Server. Dana admits an ordinary device after delivery; that
// device independently opens the original signed mailbox commit. The enclave
// crossing is a synthetic request, which her one approval lets through once.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"google.golang.org/protobuf/proto"
)

// Dana's new device follows the actual household admission, reads existing
// mail with its own native client and keeps the resulting MCP run's taint.
func TestE2eUserEnc3HouseholdMail(t *testing.T) {
	requireLoopbackOnly(t, "ENC-3")
	qualification := newUserVariantRun(t, "ENC-3", "default")
	closing := newCaseClose(t, "ENC-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserMailWorld(t, closing.join)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		const privateMarker = "enc3-dana-rehearsal"
		const privateSubject = "Dana's personal appointment " + privateMarker
		const privateBody = "The studio called about Dana's private Tuesday rehearsal. " + privateMarker
		const buildMarker = "enc3-lee-build"
		const buildSubject = "Lee's build notification " + buildMarker
		const buildBody = "The example project completed its fixture build. " + buildMarker
		dana := openUserMailInbox(ctx, t, world, "enc3-dana", privateSubject, privateBody)
		lee := openUserMailInbox(ctx, t, world, "enc3-lee", buildSubject, buildBody)
		if dana.Network.NetworkId == lee.Network.NetworkId || dana.Network.MemberId() == lee.Network.MemberId() ||
			dana.MailboxId == lee.MailboxId {
			t.Fatal("the fixture needs separate accounts and mailbox repos")
		}
		checkUserEnc3PhoneMail(ctx, t, world, dana, privateSubject, privateBody)
		checkUserEnc3PhoneMail(ctx, t, world, lee, buildSubject, buildBody)

		danaMcp, danaRuns, danaRunId, closeDanaMcp := userEnc3Mcp(ctx, t, dana.Reader, "enc3-mail-reader-dana")
		defer closeDanaMcp()
		checkUserEnc3Mailbox(ctx, t, danaMcp, dana.MailboxId, privateSubject, privateBody, buildMarker)
		requireUserEnc3MailRunTaint(t, danaRuns, danaRunId)
		guest := readUserEnc3HouseholdMail(ctx, t, world, dana, privateSubject, privateBody)
		guestMcp, guestRuns, guestRunId, closeGuestMcp := userEnc3Mcp(ctx, t, guest, "enc3-household-mail-read")
		defer closeGuestMcp()
		if guestRunId == danaRunId {
			t.Fatal("the household device must have its own mail-reading run")
		}
		checkUserEnc3Mailbox(ctx, t, guestMcp, dana.MailboxId, privateSubject, privateBody, buildMarker)
		requireUserEnc3MailRunTaint(t, guestRuns, guestRunId)
		t.Log("The late household device followed Dana's signed admission, verified the original mailbox message and retained its own MCP run taint.")

		leeMcp, _, _, closeLeeMcp := userEnc3Mcp(ctx, t, lee.Network.Clients[1], "enc3-mail-reader-lee")
		defer closeLeeMcp()
		checkUserEnc3Mailbox(ctx, t, leeMcp, lee.MailboxId, buildSubject, buildBody, privateMarker)
		buildMcp, buildRuns, buildRunId, closeBuildMcp := userEnc3Mcp(ctx, t, lee.Reader, "enc3-build-reader")
		defer closeBuildMcp()
		checkUserEnc3BuildReport(ctx, t, world, buildMcp, lee.Network, privateMarker)
		buildRun, err := buildRuns.Get(buildRunId)
		if err != nil || buildRun == nil || buildRun.Tainted {
			t.Fatalf("Lee's independent build report did not remain trusted: %v", err)
		}
		checkUserEnc3CrossingConsent(ctx, t, world, dana, danaRunId, privateMarker)
		userEncRestartVaults(t, world, qualification)
		checkUserEnc3Mailbox(ctx, t, leeMcp, lee.MailboxId, buildSubject, buildBody, privateMarker)
		finishUserEnc3Mail(ctx, t, closing, &userEnc3Letter{whose: "Dana's", inbox: dana, subject: privateSubject, body: privateBody},
			&userEnc3Letter{whose: "Lee's", inbox: lee, subject: buildSubject, body: buildBody})
		qualification.Complete()
		t.Log("Lee's builder verified its own signed report, and Dana's signed approval let one crossing through.")
	})
}

// The stock mail tools mark the actual run that received outside mail.
func requireUserEnc3MailRunTaint(t testing.TB, runs *sidecar.RunStore, runId sidecar.Id) {
	t.Helper()
	run, err := runs.Get(runId)
	if err != nil || run == nil || !run.Tainted || !slices.Contains(run.TaintReasons, sidecar.RunTaintUntrustedData) {
		t.Fatalf("the authorized mailbox read did not retain its run taint: %v", err)
	}
}

// The new device has its own signed identity and obtains the standing mail
// and EVS views. Compare both with the exact already-delivered message.
func readUserEnc3HouseholdMail(ctx context.Context, t testing.TB, world *World, dana *worldSmokeMailbox, subject, body string) *sidecart3.T3Device {
	t.Helper()
	owner := dana.Reader
	phone := dana.Network.Clients[1]
	original, err := world.AwaitMailMessage(ctx, owner, dana.Mail, subject, nil, nil)
	if err != nil || original == nil || original.Read == nil || original.Read.Entry == nil || original.Read.RepoId != dana.MailboxId ||
		original.Read.Trust != sidecar.MailTrustUntrusted || strings.TrimSpace(original.Read.Text) != body || original.Header("Message-ID") == "" {
		t.Fatalf("read the original authorized mailbox message before enrolling the household device: %v", err)
	}
	messageId, err := sidecar.IdFromBytes(original.Read.Entry.GetId())
	if err != nil || messageId == (sidecar.Id{}) {
		t.Fatalf("the original mailbox message has no verified identity: %v", err)
	}
	path := sidecar.MailMessagePath(sidecar.MailYearMonthOf(original.Read.Entry.GetTime()), messageId)
	originalInfo, originalMime := readUserEnc3SignedMime(ctx, t, owner, dana.MailboxId, path)
	ownerIdentity, phoneIdentity := owner.Sidecar().Identity(), phone.Sidecar().Identity()
	memberId := dana.Network.MemberId()
	if ownerIdentity == nil || phoneIdentity == nil ||
		!(originalInfo.SignerSidecarId == ownerIdentity.SidecarId && originalInfo.ClientId == ownerIdentity.ClientId ||
			originalInfo.SignerSidecarId == phoneIdentity.SidecarId && originalInfo.ClientId == phoneIdentity.ClientId) {
		t.Fatal("the original MIME commit must name one of Dana's two admitted devices as its signer")
	}
	devices, err := dana.Network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "enc3-household-reader", Count: 1})
	if err != nil || len(devices) != 1 || devices[0] == nil {
		t.Fatalf("enroll Dana's ordinary household device: %v", err)
	}
	device := devices[0]
	identity := device.Sidecar().Identity()
	if identity == nil || identity.NetworkId != sidecar.Id(dana.Network.NetworkId) || device.MemberId != memberId ||
		identity.SidecarId == ownerIdentity.SidecarId || identity.SidecarId == phoneIdentity.SidecarId ||
		identity.ClientId == ownerIdentity.ClientId || identity.ClientId == phoneIdentity.ClientId || device.Sidecar().Admitted() {
		t.Fatal("the household fixture needs a new identity awaiting its own admission")
	}
	if err := phone.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("read the phone's verified household log before Dana confirms admission: %v", err)
	}
	before := phone.Follower().VerifiedState()
	if before == nil || before.SidecarRow(identity.SidecarId) != nil {
		t.Fatal("the existing phone did not see the new household device as pending")
	}
	beforePin := before.Pin()
	if err := dana.Network.Admit(ctx, devices); err != nil {
		t.Fatalf("confirm Dana's ordinary household admission: %v", err)
	}
	if !device.Sidecar().Admitted() {
		t.Fatal("the new household device did not stand after its signed admission")
	}
	var admittedAt uint64
	var admissionSha256 [sha256.Size]byte
	for _, follower := range []*sidecart3.T3Device{phone, device} {
		state := follower.Follower().VerifiedState()
		if state == nil || !state.OnChain(beforePin) {
			t.Fatalf("%s did not retain the verified pre-admission chain", follower.Name)
		}
		row := state.SidecarRow(identity.SidecarId)
		if row == nil || row.GetAdmittedAt() <= beforePin.GetVersion() || row.GetRevokedAt() != 0 || row.GetEphemeral() ||
			len(row.GetTagIds()) != 0 || !bytes.Equal(row.GetMemberId(), memberId.Bytes()) ||
			!worldAdmissionKeyEqual(state.IdentityKey(identity.SidecarId), identity.IdentityPublicKey) || len(row.GetAdmissionSigners()) != 1 ||
			!bytes.Equal(row.GetAdmissionSigners()[0], ownerIdentity.SidecarId.Bytes()) || len(row.GetAdmissionSha256()) != sha256.Size {
			t.Fatalf("%s did not verify the device's exact owner-signed household admission", follower.Name)
		}
		commitment := [sha256.Size]byte(row.GetAdmissionSha256())
		if commitment == ([sha256.Size]byte{}) {
			t.Fatalf("%s did not verify an admission commitment", follower.Name)
		}
		if admittedAt == 0 {
			admittedAt, admissionSha256 = row.GetAdmittedAt(), commitment
		} else if row.GetAdmittedAt() != admittedAt || commitment != admissionSha256 {
			t.Fatal("the independent phone and household device verified different signed admissions")
		}
		repo := state.Repo(dana.MailboxId)
		if repo == nil || repo.GetKind() != protocol.RepoKind_REPO_KIND_MAILBOX || !bytes.Equal(repo.GetOwnerMemberId(), memberId.Bytes()) ||
			!slices.ContainsFunc(repo.GetConsentedSidecarIds(), func(listed []byte) bool { return bytes.Equal(listed, identity.SidecarId.Bytes()) }) {
			t.Fatalf("%s did not verify consent on the original member-owned mailbox", follower.Name)
		}
	}
	mailboxId, ok := worldMemberMailboxId(device)
	access := worldEvsAccess(device, mailboxId)
	if !ok || mailboxId != dana.MailboxId || !access.Rights.Has(sidecar.AclEvsRead) || access.Rights.Has(sidecar.AclEvsAdmin) {
		t.Fatal("the household device did not hold its standing mailbox consent and limited read scope")
	}
	if _, err := worldKeysAwaitGeneration(ctx, device, mailboxId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("deliver the mailbox key to the newly admitted device: %v", err)
	}
	mail, err := world.StartMail(ctx, device, false, nil)
	if err != nil {
		t.Fatalf("open the authorized household mail client: %v", err)
	}
	replica, err := world.AwaitMailMessage(ctx, device, mail, subject, nil, nil)
	if err != nil || replica == nil || replica.Read == nil || replica.Read.RepoId != mailboxId ||
		!proto.Equal(replica.Read.Entry, original.Read.Entry) || replica.Read.Trust != sidecar.MailTrustUntrusted ||
		replica.Header("Message-ID") != original.Header("Message-ID") || strings.TrimSpace(replica.Read.Text) != body {
		t.Fatalf("the household client did not read the exact previously delivered message: %v", err)
	}
	info, mime := readUserEnc3SignedMime(ctx, t, device, mailboxId, path)
	if info.RefId != originalInfo.RefId || info.Version != originalInfo.Version || info.CommitVersion != originalInfo.CommitVersion ||
		info.PushId != originalInfo.PushId || info.SignerSidecarId != originalInfo.SignerSidecarId || info.ClientId != originalInfo.ClientId ||
		!bytes.Equal(mime, originalMime) {
		t.Fatal("the household device did not freshly verify the original signed MIME commit from hosted EVS")
	}
	return device
}

// Read the signed file selected by the ordinary MailClient's mailbox entry.
func readUserEnc3SignedMime(ctx context.Context, t testing.TB, device *sidecart3.T3Device, mailboxId sidecar.Id, path string) (*sidecar.EvsFileInfo, []byte) {
	t.Helper()
	client, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	var mime bytes.Buffer
	info, err := client.Repo(mailboxId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: 64 << 10}, &mime)
	if err != nil || info == nil || info.RefId == (sidecar.Id{}) || info.Version == 0 || info.CommitVersion == 0 ||
		info.PushId == (sidecar.Id{}) || info.SignerSidecarId == (sidecar.Id{}) || info.ClientId == (sidecar.Id{}) ||
		mime.Len() == 0 || info.Size != uint64(mime.Len()) {
		t.Fatalf("%s did not read a complete signed mailbox commit: %v", device.Name, err)
	}
	return info, mime.Bytes()
}
