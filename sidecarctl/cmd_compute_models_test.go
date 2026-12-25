// `sidecarctl compute models check` over a made-up config checkout: a served file, a refused one and a released one that
// config lacks, each a line of its own, and an exit of 1 for the last two; the command lines refused.

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// One command line's exit code, standard output and standard error.
func runTestSidecarctl(args ...string) (int, string, string) {
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	code := sidecarctlCommands.run(args, stdout, stderr)
	return code, stdout.String(), stderr.String()
}

// The command is found by its three words.
func TestComputeModelsCheckIsRegistered(t *testing.T) {
	command, _ := sidecarctlCommands.find([]string{"compute", "models", "check"})
	if command == nil || command.words != "compute models check" {
		t.Fatal("compute models check is not registered")
	}
}

// A line the command does not take exits 2 with its usage, and an env this process does not run as is refused before
// its config is read.
func TestComputeModelsCheckRefusesBadLines(t *testing.T) {
	for _, args := range [][]string{{}, {"main", "extra"}, {"../main"}, {"main", "--unknown=x"}} {
		code, _, stderr := runTestSidecarctl(append([]string{"compute", "models", "check"}, args...)...)
		if code != 2 || !strings.Contains(stderr, "Usage:") {
			t.Errorf("%q exited %d: %s", args, code, stderr)
		}
	}
	t.Setenv("WARP_ENV", "local")
	if code, _, stderr := runTestSidecarctl("compute", "models", "check", "staging"); code != 1 || !strings.Contains(stderr, "WARP_ENV=staging") {
		t.Fatalf("another env exited %d: %s", code, stderr)
	}
}

// The check reads a config checkout as the api reads its config.
func TestComputeModelsCheckReadsACheckout(t *testing.T) {
	settings := server.DefaultComputeModelConfigStoreSettings()
	settings.Infer.ModelChunkMinByteCount = 1
	root := t.TempDir()
	directory := filepath.Join(root, "all", "models", "2026.12.24+1")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	files := []map[string]any{}
	write := func(name string, data []byte) {
		if err := os.WriteFile(filepath.Join(directory, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"sound.litertlm", "pointer.litertlm"} {
		data := bytes.Repeat([]byte(name), 300)
		index, err := sidecar.InferModelIndexBuild(bytes.NewReader(data), 1024, settings.Infer)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, map[string]any{"name": name, "bytes": index.ByteCount(), "sha256": index.FileSha256(), "index_sha256": index.IndexSha256(), "source_url": "https://publisher.example/" + name})
		write(name+".index.json", index.Bytes())
		if name == "pointer.litertlm" {
			data = []byte("version https://git-lfs.github.com/spec/v1\n")
		}
		write(name, data)
	}
	manifest, err := json.Marshal(map[string]any{"license": "Apache-2.0", "files": files})
	if err != nil {
		t.Fatal(err)
	}
	write("manifest.json", manifest)
	released, err := sidecar.InferReleasedModelFiles()
	if err != nil {
		t.Fatal(err)
	}

	out := &bytes.Buffer{}
	err = runComputeModelsCheck([]string{"main", "--config=" + root}, settings, out)
	if err == nil || !strings.Contains(err.Error(), "are not served") {
		t.Fatalf("a checkout with a pointer and no released file: %v", err)
	}
	fileStates := map[string]string{}
	missingCount := 0
	for _, line := range strings.Split(out.String(), "\n")[1:] {
		if fields := strings.Fields(line); len(fields) == 5 && fields[0] == "missing" {
			missingCount += 1
		} else if len(fields) == 5 && fields[3] == "2026.12.24+1" {
			fileStates[fields[4]] = fields[0]
		}
	}
	if fileStates["sound.litertlm"] != "served" || fileStates["pointer.litertlm"] != "refused" || missingCount != len(released) {
		t.Fatalf("the files are %v, %d missing of %d released:\n%s", fileStates, missingCount, len(released), out.String())
	}
	if !strings.Contains(out.String(), "git lfs") {
		t.Fatalf("nothing says why the pointer is refused:\n%s", out.String())
	}
}
