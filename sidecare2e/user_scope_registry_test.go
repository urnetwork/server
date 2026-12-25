//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-13 (QD-1644, QD-1693; DESIGN-COMPUTE §28.7): two people each add an event to the component they work on, in its
// own registry file, and regenerate in a checkout of their own. The registry's version rises by one for each, the other's
// generated file does not move, and every number given out before keeps its name. A number of someone else's block and a
// field of free text generate nothing. The canaries of both components, the events they had and the ones just added,
// leave no byte in a ring or in the bundle a person would send.
//
// The registry is the repository's, copied; the generator is the one its developers run (support_skill_notes.md); and the
// components' own canaries run through the release's test binary. The generated rows of the added events cannot be
// compiled in the test container, so AddSupportLogCodeForTest puts the same rows into the running registry.
package sidecare2e

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/supportregistry"
)

const (
	userScope13CanaryTest = "TestSupportLogCanariesOfTwoComponentsLeaveNoByte"
	// More than any bundle here holds.
	userScope13BundleMaxByteCount = 16 * 1024 * 1024
)

// What a component must never let into the log: a message, a secret, a place and a version that is none.
var userScope13Canaries = []string{
	"CANARY the dentist moved my appointment to Thursday",
	"sk-canary-Zx9Qw8Er7Ty6Ui5Op4As3Df2",
	"https://calendar.example/CANARY/private?token=canaryquery",
	"1.0-canarysuffix",
}

// The ids of the two things the added events point at. Synthetic.
var userScope13Ids = [][]byte{
	{0x43, 0x41, 0x4e, 0x41, 0x52, 0x59, 0x13, 0x9a, 0x7c, 0x3e, 0x55, 0xd1, 0x08, 0xb2, 0x6f, 0xe4},
	{0x9f, 0x2b, 0x77, 0x13, 0xc4, 0x3d, 0xa8, 0x51, 0xe6, 0x0b, 0x92, 0x4f, 0x13, 0x88, 0xdc, 0x25},
}

// An event one of the two adds to the component they work on.
type userScope13Event struct {
	component string
	name      string
	number    uint32
	severity  string
	fields    []string
}

// The line of the component's registry file that declares it, with a number and field list of the caller's.
func (self *userScope13Event) line(number uint32, fields string) string {
	return fmt.Sprintf("  - {code: %s, number: %d, severity: %s, fields: [%s]}\n", self.name, number, self.severity, fields)
}

// One person's checkout of the registry and what it generates.
type userScope13Checkout struct {
	t         testing.TB
	directory string
}

// A checkout with the registry files of from, generated.
func newUserScope13Checkout(t testing.TB, from string) *userScope13Checkout {
	t.Helper()
	self := &userScope13Checkout{t: t, directory: t.TempDir()}
	if err := os.CopyFS(filepath.Join(self.directory, "support"), os.DirFS(filepath.Join(from, "support"))); err != nil {
		t.Fatal(err)
	}
	self.generate()
	return self
}

// A component's registry file.
func (self *userScope13Checkout) source(component string) string {
	return filepath.Join(self.directory, filepath.FromSlash(supportregistry.Path), component+".yml")
}

// The text of a file in the checkout.
func (self *userScope13Checkout) read(path string) string {
	self.t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		self.t.Fatal(err)
	}
	return string(text)
}

// Writes a file of the checkout.
func (self *userScope13Checkout) write(path string, text string) {
	self.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		self.t.Fatal(err)
	}
}

// The registry, which breaks no rule.
func (self *userScope13Checkout) registry() *supportregistry.Registry {
	self.t.Helper()
	registry, findings := supportregistry.Read(self.directory)
	if registry == nil || len(findings) != 0 {
		self.t.Fatalf("the registry breaks its rules: %q", findings)
	}
	return registry
}

// Generates as the developer's command does, then holds every generated file to the registry as the release's check does.
func (self *userScope13Checkout) generate() {
	self.t.Helper()
	for _, regenerate := range []bool{true, false} {
		if findings := supportregistry.GeneratedFindings(self.directory, regenerate); len(findings) != 0 {
			self.t.Fatalf("generate the registry (%t): %q", regenerate, findings)
		}
	}
}

// Every generated file by its name.
func (self *userScope13Checkout) generated() map[string]string {
	self.t.Helper()
	files := map[string]string{}
	for _, name := range self.registry().GeneratedPaths() {
		files[name] = self.read(filepath.Join(self.directory, name))
	}
	return files
}

// Adds line to the component's codes, which end its file, and counts its version up by one.
func (self *userScope13Checkout) add(component string, line string) {
	self.t.Helper()
	version := self.registry().Components[component].Definitions.Version
	before, after := fmt.Sprintf("\nversion: %d\n", version), fmt.Sprintf("\nversion: %d\n", version+1)
	text := self.read(self.source(component))
	if strings.Count(text, before) != 1 {
		self.t.Fatalf("%s's file does not state its version %d once", component, version)
	}
	self.write(self.source(component), strings.TrimRight(strings.Replace(text, before, after, 1), "\n")+"\n"+line)
}

// Every number the registry has given out, with what it stands for.
func userScope13Assignments(registry *supportregistry.Registry) map[uint32]string {
	assignments := map[uint32]string{}
	define := func(owner string, definitions *supportregistry.Definitions) {
		for _, field := range definitions.Fields {
			assignments[field.Number] += fmt.Sprintf("|%s field %s %s %s%s", owner, field.Name, field.Type, field.Enum, field.Object)
		}
		for name, values := range definitions.Enums {
			for number, value := range values {
				assignments[number] += fmt.Sprintf("|%s enum %s.%s", owner, name, value)
			}
		}
	}
	define("common", &registry.Common.Definitions)
	for _, component := range registry.Common.Components {
		part := registry.Components[component.Name]
		define(component.Name, &part.Definitions)
		for _, code := range part.Codes {
			assignments[code.Number] += fmt.Sprintf("|%s code %s %s %v", component.Name, code.Code, code.Severity, code.Fields)
		}
	}
	// version 2 gave some low numbers to several things, which a map's order must not tell apart
	for number, names := range assignments {
		parts := strings.Split(names, "|")
		slices.Sort(parts)
		assignments[number] = strings.Join(parts, "|")
	}
	return assignments
}

// The names of the files whose text differs between two sets.
func userScope13Changed(before map[string]string, after map[string]string) (names []string) {
	for name := range maps.Keys(after) {
		if before[name] != after[name] {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// SCOPE-13.
func TestE2eUserScope13(t *testing.T) {
	run := newUserVariantRun(t, "SCOPE-13", "default")
	shipped := newUserScope13Checkout(t, userCache2Module(t))
	registry := shipped.registry()
	if registry.Version() != sidecar.SupportLogRegistryVersion {
		t.Fatalf("the registry's version is %d, and the release's %d", registry.Version(), sidecar.SupportLogRegistryVersion)
	}
	assigned, original := userScope13Assignments(registry), shipped.generated()

	// 1. Each adds an event with the next number of the component's own block, and generates alone.
	events := []*userScope13Event{
		{component: "calendar", name: "reminder_missed", severity: "degraded", fields: []string{"release", "entry"}},
		{component: "connections", name: "issuer_changed", severity: "info", fields: []string{"request", "release"}},
	}
	together := newUserScope13Checkout(t, shipped.directory)
	apart := map[string]string{}
	for _, event := range events {
		for _, code := range registry.Components[event.component].Codes {
			event.number = max(event.number, code.Number+1)
		}
		line := event.line(event.number, strings.Join(event.fields, ", "))
		alone := newUserScope13Checkout(t, shipped.directory)
		alone.add(event.component, line)
		alone.generate()
		if version := alone.registry().Version(); version != registry.Version()+1 {
			t.Errorf("%s's event took the registry from version %d to %d", event.component, registry.Version(), version)
		}
		name := supportregistry.GeneratedComponentPath(event.component)
		files := alone.generated()
		if changed := userScope13Changed(original, files); !slices.Equal(changed, []string{name}) {
			t.Errorf("%s's event changed the generated files %v", event.component, changed)
		}
		if want := fmt.Sprintf("%s SupportLogCode = %d", supportregistry.CodeName(event.component, event.name), event.number); !strings.Contains(strings.Join(strings.Fields(files[name]), " "), want) {
			t.Errorf("%s does not declare %q", name, want)
		}
		apart[name] = files[name]
		// each adds to what the other left when the two are merged
		together.add(event.component, line)
	}
	together.generate()
	merged := together.registry()
	if merged.Version() != registry.Version()+len(events) {
		t.Errorf("%d events took the registry from version %d to %d", len(events), registry.Version(), merged.Version())
	}
	files := together.generated()
	if changed := userScope13Changed(original, files); !slices.Equal(changed, slices.Sorted(maps.Keys(apart))) {
		t.Errorf("the two events together changed %v", changed)
	}
	for name, text := range apart {
		if files[name] != text {
			t.Errorf("%s differs once the other's event is there", name)
		}
	}
	now := userScope13Assignments(merged)
	for number, name := range assigned {
		if now[number] != name {
			t.Errorf("the number %d stood for %s, and now for %s", number, name, now[number])
		}
	}
	if len(now) != len(assigned)+len(events) {
		t.Errorf("%d events took %d numbers", len(events), len(now)-len(assigned))
	}

	// 2. A number of the other's block, a number already given and a field of free text are refused, and nothing is written.
	calendar, connections := events[0], events[1]
	text := together.read(together.source(connections.component))
	good := connections.line(connections.number, strings.Join(connections.fields, ", "))
	for _, refused := range []struct {
		what  string
		text  string
		wants []string
	}{
		{what: "a number of the calendar's block", text: strings.Replace(text, good, connections.line(calendar.number+1, "release"), 1),
			wants: []string{fmt.Sprintf("code connections.issuer_changed's number %d is outside its component block", calendar.number+1)}},
		{what: "the number of the calendar's event", text: strings.Replace(text, good, connections.line(calendar.number, "release"), 1),
			wants: []string{fmt.Sprintf("number %d is already assigned to", calendar.number), "is outside its component block"}},
		{what: "a field of free text", text: strings.Replace(text, good, connections.line(connections.number, "reason"), 1) +
			fmt.Sprintf("fields:\n  - {name: reason, number: %d, type: string}\n", connections.number+1),
			wants: []string{`field reason's type "string" is none of enum, count, duration, size, version, boolean, token`}},
	} {
		if refused.text == text {
			t.Fatalf("%s: the registry file did not change", refused.what)
		}
		together.write(together.source(connections.component), refused.text)
		findings := strings.Join(supportregistry.GeneratedFindings(together.directory, true), "\n")
		for _, want := range refused.wants {
			if !strings.Contains(findings, want) {
				t.Errorf("%s was refused with %q, want %q", refused.what, findings, want)
			}
		}
		for name, want := range files {
			if together.read(filepath.Join(together.directory, name)) != want {
				t.Errorf("%s was refused, and %s was written", refused.what, name)
			}
		}
	}
	together.write(together.source(connections.component), text)
	together.generate()

	// The canaries the two components keep for the events they had.
	if passed, output := userCache2Release(t, "", "", "", userScope13CanaryTest); !passed {
		t.Fatalf("a canary of the calendar's or the connections' reached a ring or a bundle:\n%s", output)
	}
	checkUserScope13Ring(t, events)
	run.Complete()
}

// Drives canaries through the added events into a ring, and holds the ring's files and its bundle to the registry: each
// event under its own component's name, with nothing a person wrote.
func checkUserScope13Ring(t testing.TB, events []*userScope13Event) {
	t.Helper()
	for _, event := range events {
		defer sidecar.AddSupportLogCodeForTest(event.component, event.name, event.number, event.severity, event.fields...)()
	}
	directory := filepath.Join(t.TempDir(), "support-log")
	log, err := sidecar.OpenSupportLog(&sidecar.SupportLogArgs{Directory: directory, Settings: sidecar.DefaultSupportSettings()})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	written, refusedCount := map[string]int{}, 0
	for i, event := range events {
		code := sidecar.SupportLogCode(event.number)
		name := event.component + "." + event.name
		if code.String() != name {
			t.Fatalf("the number %d names %q, want %q", event.number, code.String(), name)
		}
		// the token field each event declares, and the one only the other does
		declared, undeclared := sidecar.SupportLogFieldEntry, sidecar.SupportLogFieldRequest
		if i == 1 {
			declared, undeclared = undeclared, declared
		}
		for _, canary := range userScope13Canaries {
			for _, id := range append(slices.Clone(userScope13Ids), []byte(canary)) {
				log.Event(code, sidecar.SupportLogFieldRelease(canary), declared(id))
				log.Event(code, undeclared(id))
				written[name] += 2
				refusedCount += 1
			}
		}
	}
	bundle, err := log.Bundle(&sidecar.SupportLogBundleArgs{Host: &sidecar.SupportLogBundleHost{Version: userScope13Canaries[3], Channel: userScope13Canaries[0]}})
	if err != nil {
		t.Fatal(err)
	}
	log.Close()
	opened, err := sidecar.SupportLogBundleOpen(bundle.Bytes, userScope13BundleMaxByteCount)
	if err != nil {
		t.Fatal(err)
	}
	if want := sidecar.SupportLogRegistryVersion + len(events); opened.Header.Registry != want {
		t.Errorf("the bundle names the registry %d, want %d", opened.Header.Registry, want)
	}
	counts, refusals := map[string]int{}, 0
	for _, event := range opened.Events {
		name := event.Component + "." + event.Code
		if name == sidecar.SupportLogCodeSupportLogFieldRefused.String() {
			refusals += 1
		}
		if _, added := written[name]; !added {
			continue
		}
		counts[name] += 1
		if release, given := event.Fields["release"]; given && release != "invalid" {
			t.Errorf("%s kept the version %v", name, release)
		}
	}
	if !maps.Equal(counts, written) || refusals == 0 {
		t.Errorf("the bundle holds %v and %d refusals, want %v and the %d refused fields told", counts, refusals, written, refusedCount)
	}

	reader, err := gzip.NewReader(bytes.NewReader(bundle.Bytes))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(io.LimitReader(reader, userScope13BundleMaxByteCount))
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string][]byte{"the bundle": bundle.Bytes, "the bundle's text": plain}
	segments, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	ringByteCount := 0
	for _, segment := range segments {
		data, err := os.ReadFile(filepath.Join(directory, segment.Name()))
		if err != nil {
			t.Fatal(err)
		}
		kept["the ring's "+segment.Name()] = data
		ringByteCount += len(data)
	}
	if ringByteCount == 0 {
		t.Fatal("the ring's files hold nothing")
	}
	forms := [][]byte{[]byte("CANARY"), []byte("canary")}
	for _, canary := range userScope13Canaries {
		forms = append(forms, []byte(canary), []byte(hex.EncodeToString([]byte(canary))))
	}
	for _, id := range userScope13Ids {
		forms = append(forms, id, []byte(hex.EncodeToString(id)), []byte(base64.StdEncoding.EncodeToString(id)))
	}
	for where, data := range kept {
		for _, form := range forms {
			if bytes.Contains(data, form) {
				t.Errorf("%s holds %q", where, form)
			}
		}
	}
}
