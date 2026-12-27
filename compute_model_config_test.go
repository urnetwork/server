package server

// The api's model files from config: every version's files served by their SHA-256, each checked once before it answers,
// one that is not what its manifest says never served, and a file read only through what was opened.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
)

// Writes a version of config's models under root: data's file as name with its index, and its manifest.
func writeTestComputeModelVersion(t testing.TB, root string, version string, settings *ComputeModelConfigStoreSettings, nameData map[string][]byte) map[string]*sidecar.InferModelIndex {
	t.Helper()
	directory := filepath.Join(root, "models", version)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := &computeModelConfigVersion{}
	nameIndexes := map[string]*sidecar.InferModelIndex{}
	for name, data := range nameData {
		index, err := sidecar.InferModelIndexBuild(bytes.NewReader(data), 1024, settings.Infer)
		if err != nil {
			t.Fatal(err)
		}
		nameIndexes[name] = index
		manifest.Files = append(manifest.Files, &computeModelConfigEntry{
			Name: name, ByteCount: index.ByteCount(), Sha256: index.FileSha256(), IndexSha256: index.IndexSha256(),
		})
		for path, content := range map[string][]byte{name: data, name + computeModelConfigIndexSuffix: index.Bytes()} {
			if err := os.WriteFile(filepath.Join(directory, path), content, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "manifest.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return nameIndexes
}

func testComputeModelConfigSettings() *ComputeModelConfigStoreSettings {
	settings := DefaultComputeModelConfigStoreSettings()
	settings.Infer.ModelChunkMinByteCount = 1
	return settings
}

// The store over root as an env's config home, read as Config reads it.
func newTestComputeModelConfigStore(root string, settings *ComputeModelConfigStoreSettings) *ComputeModelConfigStore {
	return NewComputeModelConfigStore(func(relPath string) ([]string, error) {
		return ResolveResourcePaths(root, "test", relPath)
	}, settings)
}

func waitTestComputeModelConfigStore(t testing.TB, store *ComputeModelConfigStore) {
	t.Helper()
	select {
	case <-store.Check():
	case <-time.After(time.Minute):
		t.Fatal("the files' check did not end")
	}
}

func readTestComputeModelObject(t testing.TB, reader io.ReadCloser, err error) []byte {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Both versions' files are served, each whole by its chunks, and the file both hold once; taking the older version and
// even the file away does not end what this process serves.
func TestComputeModelConfigStoreServesEveryVersion(t *testing.T) {
	root := t.TempDir()
	settings := testComputeModelConfigSettings()
	both := bytes.Repeat([]byte("both"), 700)
	older := bytes.Repeat([]byte("older"), 500)
	newer := bytes.Repeat([]byte("newer"), 900)
	olderIndexes := writeTestComputeModelVersion(t, root, "2026.12.24+1", settings, map[string][]byte{"both.litertlm": both, "older.litertlm": older})
	newerIndexes := writeTestComputeModelVersion(t, root, "2027.1.5+2", settings, map[string][]byte{"both.litertlm": both, "newer.litertlm": newer})

	store := newTestComputeModelConfigStore(root, settings)
	waitTestComputeModelConfigStore(t, store)
	if err := os.RemoveAll(filepath.Join(root, "models", "2026.12.24+1")); err != nil {
		t.Fatal(err)
	}
	for _, file := range []struct {
		index *sidecar.InferModelIndex
		data  []byte
	}{
		{olderIndexes["older.litertlm"], older}, {newerIndexes["newer.litertlm"], newer}, {newerIndexes["both.litertlm"], both},
	} {
		sha256Text := file.index.FileSha256()
		indexSha256, err := store.IndexSha256(t.Context(), sha256Text)
		if err != nil || indexSha256 != file.index.IndexSha256() {
			t.Fatalf("%s's index is %q, %v", sha256Text, indexSha256, err)
		}
		reader, err := store.OpenIndex(t.Context(), sha256Text)
		if data := readTestComputeModelObject(t, reader, err); !bytes.Equal(data, file.index.Bytes()) {
			t.Fatalf("%s's index is not config's bytes", sha256Text)
		}
		whole := []byte{}
		for n := range file.index.ChunkCount() {
			reader, err := store.OpenChunk(t.Context(), sha256Text, n)
			whole = append(whole, readTestComputeModelObject(t, reader, err)...)
		}
		if !bytes.Equal(whole, file.data) {
			t.Fatalf("%s's chunks do not make the file", sha256Text)
		}
		for _, n := range []int{-1, file.index.ChunkCount()} {
			if _, err := store.OpenChunk(t.Context(), sha256Text, n); !errors.Is(err, handler.ErrComputeModelObjectAbsent) {
				t.Fatalf("chunk %d answered %v", n, err)
			}
		}
	}
	files, _, err := store.Files(t.Context())
	if err != nil || len(files) != 3 {
		t.Fatalf("the store lists %d files, %v", len(files), err)
	}
	for _, file := range files {
		if want := map[bool]string{true: "2026.12.24+1", false: "2027.1.5+2"}[file.Name == "older.litertlm"]; file.Err != nil || file.Version != want {
			t.Errorf("%s is served from %s, %v", file.Name, file.Version, file.Err)
		}
	}
}

// A file whose check has not ended answers ErrComputeModelChecking, never absent and never its bytes.
func TestComputeModelConfigStoreAnswersNothingUnchecked(t *testing.T) {
	root := t.TempDir()
	settings := testComputeModelConfigSettings()
	index := writeTestComputeModelVersion(t, root, "2026.12.24+1", settings, map[string][]byte{"model.litertlm": []byte("model")})["model.litertlm"]
	store := newTestComputeModelConfigStore(root, settings)
	// the versions read and no file checked yet
	store.startOnce.Do(func() {})
	if err := store.list(); err != nil {
		t.Fatal(err)
	}
	close(store.listed)
	if _, err := store.OpenChunk(t.Context(), index.FileSha256(), 0); !errors.Is(err, ErrComputeModelChecking) {
		t.Fatalf("a chunk before the check: %v", err)
	}
	store.check(store.files[0])
	reader, err := store.OpenChunk(t.Context(), index.FileSha256(), 0)
	if data := readTestComputeModelObject(t, reader, err); string(data) != "model" {
		t.Fatalf("the chunk after the check: %q", data)
	}
}

// A file that is not what its manifest says is never served: an altered byte, git lfs's pointer in its place, a missing
// file or index, another file's index. An older version's sound copy of the same file is served in its place.
func TestComputeModelConfigStoreRefusesWhatIsOff(t *testing.T) {
	settings := testComputeModelConfigSettings()
	data := bytes.Repeat([]byte("0123456789"), 400)
	other := bytes.Repeat([]byte("9876543210"), 400)
	const name = "model.litertlm"
	for what, spoil := range map[string]func(directory string) error{
		"an altered byte": func(directory string) error {
			altered := slices.Clone(data)
			altered[len(altered)-1] ^= 1
			return os.WriteFile(filepath.Join(directory, name), altered, 0o644)
		},
		"git lfs's pointer": func(directory string) error {
			return os.WriteFile(filepath.Join(directory, name), []byte("version https://git-lfs.github.com/spec/v1\n"), 0o644)
		},
		"no file": func(directory string) error { return os.Remove(filepath.Join(directory, name)) },
		"no index": func(directory string) error {
			return os.Remove(filepath.Join(directory, name+computeModelConfigIndexSuffix))
		},
		"another file's index": func(directory string) error {
			index, err := sidecar.InferModelIndexBuild(bytes.NewReader(other), 1024, settings.Infer)
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(directory, name+computeModelConfigIndexSuffix), index.Bytes(), 0o644)
		},
	} {
		root := t.TempDir()
		index := writeTestComputeModelVersion(t, root, "2027.1.5+2", settings, map[string][]byte{name: data})[name]
		if err := spoil(filepath.Join(root, "models", "2027.1.5+2")); err != nil {
			t.Fatal(err)
		}
		store := newTestComputeModelConfigStore(root, settings)
		waitTestComputeModelConfigStore(t, store)
		if _, err := store.IndexSha256(t.Context(), index.FileSha256()); !errors.Is(err, handler.ErrComputeModelObjectAbsent) {
			t.Errorf("%s: %v", what, err)
		}
		if files, _, err := store.Files(t.Context()); err != nil || len(files) != 1 || files[0].Err == nil {
			t.Errorf("%s: the store lists %+v, %v", what, files, err)
		}

		writeTestComputeModelVersion(t, root, "2026.12.24+1", settings, map[string][]byte{name: data})
		store = newTestComputeModelConfigStore(root, settings)
		waitTestComputeModelConfigStore(t, store)
		reader, err := store.OpenChunk(t.Context(), index.FileSha256(), 0)
		if chunk := readTestComputeModelObject(t, reader, err); !bytes.Equal(chunk, data[:1024]) {
			t.Errorf("%s: the older version's chunk is off", what)
		}
	}
}

// A manifest naming a file outside its own directory, or one that is not whole, serves nothing of its version and
// leaves the others.
func TestComputeModelConfigStoreRefusesAManifestThatIsOff(t *testing.T) {
	settings := testComputeModelConfigSettings()
	sound := strings.Repeat("a", 64)
	for _, entry := range []string{
		`{"name":"../model","bytes":1,"sha256":"` + sound + `","index_sha256":"` + sound + `"}`,
		`{"name":".hidden","bytes":1,"sha256":"` + sound + `","index_sha256":"` + sound + `"}`,
		`{"name":"","bytes":1,"sha256":"` + sound + `","index_sha256":"` + sound + `"}`,
		`{"name":"model","bytes":-1,"sha256":"` + sound + `","index_sha256":"` + sound + `"}`,
		`{"name":"model","bytes":1,"sha256":"` + strings.ToUpper(sound) + `","index_sha256":"` + sound + `"}`,
		`{"name":"model","bytes":1,"sha256":"` + sound + `"}`,
		`null`,
	} {
		root := t.TempDir()
		index := writeTestComputeModelVersion(t, root, "2026.12.24+1", settings, map[string][]byte{"sound.litertlm": []byte("sound")})["sound.litertlm"]
		directory := filepath.Join(root, "models", "2027.1.5+2")
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "manifest.json"), []byte(`{"files":[`+entry+`]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		store := newTestComputeModelConfigStore(root, settings)
		waitTestComputeModelConfigStore(t, store)
		if len(store.files) != 1 {
			t.Errorf("%s was listed", entry)
		}
		if _, err := store.IndexSha256(t.Context(), index.FileSha256()); err != nil {
			t.Errorf("beside %s the sound version answered %v", entry, err)
		}
	}
}

// A config with no models serves none and names every released file as missing; one that does not read is not taken for
// one with none.
func TestComputeModelConfigStoreWithNoModels(t *testing.T) {
	store := newTestComputeModelConfigStore(t.TempDir(), testComputeModelConfigSettings())
	released, err := sidecar.InferReleasedModelFiles()
	if err != nil {
		t.Fatal(err)
	}
	files, missing, err := store.Files(t.Context())
	if err != nil || len(files) != 0 || len(missing) != len(released) {
		t.Fatalf("an empty config lists %d files and misses %d of %d: %v", len(files), len(missing), len(released), err)
	}
	if _, err := store.IndexSha256(t.Context(), strings.Repeat("a", 64)); !errors.Is(err, handler.ErrComputeModelObjectAbsent) {
		t.Fatalf("a file of an empty config: %v", err)
	}

	broken := NewComputeModelConfigStore(func(relPath string) ([]string, error) { return nil, ErrResourceUnavailable }, nil)
	if _, err := broken.IndexSha256(t.Context(), strings.Repeat("a", 64)); !errors.Is(err, ErrResourceUnavailable) {
		t.Fatalf("a config that does not read: %v", err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	idle := newTestComputeModelConfigStore(t.TempDir(), nil)
	idle.startOnce.Do(func() {})
	if _, err := idle.IndexSha256(canceled, strings.Repeat("a", 64)); !errors.Is(err, context.Canceled) {
		t.Fatalf("a caller gone while the versions are read: %v", err)
	}
}
