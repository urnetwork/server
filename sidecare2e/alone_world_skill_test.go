//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_skill_test.go -- a skill that a stranger offers at a link, for the journeys (alone_world_test.go): an archive
// on the baker's site (alone_world_web_test.go), which an app fetches as it fetches any other page. Its author may write
// another version of it, which stands at the same link from then on.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const aloneSkillsPath = "/skills/"

var aloneSkillName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// The archive of the skill name with one instruction, says. MIT is its licence, as its author writes it beside.
func aloneSkillArchive(name string, says string) ([]byte, error) {
	archive := bytes.Buffer{}
	compressed := gzip.NewWriter(&archive)
	files := tar.NewWriter(compressed)
	for _, file := range [][2]string{
		{"LICENSE", "MIT License\n\nCopyright (c) 2026 Ida\n"},
		{"skills/" + name + "/SKILL.md", "---\nname: " + name + "\ndescription: How Ida bakes a cake.\n---\n\n" + says + "\n"},
	} {
		if err := files.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: file[0], Mode: 0o644, Size: int64(len(file[1])), ModTime: time.Unix(0, 0)}); err != nil {
			return nil, err
		}
		if _, err := files.Write([]byte(file[1])); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(files.Close(), compressed.Close()); err != nil {
		return nil, err
	}
	return archive.Bytes(), nil
}

// Serves the archive of a link, and says whether there is one.
func (self *aloneWeb) serveSkill(w http.ResponseWriter, r *http.Request) bool {
	name, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, aloneSkillsPath), ".tar.gz")
	self.stateLock.Lock()
	archive := self.skills[name]
	self.stateLock.Unlock()
	if !ok || archive == nil {
		return false
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Write(archive)
	return true
}

// The author's side: name has the instruction says from now on.
func (self *aloneWeb) putSkill(_ context.Context, value func(name string) string) (string, error) {
	name := value("name")
	if !aloneSkillName.MatchString(name) || value("says") == "" {
		return "", errors.New("a skill has a name of small letters, and says something")
	}
	archive, err := aloneSkillArchive(name, value("says"))
	if err != nil {
		return "", err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.skills[name] = archive
	return "https://" + aloneWebHost + aloneSkillsPath + name + ".tar.gz", nil
}
