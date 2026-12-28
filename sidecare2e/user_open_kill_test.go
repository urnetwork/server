//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The kill of OPEN-6: Dana's phone app runs in a process of its own while she types, and that process gets a signal no
// program can answer. Nothing of it closes, flushes or lets go of the draft.
package sidecare2e

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

const (
	// Set to the starting process's id in the process that is the phone's app.
	open6KillChildEnv = "UR_SIDECAR_OPEN6_KILL_CHILD_PID"
	// How long the app's process lives where nobody kills it.
	open6KillChildLimit = 3 * time.Minute
)

// What the phone keeps between two runs of its app, and what Dana does in this one.
type open6KillInput struct {
	ApiUrl      string
	PlatformUrl string
	StateDir    string
	KeyValues   map[string]string
	// her sign-in, for the device the editor's screen is on
	Root    string
	Address string
	// The editor's text by each moment. The last is typed once the others are kept.
	Typed []string
}

// Has the phone's app killed while Dana types in the file, and opens it again on what the phone kept. All but the last
// of typed is in her draft by then. Answers the draft as the laptop lists it.
func (self *userParStack) killPhone(ctx context.Context, t testing.TB, laptop *open6Files, address string, typed []string) *sidecar.ThreadReviewRow {
	t.Helper()
	if err := self.phone.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("end the phone's app: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, executable, "-test.run=^TestE2eUserOpen6$", "-test.timeout="+open6KillChildLimit.String())
	command.SysProcAttr = daemonSession()
	command.Env = append(os.Environ(), open6KillChildEnv+"="+strconv.Itoa(os.Getpid()))
	output, err := os.Create(t.TempDir() + "/app.log")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	command.Stdout, command.Stderr = output, output
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	replies, replyWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer replies.Close()
	command.ExtraFiles = []*os.File{replyWriter}
	if err := command.Start(); err != nil {
		t.Fatalf("start the phone's app: %v", err)
	}
	replyWriter.Close()
	ended := false
	defer func() {
		if !ended {
			command.Process.Kill()
			command.Wait()
		}
	}()
	orders, answers := json.NewEncoder(stdin), json.NewDecoder(replies)
	// the phone's keychain as the app left it, once she has typed
	keys := func(what string) map[string]string {
		t.Helper()
		values := map[string]string{}
		if err := answers.Decode(&values); err != nil || len(values) == 0 {
			told, _ := os.ReadFile(output.Name())
			t.Fatalf("the phone's app ended before %s: %v\n%s", what, err, told)
		}
		return values
	}
	if err := orders.Encode(&open6KillInput{ApiUrl: self.space.GetConfiguredApiUrl(), PlatformUrl: self.space.GetConfiguredPlatformUrl(),
		StateDir: self.phone.settings.StateDir, KeyValues: userBot4PlatformKeys(self.phone.keyStore), Root: strings.TrimPrefix(self.team.Owner.Root, "Bearer "),
		Address: address, Typed: typed}); err != nil {
		t.Fatal(err)
	}
	keys("she typed")
	kept := typed[len(typed)-2]
	var row *sidecar.ThreadReviewRow
	awaitPassiveVaultT3(t, ctx, "the draft of what she typed, on the laptop", func(ctx context.Context) (bool, error) {
		if row = open6Row(t, laptop.review(t), "waiting", open6Title); row == nil {
			return false, nil
		}
		edited, _ := self.heldDraft(ctx, t, row.Id)
		return edited == kept, nil
	})
	if err := orders.Encode(true); err != nil {
		t.Fatal(err)
	}
	values := keys("she typed on")
	if err := command.Process.Kill(); err != nil {
		t.Fatalf("kill the phone's app: %v", err)
	}
	ended = true
	if err := command.Wait(); err == nil {
		t.Fatal("the killed app ended well")
	}
	self.phone.keyStore = &s12SdkKeyStore{values: values}
	openOpen6App(ctx, t, self.phone)
	self.phoneRecord = userBot5ApprovalReplica(ctx, t, self.phone.app, self.laptop, self.vaultId)
	return row
}

// The phone's app in its own process, on the state its last run left. It types as it is told and waits to be killed.
func runOpen6KillChild(t *testing.T) {
	requireUserSdkFixture(t)
	orders, answers := json.NewDecoder(os.Stdin), json.NewEncoder(os.NewFile(3, "replies"))
	input := &open6KillInput{}
	if err := orders.Decode(input); err != nil {
		t.Fatalf("read the phone's state: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), open6KillChildLimit)
	defer cancel()
	sdk.SetExtenderNetworkClientEnabled(false)
	dial := connect.DefaultClientStrategySettings()
	dial.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(ctx, input.ApiUrl, input.PlatformUrl, dial)
	defer space.Close()
	settings := sdk.DefaultSidecarSettings()
	settings.HostClass = sdk.SidecarHostClassIos
	settings.StateDir = input.StateDir
	settings.Components.Add(sdk.SidecarComponentEvs)
	sidecar.UseInferReleaseManifestForTest(t, newUserParModel(t, newUserParClock()).Manifest())
	phone := &userSdkPhone{space: space, settings: settings, keyStore: &s12SdkKeyStore{values: input.KeyValues}}
	phone.device = signInUserSdkDevice(ctx, t, space, input.Root)
	openOpen6App(ctx, t, phone)
	screen := openOpen6Screen(t, open6Phone, phone, nil)
	screen.open(ctx, t, input.Address, "")
	last := len(input.Typed) - 1
	for _, texts := range slices.Collect(slices.Chunk(input.Typed, last)) {
		for _, text := range texts {
			screen.edit(ctx, t, text)
		}
		if err := answers.Encode(userBot4PlatformKeys(phone.keyStore)); err != nil {
			t.Fatal(err)
		}
		// the order to type on, and then none: the kill comes instead
		var more bool
		if err := orders.Decode(&more); err != nil && err != io.EOF {
			t.Fatal(err)
		}
	}
	t.Fatal("nobody killed the phone's app")
}
