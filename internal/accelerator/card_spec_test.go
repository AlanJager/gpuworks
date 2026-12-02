package accelerator

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestCardSpecsAreTraceable holds every vendor's card specs to the rules a
// figure shown as a card's peak must meet: each figure is vouched for by a
// vendor document, the name was read off real hardware, and no precision is
// left unaccounted for, so an absent rate can only mean the card lacks it.
func TestCardSpecsAreTraceable(t *testing.T) {
	today := time.Now().UTC().Format(time.DateOnly)
	for _, vendor := range vendorSpecs {
		seen := map[string]bool{}
		for _, card := range vendor.cardSpecs {
			where := vendor.id + "/" + card.Name
			if seen[card.Name] {
				t.Errorf("%s: listed twice", where)
			}
			seen[card.Name] = true
			for _, problem := range cardSpecProblems(card, today) {
				t.Errorf("%s: %s", where, problem)
			}
		}
	}
}

// cardSpecProblems lists the ways one card spec breaks the traceability
// rules; TestCardSpecsAreTraceable runs it over every definition.
func cardSpecProblems(card CardSpec, today string) []string {
	var problems []string
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if card.Name == "" || NormalizeGPUName(card.Name) != card.Name {
		fail("name must be the stored form, got %q (stored as %q)", card.Name, NormalizeGPUName(card.Name))
	}
	if card.NameSeen == "" {
		fail("no record of the hardware the name was read off")
	}

	covered := map[SpecFact]bool{}
	for _, source := range card.Sources {
		u, err := url.Parse(source.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			fail("source URL %q is not an https address", source.URL)
		}
		if source.Title == "" || source.Version == "" {
			fail("source %s lacks a title or version", source.URL)
		}
		if d, err := time.Parse(time.DateOnly, source.Retrieved); err != nil || source.Retrieved > today {
			fail("source %s retrieved %q, want a past YYYY-MM-DD (%v, %v)", source.URL, source.Retrieved, d, err)
		}
		if len(source.Covers) == 0 {
			fail("source %s vouches for nothing", source.URL)
		}
		for _, fact := range source.Covers {
			covered[fact] = true
		}
	}
	need := func(fact SpecFact, why string) {
		if !covered[fact] {
			fail("%s, but no source covers %s", why, fact)
		}
	}

	stated := map[Precision]int{}
	for _, peak := range card.Peaks {
		stated[peak.Precision]++
		if peak.Stated <= 0 {
			fail("%s peak %v is not positive", peak.Precision, peak.Stated)
		}
	}
	for _, p := range card.Unsupported {
		stated[p]++
	}
	for _, p := range Precisions() {
		if stated[p] != 1 {
			fail("%s is stated %d times between Peaks and Unsupported, want once", p, stated[p])
		}
		delete(stated, p)
	}
	for p := range stated {
		fail("%q is not a precision", p)
	}
	if len(card.Peaks)+len(card.Unsupported) > 0 {
		need(FactCompute, "it states rates")
	}
	if card.MemoryBandwidthGBps < 0 {
		fail("negative memory bandwidth")
	}
	if card.MemoryBandwidthGBps > 0 {
		need(FactMemoryBandwidth, "it states a memory bandwidth")
	}
	for _, link := range card.Interconnects {
		if link.Kind != InterconnectNVLink && link.Kind != InterconnectPCIe {
			fail("unknown interconnect %q", link.Kind)
		}
		if link.GBps <= 0 {
			fail("%s bandwidth %v is not positive", link.Kind, link.GBps)
		}
		need(FactInterconnect(link.Kind), fmt.Sprintf("it states a %s bandwidth", link.Kind))
		need(FactInterconnectDirection(link.Kind), fmt.Sprintf("it says which direction its %s figure counts", link.Kind))
	}
	return problems
}

// TestCardSpecCheckWantsEachLinkSourcedOnItsOwn: a source for one link's
// figure or direction does not stand in for another link's, so a spec
// whose NVLink direction rests only on a PCIe statement fails.
func TestCardSpecCheckWantsEachLinkSourcedOnItsOwn(t *testing.T) {
	source := func(facts ...SpecFact) SpecSource {
		return SpecSource{URL: "https://example.com/x100", Title: "X100", Version: "v1", Retrieved: "2026-01-02", Covers: facts}
	}
	card := CardSpec{
		Name:        "X100",
		NameSeen:    "test",
		Unsupported: Precisions(),
		Interconnects: []Interconnect{
			{Kind: InterconnectNVLink, Generation: 4, GBps: 900, Bidirectional: true},
			{Kind: InterconnectPCIe, Generation: 5, GBps: 128, Bidirectional: true},
		},
	}
	complete := []SpecFact{
		FactCompute,
		FactInterconnect(InterconnectNVLink), FactInterconnectDirection(InterconnectNVLink),
		FactInterconnect(InterconnectPCIe), FactInterconnectDirection(InterconnectPCIe),
	}
	card.Sources = []SpecSource{source(complete...)}
	if problems := cardSpecProblems(card, "2026-12-02"); len(problems) != 0 {
		t.Fatalf("a fully sourced spec has problems: %v", problems)
	}
	for _, missing := range complete {
		var rest []SpecFact
		for _, fact := range complete {
			if fact != missing {
				rest = append(rest, fact)
			}
		}
		card.Sources = []SpecSource{source(rest...)}
		problems := cardSpecProblems(card, "2026-12-02")
		if len(problems) != 1 || !strings.Contains(problems[0], string(missing)) {
			t.Errorf("without %s: problems %v, want exactly one naming it", missing, problems)
		}
	}
}

func TestCardSpecOfMatchesTheStoredNameExactly(t *testing.T) {
	vendor := vendorSpec{id: "spec-test", cardSpecs: []CardSpec{{Name: "X100 80GB"}}}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"X100 80GB", true},
		{"  X100   80GB ", true},
		{"X100", false},
		{"X100 80GB PCIe", false},
		{"x100 80gb", false},
	} {
		got, ok := vendor.cardSpec(tc.name)
		if ok != tc.want || (ok && got.Name != "X100 80GB") {
			t.Errorf("cardSpec(%q) = %q, %v; want found=%v", tc.name, got.Name, ok, tc.want)
		}
	}
	if _, ok := CardSpecOf("no-such-vendor", nvidiaCardSpecs[0].Name); ok {
		t.Error("an unknown vendor found a card")
	}
}

func TestCardSpecOfStripsTheBrandWordTheToolPrints(t *testing.T) {
	for _, card := range nvidiaCardSpecs {
		if _, ok := CardSpecOf(VendorNVIDIA, "NVIDIA "+card.Name); !ok {
			t.Errorf("CardSpecOf(nvidia, %q) not found", "NVIDIA "+card.Name)
		}
		if _, ok := CardSpecOf(VendorAMD, card.Name); ok {
			t.Errorf("CardSpecOf(amd, %q) found an NVIDIA card", card.Name)
		}
	}
}

func TestCardSpecOfReturnsACopy(t *testing.T) {
	card, ok := CardSpecOf(VendorNVIDIA, nvidiaCardSpecs[0].Name)
	if !ok {
		t.Fatal("not found")
	}
	card.Peaks[0].Stated = -1
	card.Sources[0].Covers[0] = "changed"
	again, _ := CardSpecOf(VendorNVIDIA, nvidiaCardSpecs[0].Name)
	if again.Peaks[0].Stated == -1 || again.Sources[0].Covers[0] == "changed" {
		t.Fatal("a caller's change reached the definition")
	}
}

func TestPeakDenseHalvesASparseFigure(t *testing.T) {
	if got := (Peak{Stated: 1979, Sparse: true}).Dense(); got != 989.5 {
		t.Errorf("sparse 1979 → dense %v, want 989.5", got)
	}
	if got := (Peak{Stated: 989.4}).Dense(); got != 989.4 {
		t.Errorf("dense 989.4 → %v, want unchanged", got)
	}
	card := CardSpec{Peaks: []Peak{{Precision: PrecisionBF16, Stated: 100, Sparse: true}}, Unsupported: []Precision{PrecisionFP8}}
	if got, ok := card.Peak(PrecisionBF16); !ok || got != 50 {
		t.Errorf("Peak(bf16) = %v, %v; want 50, true", got, ok)
	}
	if _, ok := card.Peak(PrecisionFP8); ok {
		t.Error("Peak(fp8) found a rate the card does not have")
	}
}

func TestOnlyIntegerPrecisionsCountOperations(t *testing.T) {
	for _, p := range Precisions() {
		if p.Integer() != (p == PrecisionINT8) {
			t.Errorf("%s.Integer() = %v", p, p.Integer())
		}
	}
	if !slices.Contains(Precisions(), DefaultPrecision) {
		t.Errorf("default precision %s is not one of %v", DefaultPrecision, Precisions())
	}
	shown := Precisions()
	shown[0] = "changed"
	if Precisions()[0] == "changed" {
		t.Error("a caller's change reached the shown order")
	}
}
