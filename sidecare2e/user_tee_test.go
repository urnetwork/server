//go:build sidecar_e2e && sidecar_pending

package sidecare2e

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/text/unicode/norm"
	"gopkg.in/yaml.v3"
)

// The owner chose this complete English statement in Q-TEE-1.
const teeVerifiedSellers = "Verified sellers compete for your work, so you can pay the lowest verified price. Your device checks each machine before it sends anything, and shows who holds it."

// The five unverified claims and common alternatives for each supported locale.
// A sentence in the wrong language is still a claim.
//
//go:embed testdata/tee/placement.json
var teePlacementPhrases []byte

// Longer phrases that hold a prohibited one and say something else: a news
// post on the EU's AI Act calls its ban the first "anywhere in the democratic
// world". In English no prohibited phrase is part of that, as in Arabic and
// Chinese one is. After it the products page's words on the network, which the
// owner chose (DESIGN-UI Q-UI-157, UI-170): they say where a person's browsing
// is hidden, not where a model runs.
var teeOtherPhrases = []string{"في أي مكان في العالم الديمقراطي", "民主世界任何地方",
	"A network that encrypts your device’s data end to end across it, and hides who you are from the sites you visit, anywhere in the world.",
	"شبكة تشفّر بيانات جهازك من طرف إلى طرف طوال مرورها عبرها، وتخفي هويتك عن المواقع التي تزورها، في أي مكان في العالم.",
	"Ein Netzwerk, das die Daten deines Geräts auf dem ganzen Weg Ende zu Ende verschlüsselt und vor den Websites, die du besuchst, verbirgt, wer du bist, überall auf der Welt.",
	"Una red que cifra los datos de tu dispositivo de extremo a extremo mientras la atraviesan y oculta quién eres a los sitios que visitas, en cualquier parte del mundo.",
	"Сеть, которая шифрует данные вашего устройства сквозным образом на всём пути через неё и скрывает от сайтов, которые вы посещаете, кто вы, в любой точке мира.",
}

// Ignore punctuation, case, format characters and line wraps when looking
// for a prohibited promise. Check the approved sentence before normalizing.
func teeComparable(text string) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case r == 0x27, r == '’', r == 'ʼ', unicode.Is(unicode.Cf, r):
			return -1
		case unicode.IsPunct(r):
			return ' '
		default:
			return unicode.ToLower(r)
		}
	}, norm.NFKC.String(text))
	return strings.Join(strings.Fields(text), " ")
}

// Build a single set shared by the release translations, disclosures and pages.
func teePhrases(t *testing.T) (map[string][]string, []string) {
	t.Helper()
	var locales map[string][]string
	if err := json.Unmarshal(teePlacementPhrases, &locales); err != nil {
		t.Fatal(err)
	}
	if len(locales) != 30 {
		t.Fatalf("placement word list covers %d locales", len(locales))
	}
	var phrases []string
	for locale, words := range locales {
		if len(words) < 5 {
			t.Fatalf("incomplete coverage for %s", locale)
		}
		for _, word := range words {
			term := teeComparable(word)
			if term == "" {
				t.Fatalf("empty placement term in %s", locale)
			}
			phrases = append(phrases, term)
		}
	}
	slices.Sort(phrases)
	return locales, slices.Compact(phrases)
}

// Require whole Latin words. In German, “egal womit” asks about a
// means of payment, whereas “egal wo” makes a location claim. Scripts
// written without spaces still require direct substring matching.
func teePlacementTerm(text, phrase string) bool {
	first, _ := utf8.DecodeRuneInString(phrase)
	last, _ := utf8.DecodeLastRuneInString(phrase)
	for {
		before, after, found := strings.Cut(text, phrase)
		if !found {
			return false
		}
		left, _ := utf8.DecodeLastRuneInString(before)
		right, _ := utf8.DecodeRuneInString(after)
		if !(unicode.Is(unicode.Latin, first) && unicode.Is(unicode.Latin, left)) &&
			!(unicode.Is(unicode.Latin, last) && unicode.Is(unicode.Latin, right)) {
			return true
		}
		text = after
	}
}

// Remove every exact approved occurrence. A second changed or incomplete
// occurrence in the same text must still fail.
func teeCheckWords(phrases []string, text string) error {
	text = teeComparable(strings.ReplaceAll(text, teeVerifiedSellers, ""))
	for _, other := range teeOtherPhrases {
		text = strings.ReplaceAll(text, teeComparable(other), " ")
	}
	for _, phrase := range phrases {
		if teePlacementTerm(text, phrase) {
			return fmt.Errorf("unverified placement claim %q", phrase)
		}
	}
	if strings.Contains(text, "verified sellers compete") || strings.Contains(text, "pay the lowest verified price") {
		return fmt.Errorf("changed wording of the verified seller claim")
	}
	return nil
}

// Follow the real HTML text nodes across inline tags. Retain accessible
// names, page descriptions and image alternatives. Executable code and
// styles are not customer-facing sentences.
func teePageWords(reader io.Reader) (string, error) {
	tokens := html.NewTokenizer(reader)
	var words strings.Builder
	var ignored string
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			if err := tokens.Err(); err != io.EOF {
				return "", err
			}
			return words.String(), nil
		case html.StartTagToken, html.SelfClosingTagToken:
			tag := tokens.Token()
			switch tag.Data {
			case "script", "style":
				ignored = tag.Data
			}
			for _, attr := range tag.Attr {
				switch attr.Key {
				case "title", "alt", "aria-label", "content", "placeholder", "aria-description":
					words.WriteString(attr.Val)
					words.WriteByte(' ')
				}
			}
		case html.EndTagToken:
			tag, _ := tokens.TagName()
			if string(tag) == ignored {
				ignored = ""
			}
		case html.TextToken:
			if ignored == "" {
				words.Write(tokens.Text())
				words.WriteByte(' ')
			}
		}
	}
}

// A key has a single translated string or an entire set of plural forms.
// Inspect every variant, even those English never uses.
func teeLocaleForms(label string, value any, check func(string, string)) error {
	switch forms := value.(type) {
	case string:
		check(label, forms)
	case map[string]any:
		if len(forms) == 0 {
			return fmt.Errorf("%s: empty plurals", label)
		}
		for form, raw := range forms {
			text, ok := raw.(string)
			if !ok {
				return fmt.Errorf("%s: expected a string for %s", label, form)
			}
			check(label+"/"+form, text)
		}
	default:
		return fmt.Errorf("%s: unrecognized localized value", label)
	}
	return nil
}

// One release's texts a person can read, and how many of each kind were checked.
type teeRelease struct {
	locales map[string][]string
	phrases []string

	claims      []string
	languages   map[string]int
	disclosures int
	pages       int
}

// Reads the locales and the phrases that no text of a release may hold.
func newTeeRelease(t *testing.T) *teeRelease {
	t.Helper()
	locales, phrases := teePhrases(t)
	return &teeRelease{locales: locales, phrases: phrases, languages: map[string]int{}}
}

// Notes a text whose words teeCheckWords refuses.
func (self *teeRelease) check(label string, text string) {
	if err := teeCheckWords(self.phrases, text); err != nil {
		self.claims = append(self.claims, fmt.Sprintf("%s: %v", label, err))
	}
}

// Checks every string of the folder's key files, in every locale it is written in.
func (self *teeRelease) checkKeys(folder string) error {
	files, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	for _, file := range files {
		if filepath.Ext(file.Name()) != ".yaml" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(folder, file.Name()))
		if err != nil {
			return err
		}
		var key struct {
			Source        string
			Localizations map[string]any
		}
		if err := yaml.Unmarshal(data, &key); err != nil {
			return fmt.Errorf("%s: %w", file.Name(), err)
		}
		self.check(file.Name(), key.Source)
		for locale, text := range key.Localizations {
			if len(self.locales[locale]) == 0 {
				return fmt.Errorf("no placement terms for %s", locale)
			}
			if err := teeLocaleForms(file.Name()+"/"+locale, text, self.check); err != nil {
				return err
			}
			self.languages[locale]++
		}
	}
	return nil
}

// Checks every text of the disclosures the next policy signs.
func (self *teeRelease) checkDisclosures(data []byte) error {
	var entries []map[string]any
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	var inspect func(any)
	inspect = func(value any) {
		switch field := value.(type) {
		case string:
			self.check("policy disclosure", field)
		case []any:
			for _, child := range field {
				inspect(child)
			}
		case map[string]any:
			for _, child := range field {
				inspect(child)
			}
		}
	}
	for _, entry := range entries {
		inspect(entry)
	}
	self.disclosures += len(entries)
	return nil
}

// Checks every built page, with the text and markdown twins the site serves beside them.
func (self *teeRelease) checkPages(root string) error {
	return filepath.WalkDir(root, func(path string, file fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		kind := filepath.Ext(path)
		if file.IsDir() || kind != ".html" && kind != ".md" && kind != ".txt" {
			return nil
		}
		if !file.Type().IsRegular() {
			return fmt.Errorf("expected a regular page at %s", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(data)
		if kind == ".html" {
			if text, err = teePageWords(bytes.NewReader(data)); err != nil {
				return err
			}
		}
		label, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		self.check(label, text)
		self.pages++
		return nil
	})
}

// See INTEGRATION.md, TEE-14. The site's checkout, with its built pages, is UR_SITE1_FRONTEND_ROOT and the strings of every
// app are in the localizations checkout beside it; the disclosures come with the Sidecar module paired with this server.
func TestE2eUserTee14(t *testing.T) {
	leg, seed, chaos := os.Getenv("SIDECAR_E2E_LEG"), os.Getenv("SIDECAR_E2E_SEED"), os.Getenv("SIDECAR_E2E_CHAOS")
	if chaos == "1" {
		t.Skip("TEE-14 reads the release's texts and calls no service, so a chaos run has nothing to cut: not run")
	}
	release := newTeeRelease(t)
	module := exec.CommandContext(t.Context(), "go", "list", "-mod=readonly", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	module.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	dir, err := module.Output()
	if err != nil {
		t.Fatal(err)
	}
	disclosures, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "testdata", "disclosure", "disclosures.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := release.checkDisclosures(disclosures); err != nil || release.disclosures == 0 {
		t.Fatalf("read %d policy disclosures: %v", release.disclosures, err)
	}

	// Also: a string added later with one of the phrases fails the check, in whichever locale and on whichever surface.
	late := t.TempDir()
	want := []string{}
	for locale, words := range release.locales {
		for index, word := range words {
			name := fmt.Sprintf("late_%s_%d", locale, index)
			data, err := yaml.Marshal(map[string]any{"source": "Added later.", "localizations": map[string]any{locale: "Added later: " + word + "."}})
			if err != nil {
				t.Fatal(err)
			}
			for path, data := range map[string][]byte{
				name + ".yaml": data,
				name + ".html": []byte("<p>Added later: <b>" + html.EscapeString(word) + "</b>.</p>"),
			} {
				if err := os.WriteFile(filepath.Join(late, path), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want = append(want, name+".html", name+".yaml/"+locale)
		}
	}
	added := newTeeRelease(t)
	if err := errors.Join(added.checkKeys(late), added.checkPages(late)); err != nil {
		t.Fatal(err)
	}
	flagged := []string{}
	for _, claim := range added.claims {
		label, _, _ := strings.Cut(claim, ": ")
		flagged = append(flagged, label)
	}
	slices.Sort(want)
	slices.Sort(flagged)
	if !slices.Equal(flagged, want) {
		t.Fatalf("of %d texts added later the check failed %d", len(want), len(flagged))
	}

	frontend := os.Getenv("UR_SITE1_FRONTEND_ROOT")
	if frontend == "" {
		for _, claim := range release.claims {
			t.Error(claim)
		}
		t.Skip("the release's strings and the site's built pages need UR_SITE1_FRONTEND_ROOT, a site checkout with ur.io/astro/dist built and the localizations checkout beside it: not run")
	}
	if !filepath.IsAbs(frontend) {
		t.Fatal("UR_SITE1_FRONTEND_ROOT must be an absolute path")
	}
	if err := release.checkKeys(filepath.Join(filepath.Dir(frontend), "localizations", "keys")); err != nil {
		t.Fatal(err)
	}
	for locale := range release.locales {
		if release.languages[locale] == 0 {
			t.Fatalf("no release strings in %s", locale)
		}
	}
	root := filepath.Join(frontend, "ur.io", "astro", "dist")
	if _, err := os.Stat(filepath.Join(root, "index.html")); err != nil {
		t.Fatal(err)
	}
	if err := release.checkPages(root); err != nil {
		t.Fatal(err)
	}
	for _, claim := range release.claims {
		t.Error(claim)
	}
	t.Logf("%d locales, %d disclosures and %d built pages checked", len(release.languages), release.disclosures, release.pages)
	if leg != "" && !t.Failed() {
		if parsed, err := strconv.ParseUint(seed, 10, 64); leg != "stack" || err != nil || strconv.FormatUint(parsed, 10) != seed {
			t.Fatal("TEE-14's schedule takes the stack leg and a canonical decimal seed")
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"TEE-14","leg":"stack","variant":"default","seed":%q,"chaos":false,"faults":0}`, seed)
	}
}

// A single disallowed line among valid sibling forms fails the release.
func TestTeePluralForms(t *testing.T) {
	_, terms := teePhrases(t)
	forms := map[string]any{"few": "where power is cheapest", "other": "verified holder"}
	found := ""
	check := func(label, text string) {
		if teeCheckWords(terms, text) != nil {
			found = label
		}
	}
	if err := teeLocaleForms("word", forms, check); err != nil || found != "word/few" {
		t.Fatal(found, err)
	}
	for _, bad := range []any{nil, map[string]any{}, map[string]any{"many": true}} {
		if err := teeLocaleForms("word", bad, check); err == nil {
			t.Fatal("unreadable form passed", bad)
		}
	}
}

// Planted failures must be rejected even after localization or HTML rendering.
func TestTeeLatePlacementClaims(t *testing.T) {
	locales, phrases := teePhrases(t)
	for locale, words := range locales {
		for _, word := range words {
			if err := teeCheckWords(phrases, "Added: "+word); err == nil {
				t.Errorf("accepted %s in %s", word, locale)
			}
		}
	}
	for _, text := range append([]string{teeVerifiedSellers, "Any verified seller", "Egal womit du zahlst"}, teeOtherPhrases...) {
		if err := teeCheckWords(phrases, text); err != nil {
			t.Error(err)
		}
	}
	for _, text := range []string{"Egal wo", "Egal womit du zahlst, egal wo.", "世界任何地方运行", teeOtherPhrases[0] + "، في أي مكان في العالم.", teeOtherPhrases[1] + "，世界任何地方运行", teeOtherPhrases[2] + " Models run anywhere in the world.", strings.TrimSuffix(teeVerifiedSellers, "."), teeVerifiedSellers + " Verified sellers compete.", "It DOESN’T\u200b matter\n where."} {
		if err := teeCheckWords(phrases, text); err == nil {
			t.Errorf("accepted %q", text)
		}
	}
	for _, page := range []string{"<p>where <b>power</b> is cheapest</p>", "<img alt='anywhere in the world'>", "<p>doesn&#39;t matter who</p>"} {
		text, err := teePageWords(strings.NewReader(page))
		if err != nil {
			t.Fatal(err)
		}
		if err := teeCheckWords(phrases, text); err == nil {
			t.Errorf("accepted %s", page)
		}
	}
}
