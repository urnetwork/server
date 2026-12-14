//go:build sidecar_e2e && sidecar_pending && sidecar_testhooks && sidecar_page_console

// SITE-6 drives the actual SDK QuickBurner from Go on an HTTPS page lease,
// signed config log and local mail receiver. The native phone creates the
// address. The page's mailbox transport is represented by a fixture holder
// that answers only after the verified log grants the ephemeral page a share.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk/js/sidecarworker"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/mailworld"
)

// The Worker's native fixture identity. A removal in FakeApi ends the
// in-memory client, including a reap initiated outside the tab.
type siteBurnerPage struct {
	api      *sidecartest.FakeApi
	httpPage *sidecartest.TestHttpPage
}

// A client exists only during this page's own active lease.
func (self *siteBurnerPage) Identity() *sidecar.SidecarIdentity {
	if self.httpPage == nil || self.api.ClientRemoved(self.httpPage.ClientId()) {
		return nil
	}
	return &sidecar.SidecarIdentity{
		NetworkId: self.httpPage.NetworkId(), ClientId: self.httpPage.ClientId(), SidecarId: self.httpPage.SidecarId(),
		IdentityPublicKey: self.httpPage.IdentityPublicKey(), Generation: 1,
	}
}

// Projects the authenticated lease's state into the actual Worker.
func (self *siteBurnerPage) Status() sidecar.SidecarStatus {
	if self.httpPage == nil {
		return sidecar.SidecarStatus{State: sidecar.SidecarStateUnenrolled}
	}
	if self.Identity() == nil {
		return sidecar.SidecarStatus{State: sidecar.SidecarStateRevoked}
	}
	return sidecar.SidecarStatus{State: sidecar.SidecarStateOnline, Generation: 1}
}

// A Go driver can close the same lease the key-origin document closes.
func (self *siteBurnerPage) Logout(ctx context.Context) error {
	if self.Identity() == nil {
		return sidecar.ErrSidecarNoIdentity
	}
	status, err := self.httpPage.Unload(ctx)
	if err == nil && status != http.StatusNoContent {
		return errors.New("the fixture page's close was refused")
	}
	return err
}

// A consented device opens the quick burner's mailbox. The code comes from
// a real local mail delivery, and closing or reaping the page ends its access
// while the phone's address remains live.
func TestE2eUserSite6(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	net := sidecartest.NewNet(ctx, nil)
	t.Cleanup(net.Close)
	mail := mailworld.NewM8World(t, net, nil)
	api, err := net.Api()
	if err != nil {
		t.Fatal(err)
	}
	admission := mail.Admission
	owner := mail.Owner
	created, err := mail.OwnerMail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: "https://books.example/create-account"})
	if err != nil || created == nil || created.Address == "" {
		t.Fatalf("phone creates the burner address: %v", err)
	}
	mail.SyncReceiver()
	const code = "482913"
	const subject = "Your fixture bookstore's verification code"
	if reply := mail.Send(created.Address, subject, "Your verification code is "+code+".\r\n"); !reply.Is(250) {
		t.Fatalf("the local mail receiver refused the bookstore: %s", reply)
	}
	message := mail.Ingest()[subject]
	if message == nil || message.Entry.GetOneTimeCode() != code || message.Entry.GetAddress() != created.Address {
		t.Fatal("the receiver did not ingest the code for the member's burner address")
	}
	path := sidecar.MailMessagePath(message.Month, message.Id)

	open := func(label string) (*siteBurnerPage, func(sidecarworker.Request) *sidecarworker.Reply) {
		t.Helper()
		page := &siteBurnerPage{api: api}
		sharedMailbox := func() (sidecar.Id, bool) {
			identity := page.Identity()
			return mail.MailboxId, identity != nil && slices.Contains(admission.State().RepoReadersAt(mail.MailboxId, net.Clock().Now()), identity.SidecarId)
		}
		handoffCode := sidecar.NewId().String()
		var documentClose string
		worker, err := sidecarworker.NewQuickBurner(&sidecarworker.WorkerArgs{
			Sidecar: page,
			Repo: func(id sidecar.Id) (sidecarworker.WorkerRepo, error) {
				if shared, ok := sharedMailbox(); !ok || id != shared {
					return nil, sidecar.ErrEvsUnauthorized
				}
				// The fixture holder opens the actual encrypted message. The
				// browser scope comes from its own state and lease above.
				return mail.OwnerEvs.Repo(id), nil
			},
			Records: func() (sidecarworker.WorkerRecords, error) { return nil, sidecar.ErrRecordNotReader },
		}, &sidecarworker.QuickBurnerArgs{
			Enroll: func(ctx context.Context, code string) (string, error) {
				if code != handoffCode || page.httpPage != nil {
					return "", errors.New("fixture hand-off was refused")
				}
				client, err := net.AddHttpPage(label, &sidecartest.TestHttpPageSettings{NetworkId: admission.NetworkId(), Ephemeral: true})
				if err != nil {
					return "", err
				}
				page.httpPage = client
				return client.CloseCapability(), nil
			},
			HandClose:     func(capability string) { documentClose = capability },
			SharedMailbox: sharedMailbox,
		})
		if err != nil {
			t.Fatal(err)
		}
		call := func(request sidecarworker.Request) *sidecarworker.Reply {
			t.Helper()
			wire, err := json.Marshal(&request)
			if err != nil {
				t.Fatal(err)
			}
			answer := worker.HandleJson(ctx, wire)
			leakedCapability := documentClose != "" && bytes.Contains(answer, []byte(documentClose))
			leakedToken := page.httpPage != nil && bytes.Contains(answer, []byte(page.httpPage.Token()))
			if leakedCapability || leakedToken {
				t.Fatal("the page received a lease credential")
			}
			var reply sidecarworker.Reply
			if err := json.Unmarshal(answer, &reply); err != nil || reply.Id != request.Id {
				t.Fatalf("uncorrelated quick burner frame for %s: %v", request.Operation, err)
			}
			return &reply
		}
		waiting := call(sidecarworker.Request{Id: "quick-burner-enroll", Operation: sidecarworker.OperationQuickBurner, Code: handoffCode})
		if !waiting.Ok || waiting.QuickBurner == nil || !waiting.QuickBurner.Ephemeral || waiting.QuickBurner.State != sidecarworker.QuickBurnerStateWaiting ||
			page.httpPage == nil || documentClose == "" || documentClose != page.httpPage.CloseCapability() {
			t.Fatal("the fresh ephemeral tab did not await consent")
		}
		if _, status, err := page.httpPage.Poll(ctx); err != nil || status != http.StatusOK {
			t.Fatalf("the page's first lease poll: status %d, %v", status, err)
		}
		return page, call
	}
	grant := func(page *siteBurnerPage) {
		t.Helper()
		identity := page.Identity()
		expires := net.Clock().Now().Add(time.Hour).UnixMilli()
		admission.MustLand(admission.Sign(owner, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
			Header: admission.Header(), NetworkId: admission.NetworkId().Bytes(),
			SidecarId: identity.SidecarId.Bytes(), IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: "ed25519",
			MemberId: owner.MemberId.Bytes(), Ephemeral: true, NotAfter: expires,
		}))
		admission.MustLand(admission.Sign(owner, bridge.SignedType_SIGNED_EVS_SHARE, &protocol.EvsShare{
			Header: admission.Header(), RepoId: mail.MailboxId.Bytes(), Subject: identity.SidecarId.Bytes(), Expires: expires,
		}))
		row := admission.State().SidecarRow(identity.SidecarId)
		if !row.GetEphemeral() || row.GetCapabilities() != 0 || row.GetOwnerConfirmedAt() != 0 || row.GetNotAfter() != expires ||
			slices.Contains(admission.State().RepoWriters(mail.MailboxId), identity.SidecarId) {
			t.Fatal("the approved share gave the quick burner member-device authority")
		}
	}
	landReap := func(page *siteBurnerPage) {
		t.Helper()
		pageId := page.httpPage.SidecarId()
		pin, err := admission.Tick(&bridge.ApiTick{ReapedSidecarIds: [][]byte{pageId.Bytes()}})
		if err != nil || !admission.VerdictAt(pin.GetVersion()).Accepted() || admission.State().SidecarRow(pageId).GetRevokedAt() == 0 ||
			slices.Contains(admission.State().RepoReadersAt(mail.MailboxId, net.Clock().Now()), pageId) {
			t.Fatalf("the verified reap did not withdraw the former page's share: %v", err)
		}
	}
	read := sidecarworker.Request{Id: "quick-burner-mail", Operation: sidecarworker.OperationReadView, RepoId: mail.MailboxId.String(), Path: path}
	first, call := open("fixture first quick burner")
	if before := call(read); before.Ok || before.Code != sidecarworker.CodeRefused || before.File != nil {
		t.Fatal("a quick burner read the mailbox before the person granted its share")
	}
	grant(first)
	if shown := call(sidecarworker.Request{Id: "quick-burner-ready", Operation: sidecarworker.OperationQuickBurner}); !shown.Ok || shown.QuickBurner == nil || shown.QuickBurner.State != sidecarworker.QuickBurnerStateAdmitted || shown.QuickBurner.MailboxRepoId != mail.MailboxId.String() {
		t.Fatal("the page did not show its admitted mailbox")
	}
	shown := call(read)
	if !shown.Ok || shown.File == nil {
		t.Fatalf("the admitted page could not read its code: %s", shown.Code)
	}
	content, err := base64.StdEncoding.DecodeString(shown.File.ContentBase64)
	if err != nil || !bytes.Contains(content, []byte(code)) {
		t.Fatal("the page did not read the bookstore's code from the delivered message")
	}
	if all := call(sidecarworker.Request{Id: "quick-burner-search-all", Operation: sidecarworker.OperationSearch, Scope: "all", Query: "verification"}); all.Ok || all.Code != sidecarworker.CodeUnsupported {
		t.Fatalf("the quick burner offered fetch-all search: %s", all.Code)
	}
	if err := first.Logout(ctx); err != nil || !api.ClientRemoved(first.httpPage.ClientId()) {
		t.Fatalf("closing the first page did not remove its client: %v", err)
	}
	if closed := call(read); closed.Ok || closed.File != nil || closed.Code != sidecarworker.CodeRefused {
		t.Fatalf("the closed page was not refused before the config log reaped its share: %s", closed.Code)
	}
	landReap(first)
	second, callSecond := open("fixture reopened quick burner")
	if first.httpPage.SidecarId() == second.httpPage.SidecarId() || first.httpPage.ClientId() == second.httpPage.ClientId() {
		t.Fatal("the re-opened quick burner retained the old page identity")
	}
	if reopened := callSecond(read); reopened.Ok || reopened.Code != sidecarworker.CodeRefused {
		t.Fatal("the reopened page inherited the previous page's mailbox share")
	}
	grant(second)
	net.Clock().Advance(30 * time.Minute)
	if reaped := api.ReapEphemeralClients(); len(reaped) != 0 {
		t.Fatal("the ephemeral lease was reaped before its fixture deadline")
	}
	net.Clock().Advance(6 * time.Minute)
	reaped := api.ReapEphemeralClients()
	if len(reaped) != 1 || reaped[0].ClientId != second.httpPage.ClientId() || reaped[0].Close {
		t.Fatal("the expired quick burner was not reaped by the lease job")
	}
	landReap(second)
	if state := callSecond(sidecarworker.Request{Id: "quick-burner-reaped", Operation: sidecarworker.OperationQuickBurner}); !state.Ok || state.QuickBurner == nil || state.QuickBurner.State != sidecarworker.QuickBurnerStateReaped || !state.QuickBurner.Reenroll {
		t.Fatal("the removed quick burner did not offer a fresh enrollment")
	}
	if result := callSecond(read); result.Ok || result.File != nil || result.Code != sidecarworker.CodeRefused {
		t.Fatalf("the reaped page was not refused: %s", result.Code)
	}
	addresses, err := mail.OwnerMail.Burners(ctx)
	if err != nil || len(addresses) != 1 || addresses[0].Label != created.Label || addresses[0].State != protocol.MailBurnerState_MAIL_BURNER_LIVE {
		t.Fatalf("the phone lost the member's address after the page leases ended: %v", err)
	}
}
