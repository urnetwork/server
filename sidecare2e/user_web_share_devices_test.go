//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WEB-5 (INTEGRATION.md section 7) between stock `ur` devices, on every variant: Dana's laptop shares, Cleo's machine on
// the network gets, and a stranger holds a link too. user_web_share_test.go keeps the hosted publisher's restart and the
// end of a day on a clock the case turns.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// the device names the front's log and the screens know the two people's machines by
	userWeb5Cleo     = "cleo"
	userWeb5Stranger = "stranger"
	// what a get says that ended inside the file
	userWeb5Stopped = "stopped before the file was whole"
)

// The size of the shared file, and how long each step may take.
type userWeb5DevicesSettings struct {
	ReportByteCount int64
	// The end of the share that ends by itself, long enough to see it served first.
	ShortExpires time.Duration
	// How long one get may take, one that is refused among them: the socket's peer silence of 45 s bounds a cut one.
	GetTimeout time.Duration
	// How long a share may take to serve again once its laptop is back, and to go once its time has come.
	ReturnTimeout time.Duration
	// How long the two devices' contracts may take to settle after their daemons stopped.
	SettleTimeout  time.Duration
	SettleInterval time.Duration
	// The most the shares' own frames may add to their files' bytes, as a divisor of those bytes, and beside it the
	// bytes a cut may lose on the way.
	FramingDivisor    int64
	LostMostByteCount int64
	// The contract whose answer a planned cut takes, and how long one that a cut may have left with no report stays
	// unreported before the case lets its deadline pass.
	LostContractByteCount int64
	LostContractQuiet     time.Duration
}

// Long enough for a loaded machine.
func defaultUserWeb5DevicesSettings() *userWeb5DevicesSettings {
	return &userWeb5DevicesSettings{
		ReportByteCount:   4 * 1024 * 1024,
		ShortExpires:      20 * time.Second,
		GetTimeout:        90 * time.Second,
		ReturnTimeout:     2 * time.Minute,
		SettleTimeout:     90 * time.Second,
		SettleInterval:    250 * time.Millisecond,
		FramingDivisor:    4,
		LostMostByteCount: 4 * 1024 * 1024,

		LostContractByteCount: 1024 * 1024,
		LostContractQuiet:     5 * time.Second,
	}
}

// WEB-5 on hosted through the devices store and island run.
func TestE2eUserWeb5Devices(t *testing.T) {
	runUserWeb5Native(t, newUserVariantRun(t, "WEB-5", userVariantHosted))
}

// Dana shares a report by link: one use, then three within a day of which two race for the last, then one whose
// transfer is cut half way and that she ends early, one made while her laptop falls asleep, and one that ends by itself.
// Cleo gets the file whole each time a use is left and is refused each time none is. A stranger with the link reaches
// nothing and spends nothing. On island each machine is a network's store of its own, and Cleo's reaches the laptop
// only once the two are paired. With chaos the cut transfer loses its network once more, where the seed says, and that cut also
// takes the platform's answer to a contract the laptop asked for.
func runUserWeb5Native(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "WEB-5", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		// on store the phone reads the network's log at the close
		settings.Phone, settings.Laptop = run.Variant == userVariantStore, true
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		// the case's free choices come from its seed, so a failed run can be made again
		journey := &userWeb5Journey{
			world: world, run: run, closing: closing, privacy: privacy, settings: defaultUserWeb5DevicesSettings(),
			random: rand.New(rand.NewPCG(run.Seed, 5)), cleo: world.AddNative(ctx, t, userWeb5Cleo), downloads: t.TempDir(),
		}
		journey.writeReport(t)
		journey.keepOnRelay(ctx, t)
		journey.stranger = journey.openStranger(ctx, t)

		// one use
		link := journey.share(ctx, t)
		if run.Variant == userVariantIsland {
			journey.refused(ctx, t, journey.cleo, link, "before pairing.pdf", "no listener")
			journey.pair(ctx, t)
		}
		journey.gets(ctx, t, link, "report.pdf")
		journey.awaitNoShare(ctx, t, link)
		words := journey.refused(ctx, t, journey.cleo, link, "again.pdf", "no listener")
		closing.Screens().Showed(journey.cleo.Name, "second get", words)
		closing.Screens().SaysError(journey.cleo.Name, "second get", "used up", "ask the sharer")

		// three uses within a day
		made := time.Now()
		link = journey.share(ctx, t, "--count=3", "--expires=1d")
		if link.uses != "3" || link.expires.Sub(made.Add(24*time.Hour)).Abs() > time.Minute {
			t.Errorf("ur share add --count=3 --expires=1d answers %s uses until %v", link.uses, link.expires)
		}
		journey.strangerGetsNothing(ctx, t, link)
		if listed := journey.listed(ctx, t, link); !strings.Contains(listed, "3 uses left") || !strings.Contains(listed, filepath.Base(journey.report)) {
			t.Fatalf("ur share lists the share as %q after a stranger tried its link", listed)
		} else {
			closing.Screens().Showed(world.Laptop.Name, "ur share", listed)
			closing.Screens().Says(world.Laptop.Name, "ur share", "3 uses left", filepath.Base(journey.report))
		}
		journey.gets(ctx, t, link, "first of three.pdf")
		journey.gets(ctx, t, link, "second of three.pdf")
		journey.race(ctx, t, link, "racing one.pdf", "racing two.pdf")
		journey.awaitNoShare(ctx, t, link)
		journey.refused(ctx, t, journey.cleo, link, "fourth.pdf", "no listener")

		// a transfer cut half way, then the share ended with a use left
		link = journey.share(ctx, t, "--count=2")
		cutCount := 1
		if run.Chaos {
			cutCount += 1
			run.AddFaults(2)
		}
		// the laptop is out of reach once for each cut and once asleep
		journey.expectUnreached(t, cutCount+1)
		journey.getsAcrossCuts(ctx, t, link, "cut.pdf", cutCount)
		if listed := journey.listed(ctx, t, link); !strings.Contains(listed, "1 uses left") {
			t.Errorf("a get cut %d times left the share as %q", cutCount, listed)
		}
		if output, err := world.Laptop.run(ctx, "share", "rm", link.parsed.Token); err != nil || !strings.Contains(output, "removed") {
			t.Fatalf("ur share rm: %v\n%s", err, output)
		}
		journey.awaitNoShare(ctx, t, link)
		journey.refused(ctx, t, journey.cleo, link, "removed.pdf", "no listener")

		// the laptop asleep
		link = journey.share(ctx, t)
		journey.getsOnceAwake(ctx, t, link, "asleep.pdf")

		// a share whose time comes
		link = journey.share(ctx, t, "--count=0", "--expires="+journey.settings.ShortExpires.String())
		if listed := journey.listed(ctx, t, link); !strings.Contains(listed, ", serving") {
			t.Errorf("ur share lists a new share as %q", listed)
		}
		journey.awaitNoShare(ctx, t, link)
		if early := time.Until(link.expires); time.Second < early {
			t.Errorf("the share ended %v before its time", early)
		}
		journey.refused(ctx, t, journey.cleo, link, "expired.pdf", "no listener")

		world.Laptop.Stop()
		journey.cleo.Stop()
		journey.requireMovedOnce(ctx, t)
		privacy.Check(ctx, t)
		journey.arrangeClose(t)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// One run of the case: Dana's laptop that shares, Cleo and the stranger who get, and the file they get.
type userWeb5Journey struct {
	world    *userVariantWorld
	run      *userVariantRun
	closing  *caseClose
	privacy  *userVariantPrivacy
	settings *userWeb5DevicesSettings
	random   *rand.Rand
	// Cleo's machine on Dana's network, and where she keeps what she gets
	cleo      *userVariantNative
	downloads string
	// a person of another network, with a device there
	stranger *userWeb5Outsider
	// the shared file, its name one of Dana's words, and its first line another
	report    string
	firstLine string
	sum       [sha256.Size]byte
	// how often the file reached Cleo whole
	gotCount int64
	// when the laptop was last let back to its network after a cut, and the contract whose answer a cut took
	backAt         time.Time
	lostContractId server.Id
}

// A person of another network who holds one of Dana's links.
type userWeb5Outsider struct {
	world  *userVariantWorld
	native *userVariantNative
	// the label her own network's links begin with
	label string
}

// What `ur share add` printed.
type userWeb5Link struct {
	text    string
	parsed  *sidecar.ShareLink
	uses    string
	expires time.Time
}

// The report: a line a person reads, then bytes no compression shrinks, the same for one seed.
func (self *userWeb5Journey) writeReport(t testing.TB) {
	t.Helper()
	self.firstLine = self.privacy.Canary("report's words")
	body := make([]byte, self.settings.ReportByteCount)
	if _, err := rand.NewChaCha8([32]byte{5, byte(self.run.Seed)}).Read(body); err != nil {
		t.Fatal(err)
	}
	copy(body, "%PDF-1.7 "+self.firstLine+"\n")
	self.report = filepath.Join(t.TempDir(), self.privacy.Canary("report's name")+".pdf")
	if err := os.WriteFile(self.report, body, 0o600); err != nil {
		t.Fatal(err)
	}
	self.sum = sha256.Sum256(body)
}

// Another person with the link, on a network of her own.
func (self *userWeb5Journey) openStranger(ctx context.Context, t testing.TB) *userWeb5Outsider {
	t.Helper()
	stranger := &userWeb5Outsider{}
	stranger.world, stranger.native = openUserVariantStranger(ctx, t, self.world, userWeb5Stranger)
	own := filepath.Join(t.TempDir(), "own.txt")
	if err := os.WriteFile(own, []byte("a stranger's own file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := self.shareOn(ctx, t, stranger.native, own)
	stranger.label, _, _ = strings.Cut(link.text, ":")
	if output, err := stranger.native.run(ctx, "share", "rm", link.parsed.Token); err != nil {
		t.Fatalf("the stranger's own ur share rm: %v\n%s", err, output)
	}
	return stranger
}

// Dana turns the network's direct links off at her laptop, so what moves goes through the relays: their meter is what the
// case counts each transfer by.
func (self *userWeb5Journey) keepOnRelay(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop := self.world.Laptop
	turning := laptop.Terminal(ctx, t, "admin", "settings", "--direct-links=off")
	turning.Await("[y/N] ")
	turning.Answer("yes")
	if words := strings.Join(strings.Fields(turning.Finish()), " "); !strings.Contains(words, "direct_links: off") {
		t.Fatalf("ur admin settings --direct-links=off answers %q", words)
	}
	networks, err := readUserStartSelectionNetworks(ctx, laptop.s5NativeUr)
	if err != nil || len(networks) != 1 {
		t.Fatalf("the laptop's networks are %+v: %v", networks, err)
	}
	self.cleo.AwaitConfig(ctx, t, networks[0].ConfigPin)
}

// `ur pair add` on the laptop and on Cleo's machine: each opens pairing, both show one number, and each gets its yes.
func (self *userWeb5Journey) pair(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop, cleo := self.world.Laptop, self.cleo
	for _, native := range []*userVariantNative{laptop, cleo} {
		opening := native.Terminal(ctx, t, "pair", "add")
		opening.Await("[y/N] ")
		opening.Answer("yes")
		if words := opening.Finish(); !strings.Contains(words, "pairing is open on this device") {
			t.Fatalf("ur pair add on the %s opened no pairing: %q", native.Name, words)
		}
	}
	offer := func(native *userVariantNative, peer *userVariantNative) (*userVariantTerminal, string) {
		peerId := peer.Binding.SidecarId.String()
		// the other device's open window reaches this one through the platform
		if err := s5Wait(ctx, func() error {
			listed, err := native.run(ctx, "pair", "ls")
			if err == nil && !strings.Contains(listed, peerId) {
				err = fmt.Errorf("it lists %q", listed)
			}
			return err
		}); err != nil {
			t.Fatalf("the %s does not list the %s to pair with: %v\n%s", native.Name, peer.Name, err, native.recentLogs())
		}
		terminal := native.Terminal(ctx, t, "pair", "add", peerId)
		terminal.Await("[y/N] ")
		terminal.Answer("yes")
		// ur pair add sets the number's lines in by four spaces
		return terminal, userVariantNumber(t, strings.ReplaceAll(terminal.Await("[y/N] "), "\n    ", "\n"))
	}
	offering, offered := offer(laptop, cleo)
	accepting, accepted := offer(cleo, laptop)
	if offered != accepted {
		t.Fatalf("the laptop shows the pairing number %s and Cleo's machine %s", offered, accepted)
	}
	offering.Answer("yes")
	offering.Finish()
	accepting.Answer("yes")
	accepting.Finish()
	for _, native := range []*userVariantNative{laptop, cleo} {
		if err := s5Wait(ctx, func() error {
			listed, err := native.run(ctx, "pair", "ls")
			if err == nil && !regexp.MustCompile(`(?m)^\s+paired`).MatchString(listed) {
				err = fmt.Errorf("it lists %q", listed)
			}
			return err
		}); err != nil {
			t.Fatalf("the %s is not paired: %v\n%s", native.Name, err, native.recentLogs())
		}
	}
}

var userWeb5Added = regexp.MustCompile(`(?m)^uses: (\S+); expires (\S+)$`)

// `ur share add` of the report on the laptop.
func (self *userWeb5Journey) share(ctx context.Context, t testing.TB, options ...string) *userWeb5Link {
	t.Helper()
	return self.shareOn(ctx, t, self.world.Laptop, self.report, options...)
}

// `ur share add`, whose link's secret and token no server may hold from then on.
func (self *userWeb5Journey) shareOn(ctx context.Context, t testing.TB, native *userVariantNative, path string, options ...string) *userWeb5Link {
	t.Helper()
	output, err := native.run(ctx, append([]string{"share", "add", path}, options...)...)
	if err != nil {
		t.Fatalf("ur share add on the %s: %v\n%s", native.Name, err, native.recentLogs())
	}
	text, _, _ := strings.Cut(output, "\n")
	link := &userWeb5Link{text: text}
	if link.parsed, err = sidecar.ParseShareLink(text); err != nil {
		t.Fatalf("ur share add's first line: %v", err)
	}
	added := userWeb5Added.FindStringSubmatch(output)
	if added == nil || !strings.Contains(output, "ur share rm "+link.parsed.Token) {
		t.Fatal("ur share add does not say how often, until when and how to end it")
	}
	link.uses = added[1]
	if link.expires, err = time.Parse(time.RFC3339, added[2]); err != nil {
		t.Fatal(err)
	}
	if link.parsed.SidecarId != native.Binding.SidecarId {
		t.Fatalf("the link names %s and not the %s", link.parsed.SidecarId, native.Name)
	}
	for _, capture := range []*sidecartest.PrivacyCapture{self.privacy.Capture, self.closing.currentCapture()} {
		capture.AddSecret("share secret", link.parsed.Secret)
		capture.Forbid("share token", []byte(link.parsed.Token))
	}
	return link
}

// The share's line in `ur share` on the laptop, "" for none.
func (self *userWeb5Journey) listed(ctx context.Context, t testing.TB, link *userWeb5Link) string {
	t.Helper()
	output, err := self.world.Laptop.run(ctx, "share")
	if err != nil {
		t.Fatalf("ur share: %v", err)
	}
	if strings.Contains(output, "#") {
		t.Error("ur share shows a link again")
	}
	for line := range strings.Lines(output) {
		if strings.HasPrefix(line, link.parsed.Token+" ") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// Waits until the laptop serves the share no more.
func (self *userWeb5Journey) awaitNoShare(ctx context.Context, t testing.TB, link *userWeb5Link) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.ReturnTimeout)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		if listed := self.listed(ctx, t, link); listed != "" {
			return fmt.Errorf("the laptop lists %q", listed)
		}
		return nil
	}); err != nil {
		t.Fatalf("the share did not end: %v", err)
	}
}

// `ur share get - <path>` with link on its stdin, as a script or a paste gives it.
func (self *userWeb5Journey) get(ctx context.Context, native *userVariantNative, link string, path string) (string, error) {
	getCtx, cancel := context.WithTimeout(ctx, self.settings.GetTimeout)
	defer cancel()
	command := native.command(getCtx, "share", "get", "-", path)
	command.Stdin = strings.NewReader(link + "\n")
	output, err := command.CombinedOutput()
	if getCtx.Err() != nil {
		err = errors.Join(getCtx.Err(), err)
	}
	return string(output), err
}

// Where Cleo keeps what she gets under a name.
func (self *userWeb5Journey) path(name string) string {
	return filepath.Join(self.downloads, name)
}

// Cleo gets the report whole.
func (self *userWeb5Journey) gets(ctx context.Context, t testing.TB, link *userWeb5Link, name string) {
	t.Helper()
	words, err := self.get(ctx, self.cleo, link.text, self.path(name))
	if err != nil {
		t.Fatalf("Cleo's ur share get to %s: %v\n%s\n%s\nthe laptop's daemon:\n%s", name, err, words, self.cleo.recentLogs(), self.world.Laptop.recentLog())
	}
	self.requireGot(t, name, words)
}

// The file stands under its name alone, whole.
func (self *userWeb5Journey) requireGot(t testing.TB, name string, words string) {
	t.Helper()
	path := self.path(name)
	if !strings.Contains(words, "got "+path) {
		t.Errorf("ur share get does not say it got the file: %q", words)
	}
	body, err := os.ReadFile(path)
	if err != nil || sha256.Sum256(body) != self.sum {
		t.Fatalf("%s holds %d other bytes: %v", name, len(body), err)
	}
	for _, suffix := range []string{".part", ".part.id"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s%s is still there: %v", name, suffix, err)
		}
	}
	self.gotCount += 1
	self.closing.Effects().Did("report received", name)
}

// A get that yields no file, for one of causes, and says what to do.
func (self *userWeb5Journey) refused(ctx context.Context, t testing.TB, native *userVariantNative, link *userWeb5Link, name string, causes ...string) string {
	t.Helper()
	words, err := self.get(ctx, native, link.text, self.path(name))
	self.requireRefused(t, name, words, err, causes...)
	if !strings.Contains(words, "ask the sharer") {
		t.Errorf("the refusal gives no next step: %q", words)
	}
	return words
}

// Fails unless a get was refused for one of the causes and left no file.
func (self *userWeb5Journey) requireRefused(t testing.TB, name string, words string, err error, causes ...string) {
	t.Helper()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !slices.ContainsFunc(causes, func(cause string) bool { return strings.Contains(words, cause) }) {
		t.Fatalf("a get to %s that has no use was not refused for %q: %v\n%s", name, causes, err, words)
	}
	if _, err := os.Stat(self.path(name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused get left %s: %v", name, err)
	}
	self.closing.Effects().Refused("report received", name)
}

// A stranger's device takes the link as Dana made it, and then as one of its own network, where its daemon does dial.
func (self *userWeb5Journey) strangerGetsNothing(ctx context.Context, t testing.TB, link *userWeb5Link) {
	t.Helper()
	native := self.stranger.native
	words, err := self.get(ctx, native, link.text, self.path("stranger.pdf"))
	self.requireRefused(t, "stranger.pdf", words, err, "hosts no network by that name")
	self.closing.Screens().Showed(native.Name, "get", words)
	self.closing.Screens().SaysError(native.Name, "get", "hosts no network by that name", "the sharer's network")
	_, rest, _ := strings.Cut(link.text, ":")
	words, err = self.get(ctx, native, self.stranger.label+":"+rest, self.path("stranger, relabelled.pdf"))
	self.requireRefused(t, "stranger, relabelled.pdf", words, err, "no listener")
}

// Two gets at once for a share's last use: one has the file, the other is refused.
func (self *userWeb5Journey) race(ctx context.Context, t testing.TB, link *userWeb5Link, names ...string) {
	t.Helper()
	type outcome struct {
		name  string
		words string
		err   error
	}
	outcomes := make(chan *outcome, len(names))
	for _, name := range names {
		go func() {
			words, err := self.get(ctx, self.cleo, link.text, self.path(name))
			outcomes <- &outcome{name: name, words: words, err: err}
		}()
	}
	won := 0
	for range names {
		each := <-outcomes
		if each.err == nil {
			won += 1
			self.requireGot(t, each.name, each.words)
			continue
		}
		// it may meet the share as the other's end closes it
		self.requireRefused(t, each.name, each.words, each.err, "uses are spent", "no listener", "refused the get")
	}
	if won != 1 {
		t.Fatalf("%d of two racing gets had the last use", won)
	}
}

// A get whose laptop loses its network inside the file, cutCount times. Each time the get ends by itself, says so and
// keeps what came; once the laptop is back the same command goes on from there.
func (self *userWeb5Journey) getsAcrossCuts(ctx context.Context, t testing.TB, link *userWeb5Link, name string, cutCount int) {
	t.Helper()
	path := self.path(name)
	heldByteCount := int64(0)
	for cut := range cutCount {
		left, keptByteCount := self.settings.ReportByteCount-heldByteCount, heldByteCount
		laptopSent := func() int64 { return self.world.Ingress.sentSoFar()[self.world.Laptop.Name] }
		backAt := laptopSent()
		var begunAt atomic.Int64
		// Counted once Cleo has more of the file than before: a laptop back from a cut first sends again what it had on
		// the way then. What is on its way as the count starts is within the stream's window, 256 KiB, so that and half
		// of what is left are less than all of it.
		done := self.world.Ingress.CutAfterBegun(self.world.Laptop.Name, left/4+self.random.Int64N(left/4), func() bool {
			part, err := os.Stat(path + ".part")
			if err != nil || part.Size() <= keptByteCount {
				return false
			}
			begunAt.CompareAndSwap(0, laptopSent())
			return true
		})
		type outcome struct {
			words string
			err   error
		}
		ended := make(chan *outcome, 1)
		go func() {
			each := &outcome{}
			backCtx, cancel := context.WithTimeout(ctx, self.settings.ReturnTimeout)
			defer cancel()
			if err := s5Wait(backCtx, func() error {
				each.words, each.err = self.get(ctx, self.cleo, link.text, path)
				if 0 < cut && each.err != nil && !strings.Contains(each.words, userWeb5Stopped) {
					// the laptop is not back among the network's listeners yet
					return each.err
				}
				return nil
			}); err != nil {
				each.err = err
			}
			ended <- each
		}()
		select {
		case <-done:
		case each := <-ended:
			t.Fatalf("cut %d: the get ended before the laptop's network did: %v\n%s", cut, each.err, each.words)
		case <-ctx.Done():
			t.Fatalf("cut %d: the laptop sent too little of the file: %v", cut, ctx.Err())
		}
		each := <-ended
		if each.err == nil || !strings.Contains(each.words, userWeb5Stopped) || !strings.Contains(each.words, "ur share get again") {
			t.Fatalf("cut %d: a get from a laptop that went away ended with %v\n%s\n%s", cut, each.err, each.words, self.world.Laptop.recentLog())
		}
		part, err := os.Stat(path + ".part")
		if err != nil {
			t.Fatal(err)
		}
		if part.Size() <= heldByteCount || self.settings.ReportByteCount <= part.Size() {
			t.Fatalf("cut %d: the get keeps %d bytes, after %d", cut, part.Size(), heldByteCount)
		}
		t.Logf("cut %d: the laptop sent %d bytes until the get went on past %d, and Cleo keeps %d", cut, begunAt.Load()-backAt, heldByteCount, part.Size())
		heldByteCount = part.Size()
		if 0 < cut {
			self.loseContractAnswer(ctx, t)
		}
		self.backAt = server.NowUtc()
		self.world.Ingress.SetOffline(self.world.Laptop.Name, false)
	}
	self.getsOnceBack(ctx, t, link, name)
}

// What a daemon's log says when something went wrong: its error lines (sidecar/cli's urStderrLogger), and what the
// runtime prints as it ends a process.
var userWeb5DaemonErrors = regexp.MustCompile(`(?m)^(?:E |panic: |fatal error: ).*$`)

// Accounts for what the laptop may still have to send Cleo's machine when it is out of reach: no contract is signed for
// it within connect's 30 s, and the session it began for it ends unanswered after a minute. Whether it
// had something to send is a race with the cut, so each may be missing. Its log says nothing of the kind before the
// first outage.
func (self *userWeb5Journey) expectUnreached(t testing.TB, outageCount int) {
	t.Helper()
	laptop := self.world.Laptop
	log, err := os.ReadFile(laptop.profile.log)
	if err != nil {
		t.Fatal(err)
	}
	if lines := userWeb5DaemonErrors.FindAllString(string(log), -1); len(lines) != 0 {
		t.Errorf("the laptop's daemon logged errors before it was ever out of reach: %q", lines)
	}
	laptopId, cleoId := laptop.Binding.ClientId.String(), self.cleo.Binding.ClientId.String()
	for _, end := range [][2]string{
		{"the laptop had something to send Cleo's machine while it was out of reach",
			`^E \[s\]` + laptopId + `->\[\]\.\.\.` + cleoId + ` s\([0-9a-f-]+\) exit could not create contract\.$`},
		{"the laptop began a session with Cleo's machine while it was out of reach",
			`^E \[tls\]` + laptopId + ` client c=false ` + cleoId + caseHandshakeUnanswered},
	} {
		if err := self.closing.Surprises().Expect(end[0], sidecartest.CaseSurpriseError, end[1], 0, outageCount); err != nil {
			t.Fatal(err)
		}
	}
}

// The same get until the laptop serves again. Its output keeps one get's id, so asking again spends nothing more.
func (self *userWeb5Journey) getsOnceBack(ctx context.Context, t testing.TB, link *userWeb5Link, name string) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.ReturnTimeout)
	defer cancel()
	got := ""
	if err := s5Wait(waitCtx, func() error {
		words, err := self.get(waitCtx, self.cleo, link.text, self.path(name))
		if err != nil {
			return fmt.Errorf("%w: %s", err, words)
		}
		got = words
		return nil
	}); err != nil {
		t.Fatalf("Cleo did not get %s once the laptop was back: %v\n%s", name, err, self.world.Laptop.recentLog())
	}
	self.requireGot(t, name, got)
}

// The laptop falls asleep with its share still listed. A get then ends by itself with no file, and spends nothing:
// once the laptop wakes, the share's one use is there.
func (self *userWeb5Journey) getsOnceAwake(ctx context.Context, t testing.TB, link *userWeb5Link, name string) {
	t.Helper()
	laptop := newCaseComputer(t, self.closing, self.world.Laptop.Name, &exec.Cmd{Process: self.world.Laptop.process}, nil)
	if err := laptop.sleep(ctx); err != nil {
		t.Fatal(err)
	}
	words, err := self.get(ctx, self.cleo, link.text, self.path("while asleep.pdf"))
	self.requireRefused(t, "while asleep.pdf", words, err, "no listener", "refused the get")
	if err := laptop.wake(ctx); err != nil {
		t.Fatal(err)
	}
	self.getsOnceBack(ctx, t, link, name)
	self.awaitNoShare(ctx, t, link)
}

// What a cut does to a contract the laptop asks for as its network goes: the platform has made it, and the answer reaches
// nobody, so neither end ever uses it or reports on it.
func (self *userWeb5Journey) loseContractAnswer(ctx context.Context, t testing.TB) {
	t.Helper()
	frames, err := controller.CreateContract(ctx, server.Id(self.world.Laptop.Binding.ClientId), &protocol.CreateContract{
		DestinationId:     server.Id(self.cleo.Binding.ClientId).Bytes(),
		TransferByteCount: uint64(self.settings.LostContractByteCount),
	}, connect.DefaultContractManagerSettings())
	if err != nil || len(frames) == 0 {
		t.Fatalf("the platform answered the laptop's contract with %d frames: %v", len(frames), err)
	}
	message, err := connect.FromFrame(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	result, ok := message.(*protocol.CreateContractResult)
	if !ok || result.Error != nil || result.Contract == nil {
		t.Fatalf("the platform made the laptop no contract to lose: %v", message)
	}
	stored := &protocol.StoredContract{}
	if err := proto.Unmarshal(result.Contract.StoredContractBytes, stored); err != nil {
		t.Fatal(err)
	}
	self.lostContractId = server.RequireIdFromBytes(stored.ContractId)
}

// The laptop's contracts, once its daemon and Cleo's have stopped, carried each file Cleo got once: at least its bytes,
// and no more than their framing and what the cuts lost on the way beside them. Each closes as its ends report on it. One
// that the platform made as a cut took the laptop's network may have no end that heard of it: nothing rode it, and the
// platform's own sweep closes it, with nothing moved, once its deadline has passed.
func (self *userWeb5Journey) requireMovedOnce(ctx context.Context, t testing.TB) {
	t.Helper()
	want := self.gotCount * self.settings.ReportByteCount
	most := want + want/self.settings.FramingDivisor + self.settings.LostMostByteCount
	settleCtx, cancel := context.WithTimeout(ctx, self.settings.SettleTimeout)
	defer cancel()
	tick := time.NewTicker(self.settings.SettleInterval)
	defer tick.Stop()
	laptopId := connect.Id(self.world.Laptop.Binding.ClientId)
	var lostSince time.Time
	swept := false
	for {
		contracts, err := itBridgeRelayedContracts(ctx, self.world.Network.NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		moved, open, lostCount := int64(0), []string{}, 0
		for _, contract := range contracts {
			if connect.Id(contract.SourceId) != laptopId {
				continue
			}
			if contract.Open {
				open = append(open, fmt.Sprintf("%s to %s of %d bytes, made at %v, close reports %v, checkpoints %v", contract.ContractId,
					contract.DestinationId, contract.TransferByteCount, contract.CreateTime, contract.CloseReports, contract.CheckpointReports))
				if len(contract.CloseReports) == 0 && contract.CreateTime.Before(self.backAt) {
					lostCount += 1
				}
			}
			if contract.ContractId == self.lostContractId && (!contract.Open && !swept || contract.SettledByteCount() != 0) {
				t.Fatalf("the contract nobody heard of is open %t with %d bytes before its deadline", contract.Open, contract.SettledByteCount())
			}
			moved += contract.SettledByteCount()
		}
		if want <= moved && len(open) == 0 {
			if most < moved {
				t.Errorf("the laptop moved %d bytes for %d gets of %d, over %d", moved, self.gotCount, self.settings.ReportByteCount, most)
			}
			t.Logf("the laptop moved %d bytes for %d gets of %d", moved, self.gotCount, self.settings.ReportByteCount)
			return
		}
		if len(open) != lostCount || swept {
			lostSince = time.Time{}
		} else if lostSince.IsZero() {
			lostSince = time.Now()
		} else if self.settings.LostContractQuiet <= time.Since(lostSince) {
			// the deadline of what was made before the laptop was back, as CloseExpiredContracts passes it
			closedCount, err := model.ForceCloseOpenContractIds(ctx, self.backAt, 1024, 1, 0, 0)
			if err != nil || closedCount < int64(lostCount) {
				t.Fatalf("the platform's sweep closed %d contracts of %d that a cut left with no report: %v\n%s", closedCount, lostCount, err,
					strings.Join(open, "\n"))
			}
			t.Logf("the platform's sweep closed %d contracts, %d of them the laptop's that a cut left with no report", closedCount, lostCount)
			swept = true
			continue
		}
		select {
		case <-tick.C:
		case <-settleCtx.Done():
			t.Fatalf("the laptop's contracts settle %d bytes with %d open, for %d gets of %d; the laptop was back from its last cut at %v; open, Cleo's client being %s:\n%s",
				moved, len(open), self.gotCount, self.settings.ReportByteCount, self.backAt, self.cleo.Binding.ClientId, strings.Join(open, "\n"))
		}
	}
}

// What the shared close reads: the files Cleo has and no other, the bytes on Dana's balance and none on the stranger's,
// a log that a share writes nothing to, and Dana's words on Cleo's screen alone.
func (self *userWeb5Journey) arrangeClose(t testing.TB) {
	t.Helper()
	world, closing := self.world, self.closing
	closing.Effects().Read("report received", func(ctx context.Context) ([]string, error) {
		entries, err := os.ReadDir(self.downloads)
		if err != nil {
			return nil, err
		}
		names := []string{}
		for _, entry := range entries {
			// what a refused get leaves is no file of the report's
			if !strings.HasSuffix(entry.Name(), ".part") && !strings.HasSuffix(entry.Name(), ".part.id") {
				names = append(names, entry.Name())
			}
		}
		return names, nil
	})
	closing.Screens().Reads(self.cleo.Name, "report", func(ctx context.Context) (string, error) {
		body, err := os.ReadFile(self.path("report.pdf"))
		if err != nil {
			return "", err
		}
		line, err := bufio.NewReader(bytes.NewReader(body)).ReadString('\n')
		return line, err
	})
	closing.Screens().Says(self.cleo.Name, "report", self.firstLine)

	network, stranger := world.Network, self.stranger.world.Network
	ledger := closing.transferLedger(network, stranger)
	ledger.DrawsAtLeast(sidecar.QuotaMeterRelay+" "+network.Name, network.Name, self.gotCount*self.settings.ReportByteCount)
	// the stranger's relay carries what her own devices compare on hosted, which the close bounds, and nothing on island
	deviceNames := map[sidecar.Id]string{world.Laptop.Binding.SidecarId: world.Laptop.Name, self.cleo.Binding.SidecarId: self.cleo.Name}
	switch self.run.Variant {
	case userVariantHosted:
		for _, name := range []string{network.Name, stranger.Name} {
			// the config a device reads and files, which the case does not steer
			ledger.DrawsAtMost(sidecar.QuotaMeterEvs+" "+name, name, closing.settings.RelayMostByteCount)
		}
		deviceNames[world.Owner.Sidecar().Identity().SidecarId] = "owner"
		record := closing.authorityRecord(network.Name, world.Owner.Follower().Client(), deviceNames)
		record.Holds("sidecar_admit", "by owner")
		record.Holds("sidecar_admit", "by owner")
		return
	case userVariantStore:
		core := world.Phone.app.Core()
		deviceNames[world.Nas.Binding.SidecarId], deviceNames[core.Identity().SidecarId] = "nas", "phone"
		record := closing.authorityRecord(network.Name, core.ConfigFollower().Client(), deviceNames)
		record.Holds("indexer_set", "by nas")
		for range 3 {
			record.Holds("sidecar_admit", "by nas")
		}
	default:
		closing.leaveOut("each island's log is on its own `ur` alone, which verified it, and WEB-5 on store and hosted reads one a share left as it was",
			sidecartest.CaseCheckRecord)
	}
	sidecarIds := []sidecar.Id{}
	for sidecarId := range deviceNames {
		sidecarIds = append(sidecarIds, sidecarId)
	}
	closing.keepsItsOwnStore(network, sidecarIds)
	closing.keepsItsOwnStore(stranger, []sidecar.Id{self.stranger.native.Binding.SidecarId})
	for _, name := range []string{network.Name, stranger.Name} {
		ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+name, name)
	}
}
