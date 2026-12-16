// `sidecarctl compute policy scan-corpus`, the release disclosure scan's matcher, on synthetic release strings and a
// synthetic registry: its statuses for a clean stream, a match, a broken registry and a malformed stream, and that
// nothing it prints repeats a string, an entry or the registry's path.

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A registry holding text, in a directory whose name marks it, with the settings that read it.
func testComputePolicyScanSettings(t *testing.T, registry string) *computePolicyCommandSettings {
	t.Helper()
	settings := defaultComputePolicyCommandSettings()
	settings.productionDenyFile = filepath.Join(t.TempDir(), "scan-registry-path-fixture")
	if err := os.WriteFile(settings.productionDenyFile, []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	return settings
}

// The statuses of the scanner's protocol, each with what it must and must not say.
func TestComputePolicyScanCorpus(t *testing.T) {
	const registry = "Fixture registry entry\nSecond fixture word\n"
	cases := []struct {
		name   string
		input  string
		status int
		says   string
	}{
		{name: "clean", input: "\"example.json\"\n\"A synthetic sentence.\"\n\"\"\n\"Une phrase synth\u00e9tique.\"\n", status: computePolicyScanClean},
		{name: "escaped clean", input: "\"line one\\nline two \\u00e9\"\n", status: computePolicyScanClean},
		{name: "match", input: "\"example.json\"\n\"A string naming the fixture-registry ENTRY here.\"\n", status: computePolicyScanMatch, says: "line 2: "},
		{name: "second entry escaped", input: "\"second\\u0020fixture_word\"\n", status: computePolicyScanMatch, says: "registry line 2"},
		{name: "match with an invisible character", input: "\"Fixture regis\u00adtry entry\"\n", status: computePolicyScanMatch, says: "registry line 1"},
		{name: "no string at all", input: "", status: computePolicyScanInvalid, says: "nothing was scanned"},
		{name: "a number", input: "\"clean\"\n17\n", status: computePolicyScanInvalid, says: "line 2"},
		{name: "null", input: "null\n", status: computePolicyScanInvalid},
		{name: "an object", input: "{\"key\": \"value\"}\n", status: computePolicyScanInvalid},
		{name: "two strings on a line", input: "\"one\" \"two\"\n", status: computePolicyScanInvalid},
		{name: "invalid UTF-8", input: "\"bad \xff byte\"\n", status: computePolicyScanInvalid},
		{name: "a raw carriage return", input: "\"clean\"\r\n", status: computePolicyScanInvalid},
		{name: "ending inside a line", input: "\"clean\"\n\"partial", status: computePolicyScanInvalid, says: "end inside line 2"},
		{name: "ending without a newline", input: "\"clean\"", status: computePolicyScanInvalid},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			settings := testComputePolicyScanSettings(t, registry)
			out := &bytes.Buffer{}
			status, err := scanComputePolicyCorpus(settings, strings.NewReader(test.input), out)
			if status != test.status {
				t.Fatalf("status %d, want %d: %v", status, test.status, err)
			}
			if test.status == computePolicyScanClean {
				if err != nil || !strings.Contains(out.String(), "hold no staging-only identifier") {
					t.Errorf("clean: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.says) {
				t.Errorf("%v; want it to say %q", err, test.says)
			}
			message := strings.ToLower(err.Error() + out.String())
			for _, private := range []string{"fixture registry", "fixture word", "registry-path-fixture", "naming", "partial"} {
				if strings.Contains(message, private) {
					t.Errorf("the refusal repeats %q: %s", private, message)
				}
			}
		})
	}
}

// The registry missing, unreadable or invalid is status 66 whatever the strings, and a match counts only once the
// registry reads.
func TestComputePolicyScanCorpusRegistry(t *testing.T) {
	input := "\"A synthetic sentence.\"\n"
	settings := testComputePolicyScanSettings(t, "Fixture registry entry\n")
	settings.productionDenyFile = ""
	if status, err := scanComputePolicyCorpus(settings, strings.NewReader(input), &bytes.Buffer{}); status != computePolicyScanInvalidRegistry ||
		!strings.Contains(err.Error(), "set "+computePolicyProductionDenyFileEnv) {
		t.Errorf("unset: %d, %v", status, err)
	}
	settings.productionDenyFile = "relative-registry-path-fixture"
	if status, _ := scanComputePolicyCorpus(settings, strings.NewReader(input), &bytes.Buffer{}); status != computePolicyScanInvalidRegistry {
		t.Errorf("relative: %d", status)
	}
	for _, registry := range []string{"", "\n", "Fixture registry entry\n\n", "--\n", "Fixture registry entry\nfixture-registry ENTRY\n", "\ufeffFixture registry entry\n"} {
		settings := testComputePolicyScanSettings(t, registry)
		status, err := scanComputePolicyCorpus(settings, strings.NewReader(input), &bytes.Buffer{})
		if status != computePolicyScanInvalidRegistry {
			t.Errorf("%q: %d, %v", registry, status, err)
		}
		if err != nil && strings.Contains(err.Error(), "registry-path-fixture") {
			t.Errorf("%q: the refusal names the registry's path", registry)
		}
	}
	// the registry is refused before a stream that would also be refused is read
	broken := testComputePolicyScanSettings(t, "")
	if status, _ := scanComputePolicyCorpus(broken, strings.NewReader("17\n"), &bytes.Buffer{}); status != computePolicyScanInvalidRegistry {
		t.Errorf("a broken registry and a broken stream: %d", status)
	}
}

// The stream's bound holds at its exact size, and one byte past it is refused.
func TestComputePolicyScanCorpusBound(t *testing.T) {
	input := "\"A synthetic sentence.\"\n\"Another.\"\n"
	settings := testComputePolicyScanSettings(t, "Fixture registry entry\n")
	settings.scanMaxInputByteCount = int64(len(input))
	settings.scanReadByteCount = 16
	if status, err := scanComputePolicyCorpus(settings, strings.NewReader(input), &bytes.Buffer{}); status != computePolicyScanClean {
		t.Errorf("at the bound: %d, %v", status, err)
	}
	settings.scanMaxInputByteCount -= 1
	if status, err := scanComputePolicyCorpus(settings, strings.NewReader(input), &bytes.Buffer{}); status != computePolicyScanInvalid ||
		!strings.Contains(err.Error(), "past") {
		t.Errorf("past the bound: %d, %v", status, err)
	}
	settings.scanMaxInputByteCount = 0
	if status, _ := scanComputePolicyCorpus(settings, strings.NewReader(input), &bytes.Buffer{}); status != computePolicyScanInvalid {
		t.Errorf("no bound: %d", status)
	}
}

// The command takes no argument, and its usage line says the strings come on standard input.
func TestComputePolicyScanCorpusTakesNoArguments(t *testing.T) {
	err := runComputePolicyScanCorpus([]string{"extra"}, &bytes.Buffer{})
	usage := &sidecarctlUsageError{}
	if err == nil || !strings.Contains(err.Error(), "standard input") || !errors.As(err, &usage) {
		t.Errorf("an argument: %v", err)
	}
}
