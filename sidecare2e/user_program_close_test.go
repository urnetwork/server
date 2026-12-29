//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close (README.md) of PROG-1 and PROG-2: each share, program, message and digest is there once or is gone,
// each vault holds the approvals its person gave and no other, each device says what happened, and nothing of a program
// is readable in what a service holds. PROG-3's is beside its world.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// what PROG-1 leaves: Dana's link by its share id, and Cleo's programs by the file each came from
	progShareEffect  = "share"
	progImportEffect = "program in Cleo's vault"

	// what PROG-2 leaves in Sam's vault, by its text
	prog2DigestEffect = "digest in Sam's vault"
	// and the calls the provider of his paid digest took, in their order
	prog2CallEffect = "call the provider took"

	// where PROG-1's people read
	prog1Desktop     = "Dana's desktop"
	prog1Laptop      = "Dana's laptop"
	prog1Phone       = "Dana's phone"
	prog1Link        = "the link"
	prog1CleoDesktop = "Cleo's desktop"
	prog1CleoPhone   = "Cleo's phone"

	// where PROG-2's Sam reads
	prog2Desktop = "Sam's desktop"
	prog2Laptop  = "Sam's laptop"
	prog2Phone   = "Sam's phone"
	prog2List    = "ur program ls"
	// what ur says of a schedule that waits for the approval of a changed program (owner decision 1256)
	prog2WaitsApproval = "Paused: your approval no longer covers this program, for example because the program has changed. To go on, set the schedule again: ur program schedule "

	// Cleo's two messages
	prog1BeforeTrust = "Stage time, before trust"
	prog1AfterTrust  = "Stage time, after trust"
)

// One approval as the signed record of a person's vault holds it: the device by asks, the phone answers, and by uses the
// yes once.
func progApproval(by string) []tmplEntry {
	return []tmplEntry{{kind: sidecar.RecordKindApproval, by: by}, {kind: sidecar.RecordKindApprovalDecision, by: tmplPhone}, {kind: sidecar.RecordKindApprovalUse, by: by}}
}

// Plants PROG-1's own words, which her devices show and no service may hold.
func prog1Plant(t testing.TB, closing *caseClose) {
	t.Helper()
	const token = "the operator's token"
	closing.settings.Privacy.UnshownKindReasons[token] = "each sheet shows [removed] in its place, and it stands in the program's signed definition alone"
	for kind, text := range map[string]string{
		token: programCanary, "the program's task": prog1LeadTask, "the drafter's answer": prog1Draft, "the piece's instructions": prog1PieceLead,
		"the piece's description": prog1PieceWords, "the goal": prog1Goal, "a subject": prog1BeforeTrust,
	} {
		closing.Plant(closing.currentCapture(), kind, text)
	}
}

// Whether the program of file came into Cleo's vault, for the close: it is there once, or it never is.
func (self *prog1Cleo) imports(file []byte, taken bool) {
	closing := caseCloseRunning.Load()
	if closing == nil {
		return
	}
	digest := sha256.Sum256(file)
	if source := hex.EncodeToString(digest[:]); taken {
		closing.Effects().Did(progImportEffect, source)
	} else {
		closing.Effects().Refused(progImportEffect, source)
	}
}

// Opens each message of subjects, which must hold the drafter's line.
func (self *prog1Cleo) readsMail(ctx context.Context, t testing.TB, subjects ...string) {
	t.Helper()
	for _, subject := range subjects {
		got, err := awaitUserMailGroupMessage(ctx, self.mailbox.Mail, self.mailbox.MailboxId, self.mailbox.Address, subject, DefaultWorldMailSettings())
		if err != nil || strings.TrimSpace(got.Read.Text) != prog1Draft {
			t.Fatalf("Cleo's message %q: %v", subject, err)
		}
		sayUserReview(prog1CleoDesktop, irevInbox, "Subject: "+got.Header("Subject")+"\n"+got.Read.Text, subject, prog1Draft)
		self.settle(subject, true)
	}
}

// What the close reads of PROG-1: Dana's shares from her laptop, Cleo's programs and mail from her desktop, and the
// approvals in both vaults.
func prog1Closes(t testing.TB, closing *caseClose, shares *programShareWorld, cleo *prog1Cleo, laptop *userReviewTerminal, piece sidecar.Id) {
	t.Helper()
	closing.Effects().Read(progShareEffect, func(context.Context) ([]string, error) {
		raw, err := laptop.app.Programs().Show(piece.String())
		if err != nil {
			return nil, err
		}
		ids := []string{}
		for _, share := range userReviewJson[sidecar.ProgramPage](t, raw, nil).Shares {
			ids = append(ids, share.ShareId)
		}
		return ids, nil
	})
	closing.Effects().Read(progImportEffect, func(ctx context.Context) ([]string, error) {
		store, err := cleo.core.ProgramStore()
		if err != nil {
			return nil, err
		}
		versions, err := store.List(ctx)
		if err != nil {
			return nil, err
		}
		sources := []string{}
		for _, version := range versions {
			sources = append(sources, version.Program.Source)
		}
		return sources, nil
	})
	closing.Effects().Read(irevMessage, cleo.subjects)
	// the front the desktops serve their link behind asks for its names with a key of its own
	if err := closing.currentCapture().ExpectCredential("dns_internal_credential", sidecartest.PrivacyClassHandler, WorldBlockDns+" request head"); err != nil {
		t.Fatal(err)
	}
	const desktop = "desktop"
	first, second := shares.desktops[0].device.Sidecar(), shares.desktops[1].device.Sidecar()
	tmplRecord(closing, "Dana's vault", shares.desk.vault, map[sidecar.Id]string{
		first.Identity().SidecarId: desktop, second.Identity().SidecarId: tmplLaptop, shares.desk.app.Core().Identity().SidecarId: tmplPhone,
	}, progApproval(desktop), shares.desk.writer, shares.desk.answers)
	tmplRecord(closing, "Cleo's vault", cleo.vault, map[sidecar.Id]string{
		cleo.core.Identity().SidecarId: desktop, cleo.app.Core().Identity().SidecarId: tmplPhone,
	}, progApproval(desktop), cleo.writer, cleo.answers)
}

// What the close reads of PROG-2, all on Sam's phone, since he has removed the desktop: the summaries that reached the
// company, the digests in his vault and what he approved.
func (self *prog2Sam) closes(t testing.TB, closing *caseClose) {
	t.Helper()
	phone := self.app.Core()
	closing.Effects().Read(irevMessage, func(ctx context.Context) ([]string, error) {
		mail, err := phone.Mail()
		if err != nil {
			return nil, err
		}
		page, err := mail.ListAddress(ctx, self.mailbox.Address, nil)
		if err != nil {
			return nil, err
		}
		subjects := []string{}
		for _, entry := range page.Entries {
			if entry.RepoId == self.mailbox.MailboxId {
				subjects = append(subjects, entry.Entry.GetSubject())
			}
		}
		return subjects, nil
	})
	closing.Effects().Read(prog2DigestEffect, func(ctx context.Context) ([]string, error) {
		if err := self.answers.Reader().Sync(ctx, self.vault); err != nil {
			return nil, err
		}
		texts := []string{}
		entries, _ := self.answers.Reader().EntriesOfKinds(self.vault, 0, sidecar.RecordKindNote)
		for _, entry := range entries {
			var note protocol.CoordinationBody
			if err := proto.Unmarshal(entry.Body, &note); err != nil {
				return nil, err
			}
			texts = append(texts, note.GetText())
		}
		return texts, nil
	})
	const desktop = "desktop"
	whole := progApproval(desktop)
	// both schedules, the send nobody answered, the one Sam did, and the digest as he changed it
	approvals := slices.Concat(whole, whole, whole[:1], whole, whole)
	tmplRecord(closing, "Sam's vault", self.vault, map[sidecar.Id]string{
		self.core.Identity().SidecarId: desktop, phone.Identity().SidecarId: tmplPhone,
	}, approvals, self.answers)
}
