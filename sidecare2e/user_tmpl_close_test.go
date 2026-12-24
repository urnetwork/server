//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close (README.md) of the template cases: each pull request a template prepared is there once, the vault
// holds the approvals the person gave and no other, each device says what happened, and nothing of hers is readable in
// what a service holds.
package sidecare2e

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// an effect of a case: what a first run delivered, by its repository and its title
	tmplDelivery = "first run's delivery"

	// what the app shows of an installed program's checks and their findings
	tmplChecksPage = "the program's checks"

	// the person's devices
	tmplLaptop = "laptop"
	tmplPhone  = "phone"
)

// One entry of an approval in a vault's signed record: its kind, and the device that signed it.
type tmplEntry struct {
	kind sidecar.RecordKind
	by   string
}

var (
	// The laptop asks, the phone answers, and the laptop uses the yes once.
	tmplAsked    = tmplEntry{kind: sidecar.RecordKindApproval, by: tmplLaptop}
	tmplAnswered = tmplEntry{kind: sidecar.RecordKindApprovalDecision, by: tmplPhone}
	tmplUsed     = tmplEntry{kind: sidecar.RecordKindApprovalUse, by: tmplLaptop}
	tmplApproved = []tmplEntry{tmplAsked, tmplAnswered, tmplUsed}
)

// The close of a template case, made after its qualification and before its world and its folders.
func closeTmpl(t *testing.T, name string, settings *caseCloseSettings) *caseClose {
	t.Helper()
	closing := newCaseClose(t, name, settings)
	closing.leaveOut("every model of the case runs on the person's own device, which charges nothing, and the case holds its calls to its script", sidecartest.CaseCheckMoney)
	return closing
}

// Keeps what one of the person's devices showed for the close, which holds it to each of parts. A world with no close
// keeps nothing.
func (self *tmplWorld) shows(device, surface, text string, parts ...string) {
	if self.closing == nil {
		return
	}
	device = self.person + "'s " + device
	self.closing.Screens().Showed(device, surface, text)
	if len(parts) != 0 {
		self.closing.Screens().Says(device, surface, parts...)
	}
}

// Runs one command at the laptop's terminal, which must print each of parts, and answers what it printed.
func (self *tmplWorld) prints(ctx context.Context, t testing.TB, parts []string, args ...string) string {
	t.Helper()
	text := self.laptop.run(t, ctx, args...)
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Fatalf("ur %s lacks %q:\n%s", strings.Join(args, " "), part, text)
		}
	}
	self.shows(tmplLaptop, "ur "+strings.Join(args, " "), text, parts...)
	return text
}

// The case had this pull request prepared on repository, once.
func (self *tmplWorld) delivers(repository, title string) {
	if self.closing != nil {
		self.closing.Effects().Did(tmplDelivery, repository+": "+title)
	}
}

// Nothing of this title may ever be prepared on repository.
func (self *tmplWorld) deliversNever(repository, title string) {
	self.closing.Effects().Refused(tmplDelivery, repository+": "+title)
}

// The case's last step, while the person's devices are open. calls is how often its script asked a model, approvals is
// what the vault holds of them, oldest first, and private is the text of the case by its kind.
func (self *tmplWorld) closes(ctx context.Context, t testing.TB, calls int, approvals []tmplEntry, private map[string]string) {
	t.Helper()
	if asked, left := len(self.model.Calls()), self.model.Remaining(); asked != calls || left != 0 {
		t.Fatalf("the model was asked %d times, want %d, with %d scripted turns left", asked, calls, left)
	}
	self.closing.Effects().Read(tmplDelivery, func(context.Context) ([]string, error) { return self.host.titles(), nil })
	names := map[sidecar.Id]string{self.laptop.core.Identity().SidecarId: tmplLaptop, self.phoneId: tmplPhone}
	tmplRecord(self.closing, self.person+"'s vault", self.vault, names, approvals, self.writer, self.answers)
	for kind, text := range private {
		self.closing.Plant(self.closing.currentCapture(), kind, text)
	}
	self.closing.finish(ctx, t)
}

// Why no device of Dana's shows her source: what the checks read of it stays in build1.
const tmplHostedUnshown = "it stays in build1 and on the git host, and her devices show the files' names and how many findings there are"

// Says of these kinds of text why none of Dana's devices shows them.
func (self *tmplChecksWorld) unshown(kinds ...string) {
	for _, kind := range kinds {
		self.closing.settings.Privacy.UnshownKindReasons[kind] = tmplHostedUnshown
	}
}

// The case's last step, while Dana's devices are open. calls is how often its script asked a model, approvals is what
// her vault holds of them, oldest first, and private is the text of the case by its kind.
func (self *tmplChecksWorld) closes(ctx context.Context, t testing.TB, calls int, approvals []tmplEntry, private map[string]string) {
	t.Helper()
	if asked, left := len(self.model.Calls()), self.model.Remaining(); asked != calls || left != 0 {
		t.Fatalf("the model was asked %d times, want %d, with %d scripted turns left", asked, calls, left)
	}
	// only a program's own branches: a colleague's change is no effect of the case
	self.closing.Effects().Read(tmplDelivery, func(context.Context) ([]string, error) {
		titles := []string{}
		for _, repository := range self.repositories {
			pulls, err := self.git.Pulls(repository)
			if err != nil {
				return nil, err
			}
			for _, pull := range pulls {
				if strings.HasPrefix(pull.Head, "ur/") {
					titles = append(titles, repository+": "+pull.Title)
				}
			}
		}
		return titles, nil
	})
	roomRecord, err := self.room.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	names := map[sidecar.Id]string{self.laptop.core.Identity().SidecarId: tmplLaptop, self.phone.core.Identity().SidecarId: tmplPhone, self.room.Sidecar().Identity().SidecarId: tmplChecksRunner}
	tmplRecord(self.closing, "Dana's vault", self.vault, names, approvals, self.writer, self.answers, roomRecord)
	for kind, text := range private {
		self.closing.Plant(self.closing.currentCapture(), kind, text)
	}
	self.closing.finish(ctx, t)
}

// The case had this pull request opened on repository, once.
func (self *tmplChecksWorld) delivers(repository, title string) {
	if self.closing != nil {
		self.closing.Effects().Did(tmplDelivery, repository+": "+title)
	}
}

// Nothing of this title may ever be opened on repository.
func (self *tmplChecksWorld) deliversNever(repository, title string) {
	self.closing.Effects().Refused(tmplDelivery, repository+": "+title)
}

// Holds the approvals of a person's vault to want, oldest first, each signed by the device names calls it by. The first
// of readers lists them, and each must stand, verified, in what every other device of the person reads of the vault too.
func tmplRecord(closing *caseClose, name string, vault sidecar.Id, names map[sidecar.Id]string, want []tmplEntry, readers ...*sidecar.SidecarRecord) {
	record := closing.Records().Add(name, func(ctx context.Context) ([]*sidecartest.CaseRecordEntry, error) {
		for _, reader := range readers {
			if err := reader.Flush(ctx); err != nil {
				return nil, err
			}
		}
		for _, reader := range readers {
			if err := reader.Reader().Sync(ctx, vault); err != nil {
				return nil, err
			}
		}
		entries, _ := readers[0].Reader().EntriesOfKinds(vault, 0, sidecar.RecordKindApproval, sidecar.RecordKindApprovalDecision,
			sidecar.RecordKindApprovalCancel, sidecar.RecordKindApprovalUse)
		slices.SortStableFunc(entries, func(a, b *sidecar.RecordReadEntry) int {
			return cmp.Compare(a.Header.Header.GetTimeMillis(), b.Header.Header.GetTimeMillis())
		})
		held := []*sidecartest.CaseRecordEntry{}
		for _, entry := range entries {
			writer, err := sidecar.IdFromBytes(entry.Header.Header.GetWriterSidecarId())
			if err != nil {
				return nil, err
			}
			by := cmp.Or(names[writer], writer.String())
			held = append(held, &sidecartest.CaseRecordEntry{Kind: entry.Kind().String(), Key: "by " + by, Verify: func(context.Context) error {
				if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.BodyBytes()) == 0 {
					return fmt.Errorf("the entry is %s with %d bytes, its body invalid %t", entry.State, len(entry.BodyBytes()), entry.BodyInvalid)
				}
				for index, reader := range readers {
					if !reader.Reader().Holds(vault, entry.Leaf) {
						return fmt.Errorf("the person's device %d of %d does not hold it", index+1, len(readers))
					}
				}
				return nil
			}})
		}
		return held, nil
	})
	if len(want) == 0 {
		record.HoldsNothing("nothing the case did here asks its person for a decision")
	}
	for _, entry := range want {
		record.Holds(entry.kind.String(), "by "+entry.by)
	}
}
