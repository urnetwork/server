//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-20's words that only ur.io/products has: the price list's raw columns,
// the local row's contexts and the comparison card with its footnote.
package sidecare2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// Credits and dollars as the page prints them, with two places at least.
func tierPageMoney(nanoUsd int64) string {
	text := fmt.Sprintf("%d.%09d", nanoUsd/computeLedgerCredit, nanoUsd%computeLedgerCredit)
	whole, places, _ := strings.Cut(text, ".")
	places = places[:2] + strings.TrimRight(places[2:], "0")
	for i := len(whole) - 3; 0 < i; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	return whole + "." + places
}

// Opens the raw prices, or shuts them, as a tap on the column or on a price
// does.
func (self *tierPage) prices(t testing.TB, open bool, tap string) *tierPagePrices {
	t.Helper()
	if tap != "" {
		self.evaluate(fmt.Sprintf(`(async () => { document.querySelector(%q).click(); await tierPage.until(() => tierPage.prices().open === %t); return true; })()`, tap, open), nil)
	}
	prices := &tierPagePrices{}
	self.evaluate(`tierPage.prices()`, prices)
	if prices.Open != open {
		t.Fatalf("the raw prices are open %t, want %t", prices.Open, open)
	}
	return prices
}

// Holds the page's private models, shut or open, to the list the app reads.
func (self *tierPagePrices) requireModels(t testing.TB, reading *tierPriceReading) {
	t.Helper()
	columns := []string{"Model", "Context", "Input (blended)", "Output"}
	if self.Open {
		columns = []string{"Model", "Context", "Max output", "Input (blended)", "Input", "Cached", "Expected cache use", "Output"}
	}
	if !slices.Equal(self.Columns, columns) || len(self.Models) != len(reading.list.Models) {
		t.Fatalf("the page lists %d models under %q, want %d under %q", len(self.Models), self.Columns, len(reading.list.Models), columns)
	}
	for i, row := range reading.list.Models {
		// The model's name as the apps show it: a model of no line they know keeps its id without the provider.
		if name := sidecar.InferModelShownName(row.Provider, row.Model); name == "" || row.Name != name {
			t.Errorf("the list names %s/%s %q, and the apps show %q", row.Provider, row.Model, row.Name, name)
		}
		words := row.Name
		if row.CommunityBuild {
			words += " community build"
		}
		// The pill of who can read what the model is given, where the list names it (DESIGN-COMPUTE.md 59.3).
		if row.Tier != "" {
			words += " " + map[sidecar.ModelTier]string{
				sidecar.ModelTierEnterprise: "Enterprise privacy", sidecar.ModelTierLight: "Privacy light", sidecar.ModelTierNotPrivate: "Not private",
			}[row.Tier]
		}
		blended, output := tierPageMoney(row.BlendedInputNanoUsd), tierPageMoney(row.OutputNanoUsd)
		cells := []string{tierTokens(row.ContextWindow), blended, output}
		if self.Open {
			use := fmt.Sprintf("%d%%", row.CacheUseBasisPoints/100)
			if !row.CacheUseMeasured {
				use += "projected"
			}
			cells = []string{tierTokens(row.ContextWindow), tierTokens(row.MaxOutput), blended, tierPageMoney(row.InputNanoUsd), tierPageMoney(row.CachedNanoUsd), use, output}
		}
		if shown := self.Models[i]; shown.Words != words || !slices.Equal(shown.Cells, cells) {
			t.Errorf("the page's model %d reads %q %q, want %q %q", i+1, shown.Words, shown.Cells, words, cells)
		}
	}
}

// Holds the pinned first row to a release's words.
func (self *tierPagePrices) requireLocal(t testing.TB, name string, devices string, window string, contexts string, remote bool) {
	t.Helper()
	cells := []string{window, "Free", "Free"}
	if self.Open {
		cells = []string{window, "—", "Free", "Free", "Free", "—", "Free"}
	} else {
		contexts = ""
	}
	note := ""
	if remote {
		note = "Use it from your other devices too, while it's connected to your network."
	}
	local := self.Local
	if local == nil || local.Name != name || !local.First || local.Row != name+" Local · free "+devices || !slices.Equal(local.Cells, cells) ||
		local.Context != contexts || local.Remote != note {
		t.Errorf("the page's first row is %+v, want %s %q %q", local, name, cells, contexts)
	}
}

// Holds the comparison card to the card the app reads, which the catalog, the
// labs' prices and the scores already hold (tierPriceReading.requireCard), in
// the owner's words.
func (self *tierPagePrices) requireCard(t testing.TB, reading *tierPriceReading, at time.Time) {
	t.Helper()
	card := reading.list.FrontierComparison
	shown := self.Frontier
	if shown == nil || len(shown.Rows) != 1+len(card.Rows) {
		t.Fatalf("the page's comparison card is %+v", shown)
	}
	const lead = "The local model beside each lab's smallest, and two private models beside the lab models that score closest."
	if !strings.HasPrefix(shown.Lead, lead) {
		t.Errorf("the card leads with %q", shown.Lead)
	}
	goodFor := map[string]string{
		"quick_research_web_search": "Quick research with web search", "personal_information_processing": "Personal information processing",
		"product_development": "Product development", "it_operations": "IT operations", "document_processing": "Document processing",
		"support_center_triage": "Support center triage", "data_tagging_routing": "Data tagging and routing", "sales_operations": "Sales operations",
	}
	lines := func(names []string) string {
		words := []string{}
		for _, name := range names {
			words = append(words, goodFor[name])
		}
		return "Good for: " + strings.Join(words, " · ")
	}
	score := func(basisPoints int64) string { return fmt.Sprintf("%d.%d%%", basisPoints/100, basisPoints%100/10) }
	prices := func(input int64, output int64) string { return tierPageMoney(input) + " / " + tierPageMoney(output) }

	local := shown.Rows[0]
	if want := card.Local.Name + " Local · free Free " + lines(card.Local.GoodFor); local.Name != card.Local.Name || local.Words != want || local.Score != "—" {
		t.Errorf("the card's first row reads %q at %q, want %q", local.Words, local.Score, want)
	}
	for i, cell := range card.Local.Cells {
		if want := cell.Model + " " + prices(cell.InputNanoUsd, cell.OutputNanoUsd) + " Smallest model Local: free"; local.Cells[i].Lab != cell.Lab || local.Cells[i].Words != want {
			t.Errorf("beside the local model the card shows %q, want %q", local.Cells[i].Words, want)
		}
	}
	for i, row := range card.Rows {
		private := shown.Rows[i+1]
		if want := row.Name + " " + prices(row.InputNanoUsd, row.OutputNanoUsd) + " " + lines(row.GoodFor); private.Words != want || private.Score != score(row.ScoreBasisPoints) {
			t.Errorf("the card's row %d reads %q at %q, want %q", i+1, private.Words, private.Score, want)
		}
		for j, cell := range row.Cells {
			multiple := fmt.Sprint(cell.MultipleTenths / 10)
			if cell.MultipleTenths < 100 {
				multiple = fmt.Sprintf("%d.%d", cell.MultipleTenths/10, cell.MultipleTenths%10)
			}
			want := cell.Model + " " + score(cell.ScoreBasisPoints) + " " + prices(cell.InputNanoUsd, cell.OutputNanoUsd) + " Private " + multiple + "× less"
			if private.Cells[j].Lab != cell.Lab || private.Cells[j].Words != want {
				t.Errorf("beside %s the card shows %q, want %q", row.Name, private.Cells[j].Words, want)
			}
		}
	}

	for _, sentence := range []string{
		"Prices: the labs' API pricing pages on December 15, 2026, and Chutes' TEE catalog on " + at.Format("January 2, 2006") + ", at our price.",
		"Multiples: cost per token on the agent mix (230 input tokens per output token, at each model's cached-input price), not cost per task.",
		"about 90% of input is cached, which private models reach by keeping each run on one sealed machine.",
		"DeepSeek V4.1 Flash 1214 scores nearer Claude Haiku 5.5 than Opus 5.5",
		"Qwen4 35B A3B scores below both GPT-6 Luna and Haiku 5.5",
		"The local model runs on your device, so personal information stays there.",
		"Web searches cost 0.012 credits each, whichever model asks.",
	} {
		if !strings.Contains(shown.Words, sentence) {
			t.Errorf("the card's footnote does not say %q:\n%s", sentence, shown.Words)
		}
	}
	if strings.Contains(shown.Words, "Not for") {
		t.Fatal("the card says what a model is not for")
	}
}

// Holds the rooms, storage and search to a day at Cathedral's price times 1.20.
func (self *tierPagePrices) requireRates(t testing.TB) {
	t.Helper()
	want := [][]string{{"1 vCPU, 2 GiB mail and indexing", "0.144"}, {"2 vCPU, 4 GiB", "0.288"}, {"2 vCPU, 8 GiB", "0.576"}, {"4 vCPU, 16 GiB", "1.152"}}
	if len(self.Shapes) != len(want) {
		t.Fatalf("the page lists %d enclaves, want %d", len(self.Shapes), len(want))
	}
	for i, shape := range self.Shapes {
		if shape.Words != want[i][0] || shape.Cells[0] != want[i][1] {
			t.Errorf("the page's enclave %d reads %q at %q, want %q", i+1, shape.Words, shape.Cells, want[i])
		}
	}
	if self.Storage != "0.05 per GB a month" || self.Search != "0.012 per search" {
		t.Errorf("the page prices storage %q and a search %q", self.Storage, self.Search)
	}
	for _, claim := range []string{"tenth", "10% of input", "90% off", "90% less"} {
		if strings.Contains(strings.ToLower(self.Words), claim) {
			t.Fatalf("the page says cached input costs a fixed share of input: %q", claim)
		}
	}
}
