//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-18's page: the claims, the comparison and the stack of ur.io/products.
package sidecare2e

import (
	"bytes"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
)

// The six plans in the owner's order: each one's name in the apps and at the
// terminal, its name on the site, and its price a month in cents.
type tierSheetPlan struct {
	plan    string
	name    string
	site    string
	cents   int64
	credits int64
}

// The plans as the app's sheet and the site show them.
func tierSheetPlans() []*tierSheetPlan {
	return []*tierSheetPlan{
		{plan: "community", name: "Community", site: "Community"},
		{plan: "network_pro", name: "Pro", site: "Pro", cents: 500},
		{plan: "mini", name: "Compute Mini", site: "Compute Mini", cents: 1499, credits: 5},
		{plan: "pro", name: "Compute Pro", site: "Compute Pro", cents: 2999, credits: 15},
		{plan: "ultra", name: "Compute Ultra", site: "Compute Ultra", cents: 9999, credits: 70},
		{plan: "team", name: "Team", site: "Team", cents: 1000},
	}
}

// The price as a person reads it.
func (self *tierSheetPlan) price() string {
	if self.cents%100 == 0 {
		return fmt.Sprintf("$%d", self.cents/100)
	}
	return fmt.Sprintf("$%d.%02d", self.cents/100, self.cents%100)
}

// Gives pro.yml the prices of the plans on either side of the compute plans (owner decision 922), which api's sheet reads
// there as the checkouts do and which the test stack's pro.yml lacks, until the returned pop. For a world that says by
// itself what its plans store: tierStoresSellPlans sells them with their storage.
func tierInstallPlanPrices() func() {
	config := model.Pro()
	pro, team := config.Pro, config.Team
	config.Pro.PriceMonthlyUsd, config.Pro.PriceYearlyUsd = 5, 40
	config.Team.PriceBaseUsd, config.Team.PriceBaseYearUsd, config.Team.IncludedSeats = 10, 80, 3
	config.Team.PriceSeatUsd, config.Team.PriceSeatYearUsd = 10, 80
	return func() {
		config.Pro, config.Team = pro, team
	}
}

// Holds an app's or the terminal's sheet to the six plans.
func requireTierSheet(t testing.TB, label string, sheet *sidecar.ComputeTiers) {
	t.Helper()
	want := tierSheetPlans()
	if len(sheet.Plans) != len(want) {
		t.Fatalf("%s lists %d plans, want %d", label, len(sheet.Plans), len(want))
	}
	for i, plan := range want {
		row := sheet.Plans[i]
		if row.Plan != plan.plan || row.Name != plan.name || row.MonthNanoUsd != plan.cents*computeLedgerCredit/100 ||
			row.ComputeCredits != plan.credits || (row.Tier != "") != (0 < plan.credits) {
			t.Fatalf("%s's plan %d is %+v, want %s at %s", label, i+1, *row, plan.name, plan.price())
		}
	}
}

// Holds what the terminal prints to the six plans, each on its own line.
func requireTierSheetText(t testing.TB, printed string) {
	t.Helper()
	rows := strings.Split(strings.TrimRight(printed, "\n"), "\n")
	want := tierSheetPlans()
	if len(rows) < len(want) {
		t.Fatalf("ur compute plan prints %q", printed)
	}
	for i, plan := range want {
		// The first two columns hold the mark of the network's own plan.
		row := strings.TrimSpace(strings.TrimPrefix(rows[i], "*"))
		price := "Free"
		if 0 < plan.cents {
			price = sidecar.ComputeMoneyText(plan.cents*computeLedgerCredit/100) + " a month"
		}
		if !strings.HasPrefix(row, plan.name+"  ") || !strings.Contains(row, price) || strings.Contains(row, "Includes Pro") != (0 < plan.credits) {
			t.Fatalf("ur's row %d reads %q, want %s at %s", i+1, row, plan.name, price)
		}
	}
}

// The page's plans once it has read the live list, which holds every compute price and Team's.
func (self *tierPage) plans() *tierPagePlans {
	self.site.t.Helper()
	self.evaluate(`tierPage.until(() => tierPage.prices().listed)`, nil)
	plans := &tierPagePlans{}
	self.evaluate(`tierPage.plans()`, plans)
	return plans
}

// A page that can't read the live list shows none of its prices and no purchase button, says why, and offers another
// try (DESIGN-UI.md, "Website states"); Pro's price is the site's own. Once the list answers, one press brings it.
func (self *tierSite) requireUnread(t testing.TB) {
	t.Helper()
	self.setDown(true)
	page := self.open(1280, 900, true)
	page.evaluate(`tierPage.until(() => tierPage.plans().notice)`, nil)
	plans, prices := &tierPagePlans{}, page.prices(t, false, "")
	page.evaluate(`tierPage.plans()`, plans)
	if plans.Notice != "The compute and Team prices couldn't be read. We keep trying. Try again" {
		t.Fatalf("without its live read the page says %q", plans.Notice)
	}
	want := tierSheetPlans()
	if len(plans.Cards) != len(want) || len(plans.Columns) != len(want) {
		t.Fatalf("without its live read the page has %d cards and %d columns, want %d of each", len(plans.Cards), len(plans.Columns), len(want))
	}
	for i, plan := range want {
		card, column := plans.Cards[i], plans.Columns[i]
		live := 0 < plan.credits || plan.plan == "team"
		if unread := strings.Contains(card.Words, "Price not available"); card.Name != plan.site || unread != live || (column.Price == "—") != live || live && (card.Button != "" || strings.Contains(card.Words, "$")) {
			t.Fatalf("without its live read card %d reads %q %q with the button %q, over the column's %q", i+1, card.Name, card.Words, card.Button, column.Price)
		}
	}
	if len(prices.Models) != 0 || prices.Local != nil || prices.Frontier != nil || prices.Storage != "— per GB a month" || prices.Search != "— per search" {
		t.Fatalf("without its live read the page lists %d models, the local one %+v, the comparison %+v, storage %q and a search %q", len(prices.Models), prices.Local, prices.Frontier, prices.Storage, prices.Search)
	}
	for _, shape := range prices.Shapes {
		if !slices.Equal(shape.Cells, []string{"—", "—"}) {
			t.Fatalf("without its live read the page prices %q at %q", shape.Words, shape.Cells)
		}
	}
	if answered, dropped := self.feedReads(); answered != 0 || dropped == 0 {
		t.Fatalf("the page read the price list %d times after %d drops", answered, dropped)
	}
	self.setDown(false)
	page.evaluate(`tierPage.again()`, nil)
	if plans := page.plans(); plans.Notice != "" {
		t.Fatalf("with its live read the page still says %q", plans.Notice)
	}
	page.close()
}

// Holds the products page's hero, cards, comparison and claims to the design, and what each plan stores with URnetwork
// to the sheet that the app reads.
func (self *tierPagePlans) requirePlans(t testing.TB, sheet *sidecar.ComputeTiers) {
	t.Helper()
	if self.Heading != "Post-AI Privacy" || !strings.Contains(self.Words, "One app for your network, mail, storage, and AI, and only you hold the keys.") {
		t.Fatalf("the hero reads %q", self.Heading)
	}
	plans := tierSheetPlans()
	if len(self.Cards) != len(plans) || len(self.Columns) != len(plans) {
		t.Fatalf("the page has %d cards and %d columns, want %d of each", len(self.Cards), len(self.Columns), len(plans))
	}
	for i, plan := range plans {
		card, column := self.Cards[i], self.Columns[i]
		price := "Free"
		if 0 < plan.cents {
			price = plan.price() + " / month"
		}
		if card.Name != plan.site || column.Name != plan.site || !strings.Contains(card.Words, strings.ReplaceAll(price, " / ", "/ ")) && !strings.Contains(card.Words, price) ||
			!strings.HasPrefix(column.Price, price) {
			t.Errorf("card %d reads %q %q over column %q at %q, want %s at %s", i+1, card.Name, card.Words, column.Name, column.Price, plan.site, price)
		}
		included := slices.Contains(card.Lines, "Includes Pro")
		credits := slices.Contains(card.Lines, fmt.Sprintf("%d compute credits each month", plan.credits))
		if compute := 0 < plan.credits; included != compute || credits != compute {
			t.Errorf("%s's card lists %q", plan.site, card.Lines)
		}
		// A compute plan is always named with "Compute": what is left names Pro
		// only as what the plan includes.
		if rest := strings.NewReplacer("Compute Pro", "", "Includes Pro", "").Replace(card.Words); 0 < plan.credits && strings.Contains(rest, "Pro") {
			t.Errorf("%s's card says Pro alone: %q", plan.site, card.Words)
		}
	}

	yes := []string{"yes", "yes", "yes", "yes", "yes", "yes"}
	for _, name := range []string{"IP routing", "TLS edge", "Mail", "Connected harnesses", "Compute credits and pay as you go"} {
		if cells := self.row(t, name); !slices.Equal(cells, yes) {
			t.Errorf("the comparison's %s reads %q", name, cells)
		}
	}
	// Every plan has its own domains, and the site says how many addresses on them.
	for i, cell := range self.row(t, "Addresses on your own domains") {
		if count, _ := strconv.Atoi(strings.TrimSuffix(cell, " per seat")); count <= 0 {
			t.Errorf("the comparison gives %s %q addresses on its own domains", plans[i].site, cell)
		}
	}
	// How many addresses on its own domains a plan has: some, on every one.
	for i, cell := range self.row(t, "Addresses on your own domains Each one counts as a DNS entry") {
		if cell == "" || cell[0] < '1' || '9' < cell[0] {
			t.Fatalf("%s has %q addresses on its own domains", plans[i].site, cell)
		}
	}
	const (
		always  = "Included, always on"
		cloud   = "Self-service cloud, or on credits"
		more    = " Above that, 0.05 credits a GB a month"
		islands = "Local islands"
		monthly = "From monthly compute"
		search  = "Per search, on credits"
	)
	// What a plan includes of storage with URnetwork, which costs no credits (owner decisions 1341 and 1365), as the page
	// and the sheet of the app both have it; a plan without any keeps its files on the person's own devices.
	for i, plan := range plans {
		want := int64(0)
		if 0 < plan.credits || plan.plan == "team" {
			want = tierStoresStorageByteCount
		}
		if included := sheet.Plans[i].StorageByteCount; included != want {
			t.Errorf("the app's sheet includes %d bytes in %s, want %d", included, plan.site, want)
		}
	}
	hosted := fmt.Sprintf("%d GB hosted", tierStoresStorageByteCount/1_000_000_000)
	for name, want := range map[string][]string{
		"Mail and indexing enclave": {cloud, cloud, always, always, always, "From the shared balance"},
		"Storage":                   {islands, islands, hosted + more, hosted + more, hosted + more, hosted + " per seat, shared by the team" + more},
		"Monthly compute":           {"Local", "Local", "5 credits", "15 credits", "70 credits", "Billed by usage"},
		"Web search":                {search, search, monthly, monthly, monthly, "Billed by usage"},
	} {
		if cells := self.row(t, name); !slices.Equal(cells, want) {
			t.Errorf("the comparison's %s reads %q, want %q", name, cells, want)
		}
	}
	team := self.Cards[len(plans)-1]
	if !slices.Contains(team.Lines, "One compute balance for everyone") || !slices.Contains(team.Lines, "Compute billed by usage, monthly") {
		t.Errorf("Team's card lists %q", team.Lines)
	}
	for _, words := range []string{
		"Every plan can buy credits for enclaves and models, and local models and self-hosting in your own cloud work on every plan.",
		"Add compute in $5 steps, by card or crypto.",
		"Credits are added as you use them, on any plan.",
	} {
		if !strings.Contains(self.Words, words) {
			t.Errorf("the page does not say %q", words)
		}
	}

	const line = "All plans include end-to-end encryption designed for each feature, so that everything you do stays private to only you."
	if self.Encryption != line {
		t.Fatalf("the encryption line reads %q", self.Encryption)
	}
	// The network's audit is a link of its own, and only to a page that stands.
	const audit = "Network encryption independently audited, 2026 →"
	if self.Audit != "" && (self.Audit != audit || self.AuditInside || self.AuditPath != "/audit") {
		t.Fatalf("the audit link reads %q to %q, inside the encryption line %t", self.Audit, self.AuditPath, self.AuditInside)
	}
	if self.Audit == "" && strings.Contains(self.Words, strings.TrimSuffix(audit, " →")) {
		t.Fatal("the page names the audit without its link")
	}
}

// One selection of the stack, as the page draws it.
type tierStackPose struct {
	Heights map[string]float64
	Chassis float64
	Leaders []struct {
		Layer string
		Off   float64
		Ends  bool
	}
	Face []string
}

// The room a layer's own selection opens for it: over a deck, down from the
// layer over it, and for the phone's layers the lift that parts them.
func (self *tierStackPose) room(keys []string, key string) float64 {
	switch index := slices.Index(keys, key); index {
	case 0:
		return self.Heights[keys[1]] - self.Heights[key]
	case 1, 2:
		return self.Heights[key] - self.Heights[keys[index-1]]
	case 3:
		return self.Heights[key] - self.Chassis
	default:
		return self.Heights[key] - self.Heights[keys[index-1]]
	}
}

// Holds the stack to its eight layers (DESIGN-UI.md, "The privacy page and the products page's new stack"), the
// selections, the beam and the phone's tabs, on one open page.
func (self *tierPage) requireStack(t testing.TB) {
	t.Helper()
	var captions []struct{ Key, Number, Title string }
	self.evaluate(`tierPage.captions()`, &captions)
	slices.SortFunc(captions, func(a, b struct{ Key, Number, Title string }) int {
		var left, right int
		fmt.Sscanf(a.Number, "L%d", &left)
		fmt.Sscanf(b.Number, "L%d", &right)
		return right - left
	})
	layers := []struct{ key, title string }{
		{"dialogs", "Fully auditable and safe"}, {"drawer", "Flexible routing options"}, {"canvas", "Trustless model based on encryption"},
		{"tee", "Private models"}, {"mail", "Mail lands with you"}, {"evs", "Quickly use your data"},
		{"sdk", "100% open source and encrypted"}, {"route", "Your own private cloud"},
	}
	keys := []string{}
	if len(captions) != len(layers) {
		t.Fatalf("the stack has %d captions, want %d", len(captions), len(layers))
	}
	for i, layer := range layers {
		if caption := captions[i]; caption.Key != layer.key || caption.Title != layer.title || caption.Number != fmt.Sprintf("L%d", len(layers)-i) {
			t.Fatalf("caption %d is %+v, want %s", i+1, caption, layer.key)
		}
		keys = append(keys, layer.key)
	}

	poses := map[string]*tierStackPose{}
	for i, key := range keys {
		pose := &tierStackPose{}
		self.evaluate(`tierPage.select("`+key+`")`, pose)
		poses[key] = pose
		if len(pose.Leaders) != len(keys) {
			t.Fatalf("with %s open %d leaders are drawn, want %d", key, len(pose.Leaders), len(keys))
		}
		for _, leader := range pose.Leaders {
			if 1.5 < leader.Off || !leader.Ends {
				t.Fatalf("with %s open %s's leader starts %.1f px off its layer, and ends at its card %t", key, leader.Layer, leader.Off, leader.Ends)
			}
		}
		for j := 1; j < len(keys); j += 1 {
			if pose.Heights[keys[j]] <= pose.Heights[keys[j-1]] {
				t.Fatalf("with %s open %s stands at %.0f, not under %s at %.0f", key, keys[j], pose.Heights[keys[j]], keys[j-1], pose.Heights[keys[j-1]])
			}
		}
		// L5 to L2 have a screen or a picture on their face, which nothing may cover.
		if 3 <= i && i < len(keys)-1 && !slices.Equal(pose.Face, []string{key, key, key, key, key}) {
			t.Fatalf("with %s open its face shows %q", key, pose.Face)
		}
	}
	for _, key := range keys {
		own := poses[key].room(keys, key)
		for _, other := range keys {
			// The drawer's own room opens under L6's selection too, which lifts it.
			if other == key || slices.Index(keys, key) < 3 && slices.Index(keys, other) < 3 {
				continue
			}
			if room := poses[other].room(keys, key); own <= room {
				t.Fatalf("%s has %.0f px of room open and %.0f with %s open", key, own, room, other)
			}
		}
	}
}

// What the browser's script measured of the page's moving picture.
type tierBeam struct {
	Labels   []struct{ Key, Words string }
	Devices  int
	Outside  []string
	Overlaps []string
	Below    float64
	Fade     string
	Behind   bool
	Pointer  string
}

// Holds the picture of a route to its five labelled devices, each with an address of its own, inside the ring and
// clear of each other.
func (self *tierPage) requireBeam(t testing.TB) {
	t.Helper()
	self.evaluate(`tierPage.select("route")`, nil)
	beam := &tierBeam{}
	self.evaluate(`tierPage.beam()`, beam)
	if beam.Devices != 4 || len(beam.Labels) != 5 {
		t.Fatalf("the network shows %d devices beside the phone and %d labels", beam.Devices, len(beam.Labels))
	}
	addresses := map[string]bool{}
	for _, label := range beam.Labels {
		start := strings.Index(label.Words, "100.")
		if start < 0 {
			t.Fatalf("%s's label has no private address: %q", label.Key, label.Words)
		}
		addresses[strings.TrimRight(label.Words[start:min(start+10, len(label.Words))], " ")] = true
		if captioned := strings.Contains(label.Words, "Privacy with no bounds"); captioned != (label.Key == "base") {
			t.Fatalf("%s's label reads %q", label.Key, label.Words)
		}
	}
	if len(addresses) != 5 {
		t.Fatalf("the five devices share addresses: %v", addresses)
	}
	if len(beam.Outside) != 0 || len(beam.Overlaps) != 0 {
		t.Fatalf("outside the beam's ring: %q; labels that collide: %q", beam.Outside, beam.Overlaps)
	}
	if beam.Below <= 0 || beam.Fade == "" || beam.Fade == "0px" || !beam.Behind {
		t.Fatalf("the ring ends %.0f px under the section, fades over %q, and lies behind the layers %t", beam.Below, beam.Fade, beam.Behind)
	}
}

// What the browser's script saw of the picture where the person asks for less motion.
type tierStill struct {
	Selected []string
	Scrub    string
	Rings    int
	Moving   int
	Beam     string
	Network  string
	Still    bool
	Wide     float64
}

// With reduced motion the stack stands open from the first frame, and two
// visits at one size draw the same picture.
func (self *tierSite) requireStill(t testing.TB, width int, height int) {
	t.Helper()
	// Beside the stack the callout of the open layer is open. A window under
	// 1200 px lists the callouts under the stack, where only a press opens one.
	selected := []string{}
	if 1200 <= width {
		selected = append(selected, "route")
	}
	pictures := [][]byte{}
	for range 2 {
		page := self.open(width, height, true)
		still := &tierStill{}
		page.evaluate(`tierPage.still()`, still)
		if !slices.Equal(still.Selected, selected) || still.Scrub != "1000" || still.Moving != 0 || !still.Still || 0 < still.Wide {
			t.Fatalf("at %d px with reduced motion the stack is %+v", width, *still)
		}
		if 1200 <= width && (still.Rings < 4 || still.Beam != "visible" || still.Network != "visible") {
			t.Fatalf("at %d px the network is closed: %+v", width, *still)
		}
		pictures = append(pictures, page.draw(`[data-stage-row]`))
		page.close()
	}
	if differ := tierPicturesDiffer(t, pictures[0], pictures[1], tierPictureStep); differ != "" {
		t.Fatalf("two visits at %d px draw the stack differently: %s", width, differ)
	}
	name := fmt.Sprintf("testdata/tier/stack-%d.png", width)
	differ := "there is none"
	if baseline, err := tierBaselines.ReadFile(name); err == nil {
		differ = tierPicturesDiffer(t, baseline, pictures[0], tierBaselineStep)
	}
	if differ != "" {
		// The log is all a container's run leaves, so the picture goes into it.
		t.Errorf("at %d px the settled stack is not its baseline %s: %s; drawn: %s", width, name, differ, base64.StdEncoding.EncodeToString(pictures[0]))
	}
}

// The settled stack at each size, as someone looked at it and found it right.
// A change to the stack's drawing replaces them.
//
//go:embed testdata/tier
var tierBaselines embed.FS

const (
	// The most a channel of one pixel, of 255, may differ between two drawings
	// of one page: Chromium's rasterizer rounds an edge now one way and now the
	// other. A part that moved, or was missing, differs by far more.
	tierPictureStep = 2
	// The same against a baseline, which another machine may have drawn: the
	// site's own rule for one pixel, 64 over its channels.
	tierBaselineStep = 21
)

// Says how two pictures differ by more than step in a channel, or nothing.
func tierPicturesDiffer(t testing.TB, first []byte, second []byte, step int) string {
	t.Helper()
	if bytes.Equal(first, second) {
		return ""
	}
	pictures := []*image.NRGBA{}
	for _, data := range [][]byte{first, second} {
		drawn, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		picture := image.NewNRGBA(drawn.Bounds())
		draw.Draw(picture, picture.Bounds(), drawn, drawn.Bounds().Min, draw.Src)
		pictures = append(pictures, picture)
	}
	if pictures[0].Rect != pictures[1].Rect {
		return fmt.Sprintf("%v and %v", pictures[0].Rect, pictures[1].Rect)
	}
	changed, most := image.Rectangle{}, 0
	for i, value := range pictures[0].Pix {
		if apart := max(int(value), int(pictures[1].Pix[i])) - min(int(value), int(pictures[1].Pix[i])); step < apart {
			x, y := i%pictures[0].Stride/4, i/pictures[0].Stride
			changed, most = changed.Union(image.Rect(x, y, x+1, y+1)), max(most, apart)
		}
	}
	if most == 0 {
		return ""
	}
	return fmt.Sprintf("up to %d of 255, within %v of %v", most, changed, pictures[0].Rect)
}

// Holds the site's own answer to the app's: the plan sheet names and prices are
// the same rows (TIER-18's one order).
func requireTierFeed(t testing.TB, feed []byte, sheet *sidecar.ComputeTiers) {
	t.Helper()
	answer := &sidecar.ComputeTiers{}
	if err := json.Unmarshal(feed, answer); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(answer.Plans)
	want, _ := json.Marshal(sheet.Plans)
	if !bytes.Equal(got, want) {
		t.Fatalf("the products page reads %s, and the app %s", got, want)
	}
}
