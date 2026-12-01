package main

import (
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// v4.20.0: a 7.41 building has only its entity name; the unit name buildingKills uses comes from it. The table is
// every building of 7.42's 9107641265, where both names are present (entity name, then the unit name's tail).
func TestBuildingUnitName(t *testing.T) {
	pairs := [][2]string{
		{"dota_goodguys_tower3_bot", "goodguys_tower3_bot"}, {"dota_goodguys_tower3_mid", "goodguys_tower3_mid"},
		{"dota_goodguys_tower3_top", "goodguys_tower3_top"}, {"dota_goodguys_tower2_bot", "goodguys_tower2_bot"},
		{"dota_goodguys_tower1_bot", "goodguys_tower1_bot"}, {"dota_goodguys_tower2_mid", "goodguys_tower2_mid"},
		{"dota_goodguys_tower2_top", "goodguys_tower2_top"}, {"dota_goodguys_tower1_top", "goodguys_tower1_top"},
		{"dota_goodguys_tower4_top", "goodguys_tower4"}, {"good_rax_melee_mid", "goodguys_melee_rax_mid"},
		{"good_rax_range_mid", "goodguys_range_rax_mid"}, {"good_rax_melee_bot", "goodguys_melee_rax_bot"},
		{"good_rax_range_bot", "goodguys_range_rax_bot"}, {"good_rax_melee_top", "goodguys_melee_rax_top"},
		{"good_rax_range_top", "goodguys_range_rax_top"}, {"bad_rax_melee_bot", "badguys_melee_rax_bot"},
		{"bad_rax_range_bot", "badguys_range_rax_bot"}, {"bad_rax_range_mid", "badguys_range_rax_mid"},
		{"bad_rax_melee_mid", "badguys_melee_rax_mid"}, {"bad_rax_melee_top", "badguys_melee_rax_top"},
		{"bad_rax_range_top", "badguys_range_rax_top"}, {"dota_badguys_fort", "badguys_fort"},
		{"dota_goodguys_fort", "goodguys_fort"}, {"dota_badguys_tower4_top", "badguys_tower4"},
		{"dota_badguys_tower2_top", "badguys_tower2_top"}, {"dota_badguys_tower1_top", "badguys_tower1_top"},
		{"dota_badguys_tower2_mid", "badguys_tower2_mid"}, {"dota_badguys_tower1_mid", "badguys_tower1_mid"},
		{"dota_badguys_tower2_bot", "badguys_tower2_bot"}, {"dota_badguys_tower3_bot", "badguys_tower3_bot"},
		{"dota_badguys_tower3_top", "badguys_tower3_top"}, {"dota_badguys_tower3_mid", "badguys_tower3_mid"},
		{"dota_badguys_tower4_bot", "badguys_tower4"}, {"dota_goodguys_tower4_bot", "goodguys_tower4"},
		{"dota_goodguys_tower1_mid", "goodguys_tower1_mid"}, {"dota_badguys_tower1_bot", "badguys_tower1_bot"},
	}
	for _, p := range pairs {
		if got := buildingUnitName(p[0]); got != p[1] {
			t.Errorf("buildingUnitName(%q) = %q, want %q", p[0], got, p[1])
		}
	}
	for _, bad := range []string{"", "dota_goodguys_tower5_top", "dota_goodguys_tower1_left", "good_rax_mega_mid", "bad_rax_melee",
		"dota_neutralguys_fort", "npc_dota_goodguys_fort", "dota_goodguys_shrine1", "ent_dota_fountain_good"} {
		if got := buildingUnitName(bad); got != "" {
			t.Errorf("buildingUnitName(%q) = %q, want empty", bad, got)
		}
	}
}

// v4.20.0: a building writes at most one HP row per second — the HP at the second's end; the list is ordered by
// name and cell, the rows point into it and stop at the game's last second.
func TestBuildingHealthRows(t *testing.T) {
	o := &objTrack{buildings: map[int32]*buildingTrack{
		7: {b: Building{Name: "goodguys_tower4", X: 84, Y: 86, MaxHP: 2600}, hp: 2600, row: -1},
		5: {b: Building{Name: "goodguys_tower4", X: 82, Y: 90, MaxHP: 2600}, hp: 2600, row: -1},
		9: {b: Building{Name: "badguys_tower1_mid", X: 134, Y: 134, MaxHP: 1800}, hp: 1800, row: -1},
	}}
	o.writeHP(o.buildings[9], 9, 300, 1750)
	o.writeHP(o.buildings[9], 9, 300, 1700) // same second: the row takes the later HP
	o.writeHP(o.buildings[7], 7, 300, 2590)
	o.writeHP(o.buildings[9], 9, 301, 1650)
	o.writeHP(o.buildings[9], 9, 305, 0)
	o.writeHP(o.buildings[5], 5, 900, 100) // past the end
	bs, hp := buildingsOut(o.buildings, o.hpRows, 600)
	wantB := []Building{{"badguys_tower1_mid", 134, 134, 1800}, {"goodguys_tower4", 82, 90, 2600}, {"goodguys_tower4", 84, 86, 2600}}
	if !slices.Equal(bs, wantB) {
		t.Errorf("buildings %+v, want %+v", bs, wantB)
	}
	wantHP := []BuildingHP{{300, 0, 1700}, {300, 2, 2590}, {301, 0, 1650}, {305, 0, 0}}
	if !slices.Equal(hp, wantHP) {
		t.Errorf("buildingHealth %+v, want %+v", hp, wantHP)
	}
	if b, h := buildingsOut(nil, nil, 600); b != nil || h != nil {
		t.Errorf("no buildings: %v %v", b, h)
	}
}

// v4.20.0: laneWaveTrack keeps every second to 12:00, then every other second.
func TestNextWaveSecond(t *testing.T) {
	var got []int
	for s := 716; s <= 726; s = nextWaveSecond(s) {
		got = append(got, s)
	}
	if want := []int{716, 717, 718, 719, 720, 722, 724, 726}; !slices.Equal(got, want) {
		t.Errorf("wave seconds %v, want %v", got, want)
	}
}

// v4.20.0: heals sum per (second, healer, hero, ability, on illusions), pregame seconds floored.
func TestHealSeconds(t *testing.T) {
	got := healSeconds([]healHit{
		{T: 100.2, src: 4, dst: 1, amt: 50, by: "item_guardian_greaves"},
		{T: 100.9, src: 4, dst: 1, amt: 25, by: "item_guardian_greaves"},
		{T: 100.5, src: 4, dst: 1, amt: 7, by: "witch_doctor_voodoo_restoration"},
		{T: 100.5, src: 4, dst: 0, amt: 9, by: "witch_doctor_voodoo_restoration", ill: true},
		{T: 100.6, src: 4, dst: 0, amt: 11, by: "witch_doctor_voodoo_restoration"},
		{T: 101.0, src: 1, dst: 1, amt: 30, by: "item_magic_wand"},
		{T: -0.5, src: 2, dst: 2, amt: 15, by: "item_faerie_fire"},
	})
	want := []HealSecond{
		{T: -1, Src: 2, Dst: 2, By: "item_faerie_fire", Amount: 15},
		{T: 100, Src: 4, Dst: 0, By: "witch_doctor_voodoo_restoration", Amount: 11},
		{T: 100, Src: 4, Dst: 0, By: "witch_doctor_voodoo_restoration", Amount: 9, Ill: 1},
		{T: 100, Src: 4, Dst: 1, By: "item_guardian_greaves", Amount: 75},
		{T: 100, Src: 4, Dst: 1, By: "witch_doctor_voodoo_restoration", Amount: 7},
		{T: 101, Src: 1, Dst: 1, By: "item_magic_wand", Amount: 30},
	}
	if !slices.Equal(got, want) {
		t.Errorf("healSeconds\n got %+v\nwant %+v", got, want)
	}
}

// v4.20.0: an illusion life's source is the modifier made with an item or ability in the tick its modifier_illusion
// was made and for as long — whichever arrives first; a later buff of its own hero (Dark Seer's Ion Shell on a
// Wall of Replica copy, 9016945136), an aura of the same tick or a debuff does not name it; a reused entity starts
// a new life; an illusion rune's copy is named by its label.
func TestIllusionSources(t *testing.T) {
	o := &objTrack{}
	// Wall of Replica, 9016945136: the wall's modifier, modifier_illusion, then Ion Shell 2 s later
	o.illusionEntry(1, 1053.6, false, "", 1212.700, 30, "dark_seer_wall_of_replica")
	o.illusionEntry(1, 1053.6, true, "", 1212.700, 30, "")
	o.illusionEntry(1, 1055.6, false, "", 1214.667, 26, "dark_seer_ion_shell")
	if src := o.illusions[1].src; src != "dark_seer_wall_of_replica" {
		t.Errorf("wall copy: %q", src)
	}
	// Manta, modifier_illusion first; an ally's aura (0.5 s is filtered before) and a same-tick debuff of another length
	o.illusionEntry(2, 10, true, "manta_0", 500.0, 18, "")
	o.illusionEntry(2, 10, false, "", 500.0, 4, "item_skadi")
	if src := o.illusions[2].src; src != "" {
		t.Errorf("a same-tick 4 s debuff named the copy: %q", src)
	}
	o.illusionEntry(2, 10, false, "", 500.0, 18, "item_manta")
	o.illusionEntry(2, 11, false, "", 501.0, 12, "item_crimson_guard")
	if src := o.illusions[2].src; src != "item_manta" {
		t.Errorf("manta copy: %q", src)
	}
	// 7.42 reuses the entity: a rune's copy (label rune_0), then a Manta copy
	o.illusionEntry(3, 20, true, "rune_0", 1945.433, 75, "")
	if src := o.illusions[3].src; src != "rune" {
		t.Errorf("rune copy: %q", src)
	}
	o.illusionEntry(3, 250, true, "manta_0", 2176.800, 18, "")
	o.illusionEntry(3, 250, false, "", 2176.800, 18, "item_manta")
	if src := o.illusions[3].src; src != "item_manta" {
		t.Errorf("reused entity, manta life: %q", src)
	}
	// Phantom Lancer's own copy: no modifier names it
	o.illusionEntry(4, 30, true, "", 800.0, 8, "")
	o.illusionEntry(4, 30, false, "", 800.0, 1, "phantom_lancer_doppelwalk")
	if src := o.illusions[4].src; src != "" {
		t.Errorf("PL copy: %q", src)
	}

	il := &illusionTrack{player: 1, alive: true, src: "item_manta"}
	s := &ParserState{Obj: objTrack{illusions: map[uint32]*illusionTrack{
		10: il,
		11: {player: 1, src: "item_manta", alive: true},
		12: {player: 1, src: "", alive: false},          // dead, no say
		20: {player: 3, src: "item_manta", alive: true}, // another player's
		21: {player: 3, src: "", alive: true},           // a copy without a source
	}}}
	for _, c := range []struct {
		player int
		want   string
	}{{1, "item_manta"}, {3, ""}, {5, ""}} {
		if got := s.illusionSrc(c.player); got != c.want {
			t.Errorf("illusionSrc(%d) = %q, want %q", c.player, got, c.want)
		}
	}
	got := illusionSeconds([]illusionHit{
		{T: 50.1, a: 1, v: 6, d: 40, src: "item_manta"},
		{T: 50.8, a: 1, v: 6, d: 45, src: "item_manta"},
		{T: 50.8, a: 1, v: 6, d: 10},
		{T: 51.0, a: 1, v: 7, d: 30, src: "item_manta"},
	})
	want := []IllusionDamageSecond{{50, 1, 6, 10, ""}, {50, 1, 6, 85, "item_manta"}, {51, 1, 7, 30, "item_manta"}}
	if !slices.Equal(got, want) {
		t.Errorf("illusionSeconds %+v, want %+v", got, want)
	}
}

// v4.20.0: a neutral row is written when the item or its enhancement changes, not before the first one.
func TestRecordNeutral(t *testing.T) {
	var w wideTrack
	w.recordNeutral(10, "", "")
	w.recordNeutral(287.53, "item_chipped_vest", "item_enhancement_brawny")
	w.recordNeutral(290, "item_chipped_vest", "item_enhancement_brawny")
	w.recordNeutral(995.1, "item_metamorphic_mandible", "item_enhancement_brawny")
	w.recordNeutral(1500, "item_metamorphic_mandible", "item_enhancement_crude")
	w.recordNeutral(1600, "", "item_enhancement_crude")
	want := []NeutralRow{
		{287.5, "item_chipped_vest", "item_enhancement_brawny"},
		{995.1, "item_metamorphic_mandible", "item_enhancement_brawny"},
		{1500, "item_metamorphic_mandible", "item_enhancement_crude"},
		{1600, "", "item_enhancement_crude"},
	}
	if !slices.Equal(w.Neutral, want) {
		t.Errorf("neutral rows %+v, want %+v", w.Neutral, want)
	}
}

func TestGlyphTeam(t *testing.T) {
	for team, want := range map[int32]string{2: "radiant", 3: "dire", 0: "", 1: "", 5: "", -1: ""} {
		if got := glyphTeam(team); got != want {
			t.Errorf("glyphTeam(%d) = %q, want %q", team, got, want)
		}
	}
}

// v4.20.0 on a real replay (OBJ_REPLAY=<.dem>): every destroyed building reaches HP 0 within a second of its
// buildingKills entry; the players' damage to a building shows as its HP falling in that second (or the next — the
// entity clock lags the combat log by a fraction of a second); healSeconds adds up to heroHealing; the wave track
// steps 1 s to 12:00 and 2 s after; the neutral timeline ends on neutralName.
func TestObjectivesReplay(t *testing.T) {
	demPath := os.Getenv("OBJ_REPLAY")
	if demPath == "" {
		t.Skip("OBJ_REPLAY not set")
	}
	bin := filepath.Join(t.TempDir(), "parser")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, demPath).Output()
	if err != nil {
		t.Fatalf("parser run: %v", err)
	}
	var got Match
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("parser stdout not JSON: %v", err)
	}

	if len(got.Buildings) != 36 {
		t.Fatalf("%d buildings, want 36", len(got.Buildings))
	}
	drop := map[[2]int]int{} // (building, second) → HP lost in it
	hpAt := map[[2]int]int{}
	last := map[int]int{}
	for _, r := range got.BuildingHealth {
		prev, ok := last[r.B]
		if !ok {
			prev = got.Buildings[r.B].MaxHP
		}
		drop[[2]int{r.B, r.T}], hpAt[[2]int{r.B, r.T}], last[r.B] = prev-r.HP, r.HP, r.HP
	}
	byName := map[string][]int{}
	for i, b := range got.Buildings {
		byName[b.Name] = append(byName[b.Name], i)
	}
	near := func(b, sec int, ok func(k [2]int) bool) bool {
		for _, dt := range []int{-1, 0, 1} {
			if ok([2]int{b, sec + dt}) {
				return true
			}
		}
		return false
	}
	for _, k := range got.BuildingKills {
		sec, found := int(math.Floor(k.Time)), false
		for _, b := range byName[k.Building[len("npc_dota_"):]] {
			found = found || near(b, sec, func(key [2]int) bool { hp, ok := hpAt[key]; return ok && hp == 0 })
		}
		if !found {
			t.Errorf("%s destroyed at %.1f: no HP 0 within a second", k.Building, k.Time)
		}
	}
	hits, fell := 0, 0
	type objSecond struct {
		o string
		t int
	}
	seen := map[objSecond]bool{}
	for _, o := range got.ObjectiveDamageSeconds {
		bs, ok := byName[o.O]
		key := objSecond{o.O, o.T}
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		hits++
		for _, b := range bs {
			if near(b, o.T, func(k [2]int) bool { return drop[k] > 0 }) {
				fell++
				break
			}
		}
	}
	if hits == 0 || float64(fell) < 0.95*float64(hits) {
		t.Errorf("HP fell in %d of %d seconds the players hit a building", fell, hits)
	}
	t.Logf("%d buildings, %d HP rows; HP fell within a second in %d of %d (building, second) the players hit", len(got.Buildings), len(got.BuildingHealth), fell, hits)

	var healed [10]int
	for _, h := range got.HealSeconds {
		if h.Src >= 0 && h.Src < 10 && h.Src != h.Dst && got.Players[h.Src].IsRadiant == got.Players[h.Dst].IsRadiant {
			healed[h.Src] += h.Amount
		}
	}
	for i, p := range got.Players {
		if healed[i] != p.HeroHealing {
			t.Errorf("player %d: healSeconds to allies %d, heroHealing %d", i, healed[i], p.HeroHealing)
		}
		if n := len(p.Stats.NeutralTimeline); p.NeutralName != "" && (n == 0 || p.Stats.NeutralTimeline[n-1].Item != p.NeutralName) {
			t.Errorf("player %d: neutral timeline does not end on %s", i, p.NeutralName)
		}
	}

	for i, r := range got.LaneWaveTrack {
		want := i
		if i > laneWaveLast {
			want = laneWaveLast + 2*(i-laneWaveLast)
		}
		if r.T != want || len(r.W) != 18 {
			t.Fatalf("wave row %d: t %d (want %d), %d values", i, r.T, want, len(r.W))
		}
	}
	if n := len(got.LaneWaveTrack); n == 0 || got.LaneWaveTrack[n-1].T < got.DurationSeconds-1 {
		t.Errorf("wave track stops at row %d of a %d s game", n, got.DurationSeconds)
	}
	t.Logf("%d heal rows, %d illusion damage rows, %d illusion kills, %d glyphs, %d wave rows",
		len(got.HealSeconds), len(got.IllusionDamageSeconds), len(got.IllusionKills), len(got.GlyphEvents), len(got.LaneWaveTrack))
	tenth := func(v float64) bool { return math.Abs(v*10-math.Round(v*10)) < 1e-6 }
	for _, g := range got.GlyphEvents {
		if g.Team != "radiant" && g.Team != "dire" || g.T < 0 || !tenth(g.T) {
			t.Errorf("glyph %+v", g)
		}
	}
	for _, k := range got.IllusionKills {
		if !tenth(k.T) {
			t.Errorf("illusion kill time %v not to 0.1 s", k.T)
		}
	}
	// 9016945136: Dark Seer's Wall of Replica copies were named after the Ion Shell and Surge he later put on them
	if got.ID == 9016945136 {
		named := 0
		for _, x := range got.IllusionDamageSeconds {
			if got.Players[x.A].HeroName == "Dark Seer" && x.Src != "" {
				if x.Src != "dark_seer_wall_of_replica" {
					t.Errorf("Dark Seer's copy hit at %d named %q", x.T, x.Src)
				}
				named++
			}
		}
		for _, k := range got.IllusionKills {
			if got.Players[k.A].HeroName == "Dark Seer" && k.Src != "" && k.Src != "dark_seer_wall_of_replica" {
				t.Errorf("Dark Seer's copy kill at %.1f named %q", k.T, k.Src)
			}
		}
		if named < 50 {
			t.Errorf("%d of Dark Seer's copy hits name the wall", named)
		}
	}
}
