package main

// Regression test for team-per-player assignment.
// Ensures parser output isRadiant/isVictory matches OpenDota ground truth
// (the source of truth, not the previous parser output).
//
// Reproduces the bug from match 8788500456 where Radiant/Dire was swapped
// for several players because the parser hardcoded `IsRadiant: i < 5`.

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/dotabuff/manta/dota"
)

type opendotaPlayer struct {
	HeroID    int   `json:"hero_id"`
	AccountID int64 `json:"account_id"`
	IsRadiant bool  `json:"isRadiant"`
}

type opendotaMatch struct {
	MatchID    int64            `json:"match_id"`
	RadiantWin bool             `json:"radiant_win"`
	Players    []opendotaPlayer `json:"players"`
}

// Unit test for buildTalents (v4.1.0 talent extraction).
// Talent slots arrive as map[slotIdx]AbilityEntityInfo collected from the
// hero entity's m_vecAbilities. Hero ability lists carry the 8 talents in
// tier order (two per tier), so with exactly 8 slots the tier is derivable
// (10/15/20/25); otherwise level must be omitted (0).
func TestBuildTalents(t *testing.T) {
	t.Run("full 8 slots derive tiers", func(t *testing.T) {
		slots := map[int]AbilityEntityInfo{
			10: {Name: "special_bonus_unique_axe_8", Level: 1}, // tier 10 left
			11: {Name: "special_bonus_movement_speed_20"},      // tier 10 right, not chosen
			12: {Name: "special_bonus_strength_12"},            // tier 15 left, not chosen
			13: {Name: "special_bonus_unique_axe_4", Level: 1}, // tier 15 right
			14: {Name: "special_bonus_unique_axe_5", Level: 1}, // tier 20 left
			15: {Name: "special_bonus_hp_500"},                 // tier 20 right, not chosen
			16: {Name: "special_bonus_unique_axe_2", Level: 1}, // tier 25 left
			17: {Name: "special_bonus_unique_axe_3"},           // tier 25 right, not chosen
		}
		got := buildTalents(slots)
		want := []struct {
			level int
			name  string
		}{
			{10, "special_bonus_unique_axe_8"},
			{15, "special_bonus_unique_axe_4"},
			{20, "special_bonus_unique_axe_5"},
			{25, "special_bonus_unique_axe_2"},
		}
		if len(got) != len(want) {
			t.Fatalf("got %d talents, want %d: %+v", len(got), len(want), got)
		}
		for i, w := range want {
			if got[i].Level != w.level || got[i].Name != w.name {
				t.Errorf("talent[%d]: got {%d %s}, want {%d %s}",
					i, got[i].Level, got[i].Name, w.level, w.name)
			}
		}
	})

	t.Run("excluded generic special_bonus abilities", func(t *testing.T) {
		slots := map[int]AbilityEntityInfo{
			5:  {Name: "special_bonus_attributes", Level: 7},
			6:  {Name: "special_bonus_base", Level: 1},
			10: {Name: "special_bonus_unique_axe_8", Level: 1},
		}
		got := buildTalents(slots)
		if len(got) != 1 || got[0].Name != "special_bonus_unique_axe_8" {
			t.Fatalf("expected only the real talent, got %+v", got)
		}
	})

	t.Run("non-8 slot count omits tier level", func(t *testing.T) {
		slots := map[int]AbilityEntityInfo{
			12: {Name: "special_bonus_unique_a", Level: 1},
			14: {Name: "special_bonus_unique_b", Level: 1},
		}
		got := buildTalents(slots)
		if len(got) != 2 {
			t.Fatalf("got %d talents, want 2: %+v", len(got), got)
		}
		for _, tt := range got {
			if tt.Level != 0 {
				t.Errorf("level must be omitted (0) when tier not derivable, got %d", tt.Level)
			}
		}
		// Slot order preserved
		if got[0].Name != "special_bonus_unique_a" || got[1].Name != "special_bonus_unique_b" {
			t.Errorf("slot order not preserved: %+v", got)
		}
	})

	t.Run("empty input yields empty non-nil slice", func(t *testing.T) {
		got := buildTalents(map[int]AbilityEntityInfo{})
		if got == nil {
			t.Fatal("talents must be non-nil so JSON emits [] not null")
		}
		if len(got) != 0 {
			t.Fatalf("expected empty, got %+v", got)
		}
	})
}

// Regression tests for hero resolution (v4.1.1).
// Match 8824123966 ground truth (Stratz): Faceless Void (41) and Largo (155)
// came out as heroId=0 / "Hero_0" because:
//   - entity class suffixes like "FacelessVoid" had no no-separator alias in
//     the npc-name map (only "faceless_void"), so the class-name fallback failed;
//   - Largo (155) and Kez (152) were missing from the compiled tables entirely;
//   - m_nSelectedHeroID is exposed as uint32 in newer replays (GetInt32 read
//     failed) and carries the hero ID doubled — same encoding artifact as
//     m_iPlayerID (see replayPlayerToIndex).
func TestHeroNameStringToID(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		// combat-log npc suffixes (worked before the fix — regression guard)
		{"faceless_void", 41},
		{"axe", 2},
		{"void_spirit", 126},
		// entity class suffixes (CDOTA_Unit_Hero_*) — failed before the fix
		{"FacelessVoid", 41},
		{"Void_Spirit", 126},
		{"Sand_King", 16},
		// new heroes — missing from tables before the fix
		{"largo", 155},
		{"Largo", 155},
		{"kez", 145}, // real PlayerResource id (152 does not exist; was a map typo)
		{"ringmaster", 131},
		{"bex", 150}, // Bex & Bogg (npc_dota_hero_bex), Valve 2026-12-10
		{"Bex", 150},
		// unknown stays 0, never invented
		{"totally_unknown_hero", 0},
	}
	for _, c := range cases {
		if got := heroNameStringToID(c.in); got != c.want {
			t.Errorf("heroNameStringToID(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// A unit that is not a hero must not resolve to a player. Live case: match
// 9032897977, a 1v1 lobby (Luna vs Puck) with slots 2–9 empty (heroId 0). A
// Radiant creep's last hit on Puck resolved to heroId 0 → slot 2, which came
// out as Hero_0 with 1 kill, 43 courier casts and 1.6s of stuns.
func TestHeroNameToPlayerIndexEmptySlots(t *testing.T) {
	state := &ParserState{}
	for i := range state.Players {
		state.Players[i] = &PlayerState{}
	}
	state.Players[0].HeroID = 48 // Luna
	state.Players[1].HeroID = 13 // Puck

	cases := []struct {
		in   string
		want int
	}{
		{"npc_dota_hero_luna", 0},
		{"npc_dota_hero_puck", 1},
		{"npc_dota_creep_goodguys_melee", -1},
		{"npc_dota_courier", -1},
		{"npc_dota_goodguys_tower1_mid", -1},
		{"npc_dota_hero_axe", -1}, // a hero nobody picked
		{"", -1},
	}
	for _, c := range cases {
		if got := heroNameToPlayerIndex(c.in, state); got != c.want {
			t.Errorf("heroNameToPlayerIndex(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestDecodeSelectedHeroID(t *testing.T) {
	cases := []struct {
		raw    interface{}
		want   int
		wantOK bool
	}{
		// legacy replays: plain int32
		{int32(41), 41, true},
		{int32(0), 0, true},
		// newer replays: uint32 with the ID doubled (match 8824123966:
		// slot0=82→41 Faceless Void, slot7=310→155 Largo, slot6=26→13 Puck)
		{uint32(82), 41, true},
		{uint32(310), 155, true},
		{uint32(26), 13, true},
		{uint32(0), 0, true},
		// property absent (manta Get returns nil)
		{nil, 0, false},
	}
	for _, c := range cases {
		got, ok := decodeSelectedHeroID(c.raw)
		if got != c.want || ok != c.wantOK {
			t.Errorf("decodeSelectedHeroID(%v %T) = (%d,%v), want (%d,%v)",
				c.raw, c.raw, got, ok, c.want, c.wantOK)
		}
	}
}

func TestGetHeroNameNewHeroes(t *testing.T) {
	cases := []struct {
		id   int
		want string
	}{
		{41, "Faceless Void"},
		{145, "Kez"}, // real id (152 never existed — old map typo)
		{131, "Ringmaster"},
		{155, "Largo"},
		{150, "Bex & Bogg"}, // was "Hero_150" in match 9132218631
		{9999, "Hero_9999"}, // unknown id keeps explicit fallback
	}
	for _, c := range cases {
		if got := getHeroName(c.id); got != c.want {
			t.Errorf("getHeroName(%d) = %q, want %q", c.id, got, c.want)
		}
	}
}

func TestTeamAssignmentMatchesOpenDota(t *testing.T) {
	cases := []string{"8582691771", "8591372106", "8591453147"}

	bin := filepath.Join(t.TempDir(), "parser")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}

	for _, mid := range cases {
		t.Run(mid, func(t *testing.T) {
			demPath := filepath.Join("test-replays", mid+".dem")
			odPath := filepath.Join("test-replays", mid+"_opendota.json")
			if _, err := os.Stat(demPath); err != nil {
				t.Skipf("no replay: %v", err)
			}
			if _, err := os.Stat(odPath); err != nil {
				t.Skipf("no opendota json: %v", err)
			}

			out, err := exec.Command(bin, demPath).Output()
			if err != nil {
				t.Fatalf("parser run: %v", err)
			}
			var got Match
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("parser stdout not JSON: %v", err)
			}

			raw, err := os.ReadFile(odPath)
			if err != nil {
				t.Fatal(err)
			}
			var od opendotaMatch
			if err := json.Unmarshal(raw, &od); err != nil {
				t.Fatal(err)
			}

			if got.DidRadiantWin != od.RadiantWin {
				t.Errorf("didRadiantWin: got=%v want=%v", got.DidRadiantWin, od.RadiantWin)
			}

			truthByHero := make(map[int]bool, len(od.Players))
			for _, p := range od.Players {
				truthByHero[p.HeroID] = p.IsRadiant
			}

			for _, p := range got.Players {
				want, ok := truthByHero[p.HeroID]
				if !ok {
					t.Errorf("hero %d (%s) missing from opendota ground truth", p.HeroID, p.HeroName)
					continue
				}
				if p.IsRadiant != want {
					t.Errorf("hero %d (%s) isRadiant: got=%v want=%v",
						p.HeroID, p.HeroName, p.IsRadiant, want)
				}
				wantVictory := want == od.RadiantWin
				if p.IsVictory != wantVictory {
					t.Errorf("hero %d (%s) isVictory: got=%v want=%v",
						p.HeroID, p.HeroName, p.IsVictory, wantVictory)
				}
			}
		})
	}
}

// v4.3.0: deward attribution. Combat-log помечает истёкший вард как
// attacker == target; снос врагом — attacker = герой. isWardDeward отделяет одно
// от другого, чтобы естественное истечение не засчитывалось как deward.
func TestIsWardDeward(t *testing.T) {
	cases := []struct {
		name, target, attacker string
		want                   bool
	}{
		{"sentry killed by hero", "npc_dota_sentry_wards", "npc_dota_hero_hoodwink", true},
		{"observer killed by hero", "npc_dota_observer_wards", "npc_dota_hero_bane", true},
		{"sentry expired", "npc_dota_sentry_wards", "npc_dota_sentry_wards", false},
		{"observer expired", "npc_dota_observer_wards", "npc_dota_observer_wards", false},
		{"not a ward", "npc_dota_hero_axe", "npc_dota_hero_lina", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isWardDeward(c.target, c.attacker); got != c.want {
				t.Errorf("isWardDeward(%q,%q) = %v, want %v", c.target, c.attacker, got, c.want)
			}
		})
	}
}

// v4.3.0: ward lifetime. finalizeWard на удалении сущности проставляет
// EndTime/Duration в WardEvent игрока; варды без удаления (живы до конца) Duration
// не получают и не портят среднюю.
func TestFinalizeWard(t *testing.T) {
	mkState := func() *ParserState {
		s := &ParserState{ActiveWards: make(map[int32]*activeWard)}
		s.Players[3] = &PlayerState{Wards: []WardEvent{{Time: 100, Type: 0}}}
		s.ActiveWards[42] = &activeWard{playerIdx: 3, sliceIdx: 0, start: 100}
		return s
	}

	t.Run("sets duration on deletion", func(t *testing.T) {
		s := mkState()
		finalizeWard(s, 42, 360) // прожил 260с
		w := s.Players[3].Wards[0]
		if w.EndTime != 360 || w.Duration != 260 {
			t.Errorf("EndTime=%v Duration=%v, want 360/260", w.EndTime, w.Duration)
		}
		if _, ok := s.ActiveWards[42]; ok {
			t.Error("entry not removed from ActiveWards")
		}
	})

	t.Run("unknown entity is a no-op", func(t *testing.T) {
		s := mkState()
		finalizeWard(s, 999, 360)
		if s.Players[3].Wards[0].Duration != 0 {
			t.Error("untracked deletion mutated a ward")
		}
	})

	t.Run("negative duration clamped to 0", func(t *testing.T) {
		s := mkState()
		finalizeWard(s, 42, 50) // now < start
		if s.Players[3].Wards[0].Duration != 0 {
			t.Errorf("Duration=%v, want 0", s.Players[3].Wards[0].Duration)
		}
	})
}

// rolePlayer builds a PlayerState with the fields assignPositions reads:
// last hits at minute 10 and over the match, wards placed, final net worth.
func rolePlayer(radiant bool, lh10, lh, wards, nw int) *PlayerState {
	ps := &PlayerState{HeroID: 1, IsRadiant: radiant, LastHits: lh, NetWorth: nw}
	for m := 1; m <= 30; m++ {
		cur := lh10 * m / 10
		if m > 10 {
			cur = lh10 + (lh-lh10)*(m-10)/20
		}
		ps.MinuteSnapshots = append(ps.MinuteSnapshots, MinuteSnapshot{LH: cur})
	}
	for w := 0; w < wards; w++ {
		ps.Wards = append(ps.Wards, WardEvent{Time: float64(60 * (w + 1))})
	}
	return ps
}

func checkPermutation(t *testing.T, pos map[int]int) {
	t.Helper()
	for _, team := range [][]int{{0, 1, 2, 3, 4}, {5, 6, 7, 8, 9}} {
		seen := map[int]bool{}
		for _, idx := range team {
			seen[pos[idx]] = true
		}
		for s := 1; s <= 5; s++ {
			if !seen[s] {
				t.Errorf("team %v: slot %d missing — not a permutation: %v", team, s, pos)
			}
		}
	}
}

// assignPositions must ALWAYS emit a clean 1..5 permutation per team — the
// bucket-per-lane version before 4.6 could not: a safe-lane trilane produced
// 1+5+5 and no pos-4 (live case: match 8919464063, Dire [5,1,3,5,2] — the
// roaming four and the hard five both labelled 5).
func TestAssignPositionsTrilanePermutation(t *testing.T) {
	state := &ParserState{}
	// Dire mirrors Даня's game: trilane on safe (farming Lifestealer, roaming
	// Pudge, warding Lion), SF mid, Rubick alone on off and farming it.
	state.Players[0] = rolePlayer(false, 55, 300, 0, 24000) // Lifestealer, safe
	state.Players[1] = rolePlayer(false, 8, 60, 6, 10000)   // Pudge, safe (roams)
	state.Players[2] = rolePlayer(false, 4, 40, 25, 7000)   // Lion, safe
	state.Players[3] = rolePlayer(false, 60, 280, 1, 22000) // SF, mid
	state.Players[4] = rolePlayer(false, 30, 150, 2, 9600)  // Rubick, off solo
	// Radiant: an ordinary 2-1-2.
	state.Players[5] = rolePlayer(true, 60, 320, 0, 26000) // carry, safe
	state.Players[6] = rolePlayer(true, 5, 40, 30, 8000)   // hard support, safe
	state.Players[7] = rolePlayer(true, 55, 260, 2, 23000) // mid
	state.Players[8] = rolePlayer(true, 40, 200, 0, 18000) // offlaner
	state.Players[9] = rolePlayer(true, 10, 70, 15, 11000) // soft support, off

	lanes := map[int]string{
		0: "safe", 1: "safe", 2: "safe", 3: "mid", 4: "off",
		5: "safe", 6: "safe", 7: "mid", 8: "off", 9: "off",
	}
	pos := assignPositions(state, lanes, 1800)

	want := map[int]int{
		0: 1, // the farmer of the trilane → carry
		3: 2,
		4: 3, // alone on off and farming it → offlaner
		1: 4, // two supports in one lane: the one who farmed more is the four
		2: 5,
		5: 1, 6: 5, 7: 2, 8: 3, 9: 4,
	}
	for idx, p := range want {
		if pos[idx] != p {
			t.Errorf("player %d: got pos %d, want %d", idx, pos[idx], p)
		}
	}
	checkPermutation(t, pos)
}

// v4.7.5 regression, match 9029043679 (real numbers). The 4.7.4 rule let a
// lane's net worth at mid-game pick its core: Zeus out-earned the Io carry by
// kills and became pos 1 with Io pos 4; Dire's lone warding Lion became the
// carry and the farming Monkey King (lane "jungle") the leftover pos 4.
func TestAssignPositionsLastHitsBeatKillGold(t *testing.T) {
	state := &ParserState{}
	// lh10, lh, wards (max of placed and bought), final net worth
	state.Players[0] = rolePlayer(true, 39, 213, 3, 13109)   // Sniper, mid
	state.Players[1] = rolePlayer(true, 42, 100, 0, 9069)    // Magnus, off
	state.Players[2] = rolePlayer(true, 3, 148, 26, 12663)   // Earthshaker, off
	state.Players[3] = rolePlayer(true, 21, 167, 5, 11820)   // Io, safe
	state.Players[4] = rolePlayer(true, 9, 97, 22, 12984)    // Zeus, safe
	state.Players[5] = rolePlayer(false, 52, 268, 0, 25448)  // Monkey King, jungle
	state.Players[6] = rolePlayer(false, 38, 290, 3, 25549)  // Nature's Prophet, off
	state.Players[7] = rolePlayer(false, 2, 62, 38, 11600)   // Shadow Shaman, off
	state.Players[8] = rolePlayer(false, 6, 42, 34, 11083)   // Lion, safe
	state.Players[9] = rolePlayer(false, 33, 158, 1, 16813)  // Primal Beast, mid
	lanes := map[int]string{
		0: "mid", 1: "off", 2: "off", 3: "safe", 4: "safe",
		5: "jungle", 6: "off", 7: "off", 8: "safe", 9: "mid",
	}
	pos := assignPositions(state, lanes, 2069)
	want := map[int]int{
		0: 2, 1: 3, 2: 4, 3: 1, 4: 5,
		5: 1, 6: 3, 7: 4, 8: 5, 9: 2,
	}
	for idx, p := range want {
		if pos[idx] != p {
			t.Errorf("player %d: got pos %d, want %d", idx, pos[idx], p)
		}
	}
	checkPermutation(t, pos)
}

// A ward BUYER counts as a support even when the placements were dropped
// (wards placed by a teammate after a drop are credited to the placer).
func TestAssignPositionsCountsWardPurchases(t *testing.T) {
	state := &ParserState{}
	for i := 0; i < 10; i++ {
		state.Players[i] = rolePlayer(i < 5, 30, 150, 0, 15000-i*100)
	}
	// Radiant: player 4 farmed like a core but bought 30 wards.
	for w := 0; w < 30; w++ {
		state.Players[4].ItemPurchases = append(state.Players[4].ItemPurchases, ItemPurchase{ItemName: "item_ward_observer"})
	}
	state.Players[3] = rolePlayer(true, 5, 30, 0, 6000)
	lanes := map[int]string{0: "safe", 1: "mid", 2: "off", 3: "off", 4: "safe", 5: "safe", 6: "mid", 7: "off", 8: "off", 9: "safe"}
	pos := assignPositions(state, lanes, 1800)
	if pos[4] < 4 {
		t.Errorf("ward buyer: got pos %d, want a support slot", pos[4])
	}
	checkPermutation(t, pos)
}

// A 1v1 (live case 8999975429: KotL vs Ember, eight empty slots) must not
// hand the empty slots positions past 5 — they belong to no team.
func TestAssignPositionsOneVsOne(t *testing.T) {
	state := &ParserState{}
	for i := 0; i < 10; i++ {
		state.Players[i] = &PlayerState{IsRadiant: false} // empty slot, HeroID 0
	}
	state.Players[0] = rolePlayer(true, 71, 201, 2, 14452)
	state.Players[5] = rolePlayer(false, 8, 10, 1, 2637)
	pos := assignPositions(state, map[int]string{0: "mid", 5: "mid"}, 1260)
	for i, p := range pos {
		if p < 1 || p > 5 {
			t.Errorf("player %d: position %d outside 1..5", i, p)
		}
	}
	if pos[0] != 1 || pos[5] != 1 {
		t.Errorf("the two heroes: got %d/%d, want 1/1", pos[0], pos[5])
	}
}

// v4.6.0: stun combos. A clean chain (second disable lands as the first
// ends) and a simultaneous overlap must BOTH count as combos but differ in
// stunOverlapWastedSec — that difference is the whole point of the metric.
func TestDetectStunCombos(t *testing.T) {
	mkState := func() *ParserState {
		s := &ParserState{}
		for i := 0; i < 10; i++ {
			s.Players[i] = &PlayerState{IsRadiant: i < 5}
		}
		return s
	}

	t.Run("clean chain vs overlap are distinguished", func(t *testing.T) {
		s := mkState()
		// Clean chain on target 5: A(0) 100.0+1.2s, B(1) at 101.2 (gap 0).
		// Overlapping duo on target 6: A(0) 200.0+1.6s, B(1) at 200.2+1.7s.
		s.StunApps = []stunApp{
			{T: 100.0, Attacker: 0, Target: 5, Dur: 1.2, Ability: "sven_storm_bolt", AttackerShort: "sven", TargetShort: "medusa"},
			{T: 101.2, Attacker: 1, Target: 5, Dur: 1.0, Ability: "lion_impale", AttackerShort: "lion", TargetShort: "medusa"},
			{T: 200.0, Attacker: 0, Target: 6, Dur: 1.6, Ability: "sven_storm_bolt", AttackerShort: "sven", TargetShort: "lina"},
			{T: 200.2, Attacker: 1, Target: 6, Dur: 1.7, Ability: "lion_impale", AttackerShort: "lion", TargetShort: "lina"},
		}
		counts, wasted, events := detectStunCombos(s)
		if counts[0] != 2 || counts[1] != 2 {
			t.Fatalf("combo counts: got %d/%d, want 2/2", counts[0], counts[1])
		}
		// Clean chain wastes 0; the overlap burns 201.6-200.2 = 1.4s.
		if wasted[0] != 1.4 || wasted[1] != 1.4 {
			t.Errorf("wasted: got %.2f/%.2f, want 1.40/1.40", wasted[0], wasted[1])
		}
		if len(events[0]) != 2 {
			t.Fatalf("events[0]: got %d, want 2", len(events[0]))
		}
		ev := events[0][0]
		if ev.Time != 100.0 || ev.TargetHero != "medusa" {
			t.Errorf("first combo event: got %+v", ev)
		}
		if len(ev.Abilities) != 2 || ev.Abilities[0] != "sven_storm_bolt" || ev.Abilities[1] != "lion_impale" {
			t.Errorf("abilities: got %v", ev.Abilities)
		}
		if len(ev.Partners) != 1 || ev.Partners[0] != "lion" {
			t.Errorf("partners for sven: got %v", ev.Partners)
		}
	})

	t.Run("same ally re-stun is not a combo", func(t *testing.T) {
		s := mkState()
		// Slardar crush → bash: one attacker, chained control, no combo.
		s.StunApps = []stunApp{
			{T: 100.0, Attacker: 0, Target: 5, Dur: 0.8, Ability: "slardar_slithereen_crush", AttackerShort: "slardar", TargetShort: "medusa"},
			{T: 100.7, Attacker: 0, Target: 5, Dur: 1.0, Ability: "slardar_bash", AttackerShort: "slardar", TargetShort: "medusa"},
		}
		counts, wasted, events := detectStunCombos(s)
		if counts[0] != 0 || wasted[0] != 0 || len(events[0]) != 0 {
			t.Errorf("same-ally chain must not count: counts=%d wasted=%.2f events=%d",
				counts[0], wasted[0], len(events[0]))
		}
	})

	t.Run("gap over grace breaks the chain", func(t *testing.T) {
		s := mkState()
		// A ends at 101.2; B lands at 101.8 — 0.6s of free target, no chain.
		s.StunApps = []stunApp{
			{T: 100.0, Attacker: 0, Target: 5, Dur: 1.2, Ability: "sven_storm_bolt", AttackerShort: "sven", TargetShort: "medusa"},
			{T: 101.8, Attacker: 1, Target: 5, Dur: 1.0, Ability: "lion_impale", AttackerShort: "lion", TargetShort: "medusa"},
		}
		counts, _, _ := detectStunCombos(s)
		if counts[0] != 0 || counts[1] != 0 {
			t.Errorf("broken chain must not count: got %d/%d", counts[0], counts[1])
		}
	})
}

// v4.6.0: pulls. The dire support walks the wave into a camp (creep<->neutral
// deaths + neutral deletions at the camp) — attributed to the nearest hero
// over the pre-cluster window. A stack has no creep<->neutral deaths at all
// and must yield zero pulls even with the hero standing at the camp.
func TestDetectPulls(t *testing.T) {
	mkState := func() *ParserState {
		s := &ParserState{}
		for i := 0; i < 10; i++ {
			s.Players[i] = &PlayerState{IsRadiant: i < 5}
		}
		s.CampSpawners = [][2]float64{{164, 98}, {136, 148}}
		return s
	}
	campSamples := func(from, to float64, x, y float64) []posSample {
		var out []posSample
		for tt := from; tt <= to; tt++ {
			out = append(out, posSample{T: tt, X: x, Y: y})
		}
		return out
	}

	t.Run("support pull attributed, carry in lane is not", func(t *testing.T) {
		s := mkState()
		s.PullDeaths = []pullDeathRec{
			{T: 265, Radiant: false},                  // neutral died to dire creeps
			{T: 270, Radiant: false, CreepDied: true}, // dire creep died to neutrals
			{T: 273, Radiant: false},
		}
		s.NeutDeletions = []neutDeletion{{T: 269, X: 164, Y: 97}, {T: 274, X: 165, Y: 98}}
		s.PosHistory[5] = campSamples(250, 270, 163, 97)  // support at the camp
		s.PosHistory[6] = campSamples(250, 270, 176, 88)  // carry in lane, ~16 cells off
		pulls := detectPulls(s)
		if len(pulls[5]) != 1 {
			t.Fatalf("support pulls: got %d, want 1 (%+v)", len(pulls[5]), pulls[5])
		}
		ev := pulls[5][0]
		if ev.Time != 265 || ev.CampX != 164 || ev.CampY != 98 || ev.CreepsDied != 1 {
			t.Errorf("pull event: got %+v, want t=265 camp=(164,98) creepsDied=1", ev)
		}
		if len(pulls[6]) != 0 {
			t.Errorf("carry must not get the pull: %+v", pulls[6])
		}
	})

	t.Run("stack is not a pull", func(t *testing.T) {
		s := mkState()
		// Hero farms/stacks the camp: neutral deletions happen, hero is right
		// there — but no lane creep ever fought a neutral.
		s.NeutDeletions = []neutDeletion{{T: 269, X: 164, Y: 97}}
		s.PosHistory[5] = campSamples(250, 270, 163, 97)
		pulls := detectPulls(s)
		for i := 0; i < 10; i++ {
			if len(pulls[i]) != 0 {
				t.Fatalf("stack produced a pull for player %d: %+v", i, pulls[i])
			}
		}
	})

	t.Run("wave meeting neutrals without a puller is skipped", func(t *testing.T) {
		s := mkState()
		s.PullDeaths = []pullDeathRec{{T: 265, Radiant: false, CreepDied: true}}
		s.NeutDeletions = []neutDeletion{{T: 267, X: 164, Y: 97}}
		// Everyone far away (>20 cells from the camp).
		s.PosHistory[5] = campSamples(250, 270, 120, 140)
		pulls := detectPulls(s)
		for i := 0; i < 10; i++ {
			if len(pulls[i]) != 0 {
				t.Fatalf("unattended wave counted as pull for player %d", i)
			}
		}
	})
}

// v4.6.0 pull v2: attribution follows the FIRST poke into the neutrals —
// the support who aggroed the camp gets the pull even when the carry
// farms the pulled creeps standing closer at fight time (live case: Mirana
// vs SF, bot lane 8922693443).
func TestDetectPullsFirstPoke(t *testing.T) {
	mkState := func() *ParserState {
		s := &ParserState{CampWaveRuns: make(map[int]*campRuns)}
		for i := 0; i < 10; i++ {
			s.Players[i] = &PlayerState{IsRadiant: i < 5}
		}
		s.CampSpawners = [][2]float64{{158, 88}}
		return s
	}

	t.Run("earliest poke wins over nearest body", func(t *testing.T) {
		s := mkState()
		// Radiant wave parked in the camp 155-170s.
		s.CampWaveRuns[0] = &campRuns{Rad: []waveRun{{T0: 155, T1: 170}}}
		s.NeutDeletions = []neutDeletion{{T: 168, X: 158, Y: 87}}
		// Support (4) poked at 148, carry (0) farmed the camp from 158.
		s.HeroNeutHits = []neutHit{
			{T: 148, Player: 4, X: 160, Y: 84, Species: "kobold_tunneler"},
			{T: 158, Player: 0, X: 158, Y: 86, Species: "kobold_tunneler"},
		}
		s.PullDeaths = []pullDeathRec{{T: 162, Radiant: true}}
		pulls := detectPulls(s)
		if len(pulls[4]) != 1 || len(pulls[0]) != 0 {
			t.Fatalf("first poker must win: support=%v carry=%v", pulls[4], pulls[0])
		}
		if pulls[4][0].Time != 148 || pulls[4][0].OntoEnemyWave {
			t.Errorf("event: %+v, want time=148 ontoEnemyWave=false", pulls[4][0])
		}
	})

	t.Run("pull without any creep deaths is still seen", func(t *testing.T) {
		s := mkState()
		// Small camp melted by wave+hero: zero creep<->neutral deaths, only
		// wave presence + a deletion at the camp (live case: Mirana 4:30).
		s.CampWaveRuns[0] = &campRuns{Rad: []waveRun{{T0: 272, T1: 284}}}
		s.NeutDeletions = []neutDeletion{{T: 280, X: 158, Y: 88}}
		s.HeroNeutHits = []neutHit{{T: 268, Player: 4, X: 159, Y: 85, Species: "gnoll_assassin"}}
		pulls := detectPulls(s)
		if len(pulls[4]) != 1 {
			t.Fatalf("deathless pull missed: %+v", pulls)
		}
		if pulls[4][0].CreepsDied != 0 {
			t.Errorf("creepsDied: got %d, want 0", pulls[4][0].CreepsDied)
		}
	})

	t.Run("stack-pull onto the enemy wave flags direction", func(t *testing.T) {
		s := mkState()
		// RADIANT wave engaged, but the poker is DIRE (Io 4:23 case).
		s.CampWaveRuns[0] = &campRuns{Rad: []waveRun{{T0: 265, T1: 280}}}
		s.NeutDeletions = []neutDeletion{{T: 275, X: 158, Y: 88}}
		s.HeroNeutHits = []neutHit{{T: 263, Player: 7, X: 156, Y: 90, Species: "centaur_khan"}}
		s.PullDeaths = []pullDeathRec{{T: 270, Radiant: true, CreepDied: true}}
		pulls := detectPulls(s)
		if len(pulls[7]) != 1 {
			t.Fatalf("offensive pull missed: %+v", pulls)
		}
		ev := pulls[7][0]
		if !ev.OntoEnemyWave || ev.CreepsDied != 1 {
			t.Errorf("event: %+v, want ontoEnemyWave=true creepsDied=1", ev)
		}
	})

	// Live case 9006039853: Snapfire pulls the top camp at 558.7 (Dire wave
	// there 562-582.2), the camp is cleared by 577.6 and respawns at 10:00;
	// Spirit Breaker pokes the fresh camp at 600.7 onto the passing Dire
	// wave (Dire run 591.7-617.4, Radiant run 605.8-637.8 — two episodes
	// with the SAME poke time) and two Dire creeps die at 607-608. The
	// result used to flip between runs: the tie came out of the
	// CampWaveRuns map in random order, and the 591.7 episode, if merged
	// first, swallowed SB's pull into Snapfire's.
	t.Run("same-poke tie is deterministic and a later poke is a new pull", func(t *testing.T) {
		s := mkState()
		s.CampSpawners = [][2]float64{{96, 164}}
		for k := 0; k < 24; k++ {
			s.CampSpawners = append(s.CampSpawners, [2]float64{20 + 20*float64(k%6), 20 + 20*float64(k/6)})
		}
		s.CampWaveRuns[0] = &campRuns{
			Rad:  []waveRun{{T0: 605.8, T1: 637.8}},
			Dire: []waveRun{{T0: 562, T1: 582.2}, {T0: 591.7, T1: 617.4}},
		}
		s.HeroNeutHits = []neutHit{
			{T: 558.7, Player: 9, X: 94, Y: 168, Species: "harpy_scout"},
			{T: 600.7, Player: 3, X: 100, Y: 164, Species: "gnoll_assassin"},
		}
		s.NeutDeletions = []neutDeletion{
			{T: 575, X: 96, Y: 164}, {T: 576.3, X: 96, Y: 164}, {T: 577.6, X: 96, Y: 164},
			{T: 607.6, X: 96, Y: 166},
		}
		s.PullDeaths = []pullDeathRec{
			{T: 607.2, Radiant: false, CreepDied: true},
			{T: 608.5, Radiant: false, CreepDied: true},
		}
		// Decoy pulls at 24 far-away camps: enough episodes (>12) that the
		// sort leaves insertion-sort territory, and enough map keys that the
		// iteration order varies between calls.
		for ci := 1; ci < len(s.CampSpawners); ci++ {
			t0 := 100 + 20*float64(ci)
			cx, cy := s.CampSpawners[ci][0], s.CampSpawners[ci][1]
			s.CampWaveRuns[ci] = &campRuns{Rad: []waveRun{{T0: t0, T1: t0 + 15}}}
			s.HeroNeutHits = append(s.HeroNeutHits, neutHit{T: t0 - 2, Player: 4, X: cx, Y: cy, Species: "kobold"})
			s.NeutDeletions = append(s.NeutDeletions, neutDeletion{T: t0 + 10, X: cx, Y: cy})
		}

		first := detectPulls(s)
		for run := 0; run < 200; run++ {
			if got := detectPulls(s); !reflect.DeepEqual(got, first) {
				t.Fatalf("run %d differs:\n got %+v\nwant %+v", run, got, first)
			}
		}
		if len(first[3]) != 1 {
			t.Fatalf("Spirit Breaker 600.7 pull: got %+v, want one", first[3])
		}
		if ev := first[3][0]; ev.Time != 600.7 || ev.CreepsDied != 2 || !ev.OntoEnemyWave {
			t.Errorf("SB pull: %+v, want t=600.7 creepsDied=2 ontoEnemyWave", ev)
		}
		if len(first[9]) != 1 || first[9][0].Time != 558.7 || first[9][0].CreepsDied != 0 {
			t.Errorf("Snapfire pull: %+v, want one at 558.7 with creepsDied=0", first[9])
		}
		if len(first[4]) != len(s.CampSpawners)-1 {
			t.Errorf("decoy pulls: got %d, want %d", len(first[4]), len(s.CampSpawners)-1)
		}
	})

	// Live case 9016805053: Doom (Radiant) pokes at 498.2 while the Dire wave
	// walks past the camp (489.9-500.8, no losses); his own wave then parks
	// (505.2-528.8) and loses a creep at 511.1. Both runs share the poke —
	// the merged pull is a normal pull that cost 1 creep, not "onto enemy".
	t.Run("merged pull direction follows the wave that lost creeps", func(t *testing.T) {
		s := mkState()
		s.CampSpawners = [][2]float64{{90, 158}}
		s.CampWaveRuns[0] = &campRuns{
			Rad:  []waveRun{{T0: 505.2, T1: 528.8}},
			Dire: []waveRun{{T0: 489.9, T1: 500.8}},
		}
		s.HeroNeutHits = []neutHit{{T: 498.2, Player: 0, X: 90, Y: 160, Species: "satyr_trickster"}}
		s.NeutDeletions = []neutDeletion{{T: 515, X: 90, Y: 158}}
		s.PullDeaths = []pullDeathRec{{T: 511.1, Radiant: true, CreepDied: true}}
		pulls := detectPulls(s)
		if len(pulls[0]) != 1 {
			t.Fatalf("Doom pulls: got %+v, want one", pulls[0])
		}
		if ev := pulls[0][0]; ev.Time != 498.2 || ev.CreepsDied != 1 || ev.OntoEnemyWave {
			t.Errorf("Doom pull: %+v, want t=498.2 creepsDied=1 ontoEnemyWave=false", ev)
		}
	})

	t.Run("idle wave near an empty camp is not a pull", func(t *testing.T) {
		s := mkState()
		// Wave parked near the camp but no neutral evidence at all.
		s.CampWaveRuns[0] = &campRuns{Rad: []waveRun{{T0: 300, T1: 330}}}
		s.HeroNeutHits = []neutHit{{T: 298, Player: 4, X: 159, Y: 85, Species: "gnoll_assassin"}}
		pulls := detectPulls(s)
		for i := 0; i < 10; i++ {
			if len(pulls[i]) != 0 {
				t.Fatalf("empty-camp idle counted as pull: %+v", pulls[i])
			}
		}
	})
}

// v4.6.0: stack events from the authoritative m_iCampsStacked counter —
// located at the camp the stacker was running out of, tiered empirically.
func TestDetectStacks(t *testing.T) {
	s := &ParserState{}
	for i := 0; i < 10; i++ {
		s.Players[i] = &PlayerState{IsRadiant: i < 5}
	}
	s.CampSpawners = [][2]float64{{90, 158}, {158, 88}}
	// Stacker at the big camp during x:53-x:00, credit fires at 120.2.
	for tt := 110.0; tt <= 121; tt++ {
		s.PosHistory[8] = append(s.PosHistory[8], posSample{T: tt, X: 92, Y: 156})
	}
	s.StackIncrs = []stackIncr{{T: 120.2, Player: 8}}
	// Tier votes: ursa warrior (large leader) poked at that camp.
	s.HeroNeutHits = []neutHit{{T: 115, Player: 8, X: 91, Y: 157, Species: "polar_furbolg_ursa_warrior"}}
	events := detectStacks(s, campTiers(s))
	if len(events[8]) != 1 {
		t.Fatalf("stack events: %+v", events)
	}
	ev := events[8][0]
	if ev.CampX != 90 || ev.CampY != 158 || ev.CampTier != "large" {
		t.Errorf("event: %+v, want camp (90,158) tier large", ev)
	}
	// Increment with nobody near any camp → count-only, no event.
	s2 := &ParserState{CampSpawners: [][2]float64{{90, 158}}}
	for i := 0; i < 10; i++ {
		s2.Players[i] = &PlayerState{}
	}
	s2.StackIncrs = []stackIncr{{T: 240, Player: 3}}
	ev2 := detectStacks(s2, campTiers(s2))
	if len(ev2[3]) != 0 {
		t.Errorf("unlocated increment must not produce an event: %+v", ev2[3])
	}
}

// v4.6.0: camp-block war. A sentry in the spawn box blocks from placement
// to ward death; a hero in an EMPTY un-warded box at a minute tick is a
// body block; an occupied camp can't be blocked.
func TestDetectCampBlocks(t *testing.T) {
	mk := func() *ParserState {
		s := &ParserState{}
		for i := 0; i < 10; i++ {
			s.Players[i] = &PlayerState{IsRadiant: i < 5}
		}
		s.CampSpawners = [][2]float64{{96, 164}}
		s.CampSeenTimes = make([][]float64, 1)
		s.CampDelTimes = make([][]float64, 1)
		return s
	}

	t.Run("sentry in box blocks until dewarded", func(t *testing.T) {
		s := mk()
		s.Players[9].Wards = []WardEvent{{
			Time: 18, Type: 1, PlayerID: 9, PositionX: 100, PositionY: 166, EndTime: 305,
		}}
		blocks := detectCampBlocks(s)
		if len(blocks) != 1 {
			t.Fatalf("blocks: %+v", blocks)
		}
		b := blocks[0]
		if b.Method != "ward" || b.WardType != "sentry" || b.Player != 9 || b.From != 18 || b.To != 305 {
			t.Errorf("block: %+v", b)
		}
	})

	t.Run("ward far from any camp does not block", func(t *testing.T) {
		s := mk()
		s.Players[2].Wards = []WardEvent{{Time: 30, Type: 0, PositionX: 130, PositionY: 130}}
		if blocks := detectCampBlocks(s); len(blocks) != 0 {
			t.Fatalf("river ward counted as block: %+v", blocks)
		}
	})

	t.Run("body block only on an empty camp", func(t *testing.T) {
		s := mk()
		// Camp occupied through minute 1 (seen at 40, never deleted) —
		// hero standing there at 1:00 is stacking/farming, not blocking.
		s.CampSeenTimes[0] = []float64{40}
		for tt := 55.0; tt <= 125; tt++ {
			s.PosHistory[3] = append(s.PosHistory[3], posSample{T: tt, X: 96, Y: 163})
		}
		blocks := detectCampBlocks(s)
		if len(blocks) != 0 {
			t.Fatalf("occupied camp body-blocked: %+v", blocks)
		}
		// Camp emptied at 70 → the 2:00 spawn is body-blocked.
		s.CampDelTimes[0] = []float64{70}
		blocks = detectCampBlocks(s)
		if len(blocks) != 1 || blocks[0].Method != "body" || blocks[0].Player != 3 || blocks[0].From != 120 {
			t.Fatalf("body block missing: %+v", blocks)
		}
	})
}

// v4.7.3: combat-log entries made by a player's illusions carry the hero's
// name. Match 9014833909: Bane's two scepter illusions repeated each Fiend's
// Grip (24 casts logged, 10 pressed). While the real hero is alive (lifeState
// 0) they are echoes; a dead Vengeful Spirit's scepter illusion (lifeState
// 1/2) is still the player's hands.
func TestIllusionEcho(t *testing.T) {
	yes, no := true, false
	s := &ParserState{}
	s.LifePrev[3] = 2 // dead
	s.LifePrev[4] = 1 // dying
	cases := []struct {
		name     string
		illusion *bool
		player   int
		want     bool
	}{
		{"illusion of a living hero", &yes, 0, true},
		{"the hero itself", &no, 0, false},
		{"flag absent", nil, 0, false},
		{"illusion of a dead hero", &yes, 3, false},
		{"illusion of a dying hero", &yes, 4, false},
	}
	for _, c := range cases {
		m := &dota.CMsgDOTACombatLogEntry{IsAttackerIllusion: c.illusion}
		if got := s.illusionEcho(m, c.player); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// v4.7.4: final GPM is total earned gold over the minutes since the horn, as
// Valve's gold_per_min. Match 9023007039, slot 0 (21.84 min): 11977 earned at
// the game's end → 548, OpenDota says 548; the old net-worth proxy (12140) said
// 555. A replay without the team-data field keeps that proxy.
func TestFinalGPM(t *testing.T) {
	if got := finalGPM(11977, 12140, 1310.37); got != 548 {
		t.Errorf("total earned gold: got %d, want 548", got)
	}
	if got := finalGPM(0, 12140, 1310.37); got != 555 {
		t.Errorf("net-worth fallback: got %d, want 555", got)
	}
}

// v4.12.0: camp bans. Camps 0 and 1 are jungle (ancient, medium), camp 2 a river frog camp; at 20:00 each has its next
// creeps waiting at the spawner. Camp 0 does not wake: no creep of its own in the box, Nature's Prophet's treant
// (player 5) on the spawner → his ban. Camp 1 woke → no ban. At 21:00 camp 0 has its own creep 1 cell from the spawner
// (full) → no ban; camp 1 does not wake with a ward (player 8) 1 cell away and a hero 3 cells away → the ward's ban;
// at 22:00 camp 1 does not wake and nobody stands within reach → kept with Player -1. The frog camp never counts.
func TestDetectSpawnBlocks(t *testing.T) {
	s := &ParserState{CampSpawners: [][2]float64{{88, 126}, {154, 116}, {120, 166}}}
	for ci, sp := range []string{"prowler_shaman", "alpha_wolf", "froglet"} {
		s.SpawnLives = append(s.SpawnLives, spawnLife{camp: ci, species: sp, seen: 10})
	}
	s.SpawnWakes = [][]float64{nil, {1201}, {1201, 1262, 1321}}
	waiting := func(ci int) spawnUnit { return spawnUnit{player: ci, by: "waiting", x: s.CampSpawners[ci][0], y: s.CampSpawners[ci][1]} }
	s.SpawnSnaps = []spawnSnap{
		{t: 1200, units: []spawnUnit{{player: 5, by: "summon", x: 88, y: 126}}, neutrals: []spawnUnit{waiting(0), waiting(1), waiting(2), {player: 0, by: "active", x: 80, y: 126}}},
		{t: 1260, units: []spawnUnit{{player: 2, by: "hero", x: 157, y: 116}}, neutrals: []spawnUnit{waiting(0), waiting(1), waiting(2), {player: 0, by: "active", x: 89, y: 126}}},
		{t: 1320, units: []spawnUnit{{player: 2, by: "hero", x: 170, y: 116}}, neutrals: []spawnUnit{waiting(1), waiting(2)}},
	}
	s.Players[8] = &PlayerState{Wards: []WardEvent{{Time: 1230, Type: 0, PositionX: 155, PositionY: 116, EndTime: 1290}}}
	got := detectSpawnBlocks(s, nil)
	want := []SpawnBlock{
		{Time: 1200, CampX: 88, CampY: 126, CampTier: "ancient", Player: 5, By: "summon", Dist: 0},
		{Time: 1260, CampX: 154, CampY: 116, CampTier: "medium", Player: 8, By: "ward", Dist: 1},
		{Time: 1320, CampX: 154, CampY: 116, CampTier: "medium", Player: -1},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d bans %+v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ban %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

// v4.16.1: a tie on distance does not depend on the order the units come in (the entity map's, random). 9014199146
// flipped between runs of one binary: at 1:00 Shadow Demon (4) and Dazzle (7) both 4.5 cells from a small camp's
// spawner, at 41:00 Grimstroke (8) and a Naga Siren illusion (9) both 2.8 cells. A tie on cells goes to the unit
// nearer by its exact position, whatever its kind or slot; a tie on that too to the lower entity index.
func TestDetectSpawnBlocksTie(t *testing.T) {
	for _, rev := range []bool{false, true} {
		s := &ParserState{CampSpawners: [][2]float64{{88, 126}}, CampSpawnerFine: [][2]float64{{88.5, 126.5}}}
		s.SpawnLives = []spawnLife{{camp: 0, species: "prowler_shaman", seen: 10}}
		waiting := spawnUnit{player: 0, by: "waiting", x: 88, y: 126}
		ties := [][]spawnUnit{
			{{player: 7, by: "hero", x: 92, y: 128, fx: 92.2, fy: 128.1, ent: 300}, {player: 4, by: "hero", x: 84, y: 124, fx: 85.9, fy: 125, ent: 450}},
			{{player: 8, by: "hero", x: 88, y: 128, fx: 88.6, fy: 129.9, ent: 100}, {player: 3, by: "illusion", x: 90, y: 126, fx: 90.1, fy: 126.6, ent: 500}},
			{{player: 2, by: "hero", x: 86, y: 126, fx: 86.5, fy: 126.5, ent: 700}, {player: 6, by: "hero", x: 90, y: 126, fx: 90.5, fy: 126.5, ent: 200}},
		}
		for k, units := range ties {
			if rev {
				units = []spawnUnit{units[1], units[0]}
			}
			s.SpawnSnaps = append(s.SpawnSnaps, spawnSnap{t: float64(1200 + 60*k), units: units, neutrals: []spawnUnit{waiting}})
		}
		got := detectSpawnBlocks(s, nil)
		want := []SpawnBlock{
			{Time: 1200, CampX: 88, CampY: 126, CampTier: "ancient", Player: 4, By: "hero", Dist: 4.5},
			{Time: 1260, CampX: 88, CampY: 126, CampTier: "ancient", Player: 3, By: "illusion", Dist: 2},
			{Time: 1320, CampX: 88, CampY: 126, CampTier: "ancient", Player: 6, By: "hero", Dist: 2},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("reversed %v: got %+v, want %+v", rev, got, want)
		}
	}
}

// v4.11.0: a Tormentor kill from Valve's CHAT_MESSAGE_MINIBOSS_KILL. Match 9013821098: value 3, playerid_1 5 at
// 20:58 — OpenDota's objectives say team 3, slot 5, 1259 s.
func TestTormentorKill(t *testing.T) {
	if got := tormentorKill(1258.2, 3, 5); got != (TormentorEvent{Time: 1258.2, Team: "dire", Killer: 5}) {
		t.Errorf("dire kill: got %+v", got)
	}
	if got := tormentorKill(1500, 2, 0); got != (TormentorEvent{Time: 1500, Team: "radiant", Killer: 0}) {
		t.Errorf("slot 0 is a real killer: got %+v", got)
	}
	if got := tormentorKill(1500, 2, -1); got.Killer != -1 || got.Team != "radiant" {
		t.Errorf("no hero behind the last hit: got %+v", got)
	}
	if got := tormentorKill(1500, 0, 12); got.Team != "" || got.Killer != -1 {
		t.Errorf("neither team, no player: got %+v", got)
	}
}

// v4.6.0: measured dead time replaces guessing — a span is matched to its
// death event, aegis-style instant revives keep their true short span, and
// spans without a death event (illusion noise) still count in the total.
func TestApplyDeadSpans(t *testing.T) {
	events := []DeathEvent{{Time: 1000, TimeDead: 100}, {Time: 1009, TimeDead: 100}}
	spans := []deadSpan{
		{T0: 1000.5, T1: 1005.5}, // aegis death: 5s real, table said 100
		{T0: 1009.4, T1: 1062.4}, // real death: 53s
	}
	total := applyDeadSpans(spans, events)
	if events[0].DeadDurationSec != 5 || events[1].DeadDurationSec != 53 {
		t.Errorf("per-death spans: %+v", events)
	}
	if total != 58 {
		t.Errorf("total: got %v, want 58", total)
	}
	// Span with no event still counts toward the total.
	total2 := applyDeadSpans([]deadSpan{{T0: 50, T1: 60}}, nil)
	if total2 != 10 {
		t.Errorf("unmatched span total: got %v, want 10", total2)
	}
}

// v4.6.0: highground episodes. Two zone touches within 10s merge into one
// episode; a death inside truncates it (corpse freezes in zone until the
// respawn jump); outcome covers [entry, exit+10].
func TestDetectHgEntries(t *testing.T) {
	mkState := func() *ParserState {
		s := &ParserState{}
		for i := 0; i < 10; i++ {
			s.Players[i] = &PlayerState{IsRadiant: i < 5}
		}
		return s
	}
	// Default zones: radiant base edge x+y<=178. In-zone (100,76)=176;
	// out-of-zone lane point (110,80)=190. Player 5 is Dire → enemy base is
	// the Radiant plateau.
	inX, inY := 100.0, 76.0
	outX, outY := 110.0, 80.0

	t.Run("two touches within 8s merge into one episode", func(t *testing.T) {
		s := mkState()
		s.PosHistory[5] = []posSample{
			{T: 1000, X: outX, Y: outY},
			{T: 1001, X: inX, Y: inY},
			{T: 1004, X: inX, Y: inY},
			{T: 1005, X: outX, Y: outY}, // brief backstep
			{T: 1012, X: inX, Y: inY},   // re-entry 8s after last in-zone sample
			{T: 1015, X: inX, Y: inY},
			{T: 1016, X: outX, Y: outY},
		}
		entries := detectHgEntries(s)
		if len(entries[5]) != 1 {
			t.Fatalf("episodes: got %d, want 1 merged (%+v)", len(entries[5]), entries[5])
		}
		e := entries[5][0]
		if e.Time != 1001 || e.DurationSec != 14 {
			t.Errorf("merged episode: got t=%v dur=%v, want t=1001 dur=14", e.Time, e.DurationSec)
		}
		if e.Died {
			t.Error("no death happened")
		}
	})

	t.Run("death truncates the episode and flags died", func(t *testing.T) {
		s := mkState()
		s.PosHistory[5] = []posSample{
			{T: 2000, X: outX, Y: outY},
			{T: 2001, X: inX, Y: inY},
			// corpse frozen in zone until the respawn jump at 2040
			{T: 2010, X: inX, Y: inY},
			{T: 2040, X: outX, Y: outY},
		}
		s.Players[5].DeathEvents = []DeathEvent{{Time: 2005}}
		entries := detectHgEntries(s)
		if len(entries[5]) != 1 {
			t.Fatalf("episodes: got %d, want 1", len(entries[5]))
		}
		e := entries[5][0]
		if !e.Died || e.DurationSec != 4 {
			t.Errorf("truncated episode: got died=%v dur=%v, want died=true dur=4", e.Died, e.DurationSec)
		}
	})

	t.Run("kills, building damage and allies land in the outcome window", func(t *testing.T) {
		s := mkState()
		s.PosHistory[5] = []posSample{
			{T: 3000, X: outX, Y: outY},
			{T: 3001, X: inX, Y: inY},
			{T: 3010, X: inX, Y: inY},
			{T: 3011, X: outX, Y: outY},
		}
		s.Players[5].KillEvents = []KillEvent{{Time: 3003}, {Time: 3019}, {Time: 3025}} // 3025 is past exit+10
		s.Players[5].BuildingDamageTimes = []bdEvent{{T: 3004, Dmg: 350}, {T: 3030, Dmg: 999}}
		s.PosHistory[6] = []posSample{{T: 3000, X: inX + 5, Y: inY}}   // ally on the plateau
		s.PosHistory[7] = []posSample{{T: 3000, X: 150, Y: 150}}      // ally far away
		s.PosHistory[0] = []posSample{{T: 3000, X: inX, Y: inY}}      // enemy — never listed
		entries := detectHgEntries(s)
		if len(entries[5]) != 1 {
			t.Fatalf("episodes: got %d, want 1", len(entries[5]))
		}
		e := entries[5][0]
		if e.Kills != 2 {
			t.Errorf("kills: got %d, want 2", e.Kills)
		}
		if e.BuildingDamage != 350 {
			t.Errorf("buildingDamage: got %d, want 350", e.BuildingDamage)
		}
		if len(e.AlliesNearby) != 1 || e.AlliesNearby[0] != 6 {
			t.Errorf("alliesNearby: got %v, want [6]", e.AlliesNearby)
		}
	})
}

// v4.6.0: plateau zone geometry — the measured tier-3 cells must be inside
// their base zone, ramp-bottom lane points outside, and tower-derived
// thresholds must match the fallback constants on the reference map.
func TestHgZones(t *testing.T) {
	zones := deriveHgZones(map[string][2]float64{
		"dota_goodguys_tower3_bot": {96, 80},
		"dota_goodguys_tower3_mid": {90, 94},
		"dota_goodguys_tower3_top": {76, 100},
		"dota_badguys_tower3_bot":  {176, 150},
		"dota_badguys_tower3_mid":  {160, 156},
		"dota_badguys_tower3_top":  {154, 172},
	})
	if zones != (hgZones{radEdge: 178, radMid: 186, direEdge: 324, direMid: 314}) {
		t.Fatalf("derived zones differ from reference: %+v", zones)
	}
	cases := []struct {
		x, y    float64
		radBase bool
		want    bool
		name    string
	}{
		{96, 80, true, true, "radiant t3 bot on plateau"},
		{90, 94, true, true, "radiant t3 mid on the nose"},
		{80, 86, true, true, "radiant fort"},
		{102, 80, true, false, "bot lane below the ramp"},
		{96, 96, true, false, "mid ramp bottom"},
		{176, 150, false, true, "dire t3 bot on plateau"},
		{160, 156, false, true, "dire t3 mid on the nose"},
		{170, 166, false, true, "dire fort"},
		{140, 174, false, false, "top lane before dire ramp"},
		{140, 140, false, false, "river"},
	}
	for _, c := range cases {
		if got := zones.inBase(c.x, c.y, c.radBase); got != c.want {
			t.Errorf("%s (%v,%v): inBase=%v, want %v", c.name, c.x, c.y, got, c.want)
		}
	}
	// No towers at all → fallback constants keep the detector alive.
	if deriveHgZones(map[string][2]float64{}) != (hgZones{radEdge: 178, radMid: 186, direEdge: 324, direMid: 314}) {
		t.Error("fallback thresholds broken")
	}
}

// Dead lanes (parser gaps, heavy smokes) must still yield a permutation —
// the farm split alone, crude but never a duplicate.
func TestAssignPositionsDeadLanesPermutation(t *testing.T) {
	state := &ParserState{}
	for i := 0; i < 10; i++ {
		state.Players[i] = &PlayerState{HeroID: i + 1, IsRadiant: i < 5, NetWorth: 1000 * (i + 1)}
	}
	lanes := map[int]string{}
	for i := 0; i < 10; i++ {
		lanes[i] = "unknown"
	}
	pos := assignPositions(state, lanes, 1800)
	for _, team := range [][]int{{0, 1, 2, 3, 4}, {5, 6, 7, 8, 9}} {
		seen := map[int]bool{}
		for _, idx := range team {
			seen[pos[idx]] = true
		}
		if len(seen) != 5 {
			t.Errorf("team %v: positions are not a permutation: %v", team, pos)
		}
	}
}

// detectLane: plurality vote of per-sample zones, not the coordinate mean.
// The mean erased a zoned offlaner's lane (match 8921261987): minutes 1-5 in
// the lane corridor, 6-10 pushed into jungle/roam — the average landed in the
// central jungle box while the vote says "lane".
func TestDetectLaneVoteBeatsMean(t *testing.T) {
	var pos []struct{ X, Y float64 }
	// 20% skip window eats the head — pad it with lane samples too.
	for i := 0; i < 150; i++ {
		pos = append(pos, struct{ X, Y float64 }{X: 176, Y: 96}) // dire off corridor (bottom)
	}
	for i := 0; i < 80; i++ {
		pos = append(pos, struct{ X, Y float64 }{X: 135, Y: 170}) // jungle box (off the mid diagonal)
	}
	for i := 0; i < 60; i++ {
		pos = append(pos, struct{ X, Y float64 }{X: 190, Y: 125}) // roam (outside boxes)
	}
	// Dire bottom = off lane. The mean of this mix drifts into "jungle" —
	// detectLane (roles) keeps saying so, and the REPORTING second opinion
	// restores the lane that was stood.
	if got := detectLane(pos, false); got != "jungle" {
		t.Errorf("roles map must keep the mean verdict: got %q, want \"jungle\"", got)
	}
	if got := detectErasedLane(pos, false); got != "off" {
		t.Errorf("zoned offlaner report lane: got %q, want \"off\"", got)
	}
}

func TestDetectLanePureJunglerStaysJungle(t *testing.T) {
	var pos []struct{ X, Y float64 }
	for i := 0; i < 200; i++ {
		pos = append(pos, struct{ X, Y float64 }{X: 135, Y: 170}) // off the mid diagonal
	}
	if got := detectLane(pos, true); got != "jungle" {
		t.Errorf("pure jungler: got %q, want \"jungle\"", got)
	}
	if got := detectErasedLane(pos, true); got != "" {
		t.Errorf("pure jungler must get NO restored lane, got %q", got)
	}
}

// v4.7.0: smoke routes. The spatial story of a smoke is assembled in
// detectSmokeEvents from PosHistory + MODIFIER_REMOVE events: activation
// centroid, per-participant path (thinned), per-participant buff end.
func TestDetectSmokeRoutes(t *testing.T) {
	mkState := func() *ParserState {
		s := &ParserState{}
		s.Players[0] = &PlayerState{IsRadiant: true}
		s.Players[1] = &PlayerState{IsRadiant: true}
		// Both walk from (100,150) towards (140,110), 1 sample/s, 580..650.
		for i := 0; i <= 70; i++ {
			tm := 580.0 + float64(i)
			s.PosHistory[0] = append(s.PosHistory[0], posSample{T: tm, X: 100 + float64(i), Y: 150 - float64(i)})
			s.PosHistory[1] = append(s.PosHistory[1], posSample{T: tm, X: 102 + float64(i), Y: 148 - float64(i)})
		}
		s.SmokeModifierAdds = []SmokeModifierAdd{
			{Time: 600, PlayerIdx: 0},
			{Time: 601.5, PlayerIdx: 1},
		}
		return s
	}

	t.Run("routes, ends and activation centroid", func(t *testing.T) {
		s := mkState()
		s.SmokeModifierRemoves = []SmokeModifierAdd{
			{Time: 630, PlayerIdx: 0},
			{Time: 640, PlayerIdx: 1},
		}
		evs := detectSmokeEvents(s)
		if len(evs) != 1 {
			t.Fatalf("events = %d, want 1", len(evs))
		}
		ev := evs[0]
		// Centroid at t=600: p0 at (120,130), p1 at (122,128) → (121,129).
		if ev.X != 121 || ev.Y != 129 {
			t.Errorf("activation = (%v,%v), want (121,129)", ev.X, ev.Y)
		}
		if ev.EndTime != 640 {
			t.Errorf("event endTime = %v, want 640 (last participant)", ev.EndTime)
		}
		if len(ev.Routes) != 2 {
			t.Fatalf("routes = %d, want 2", len(ev.Routes))
		}
		r0 := ev.Routes[0]
		if r0.Idx != 0 || r0.EndTime != 630 {
			t.Errorf("route0 idx=%d end=%v, want 0/630", r0.Idx, r0.EndTime)
		}
		// Position at buff end t=630 (i=50): (150,100).
		if r0.EndX != 150 || r0.EndY != 100 {
			t.Errorf("route0 end pos = (%v,%v), want (150,100)", r0.EndX, r0.EndY)
		}
		if len(r0.Path) == 0 {
			t.Fatal("route0 path empty")
		}
		first, last := r0.Path[0], r0.Path[len(r0.Path)-1]
		if first.T < 585 || last.T > 630 {
			t.Errorf("path spans [%v..%v], want within [585..630]", first.T, last.T)
		}
		for i := 1; i < len(r0.Path); i++ {
			if r0.Path[i].T-r0.Path[i-1].T < 1.8 {
				t.Fatalf("path not thinned: dt=%v at %d", r0.Path[i].T-r0.Path[i-1].T, i)
			}
		}
	})

	// v4.8.1: the smoke both teams press on their way out of the base, before the creeps. Its life is on the
	// negative side of the clock, where "EndTime > 0" used to mean "no end was found" — and where
	// PosHistory had no samples at all, so the event came out without an activation point.
	t.Run("a smoke pressed before the horn keeps its point, its route and its end", func(t *testing.T) {
		s := &ParserState{}
		s.Players[0] = &PlayerState{IsRadiant: true}
		s.Players[1] = &PlayerState{IsRadiant: true}
		for i := 0; i <= 90; i++ { // the pregame: out of the fountain, towards the lanes
			tm := -90.0 + float64(i)
			s.PosHistory[0] = append(s.PosHistory[0], posSample{T: tm, X: 70 + float64(i)/3, Y: 70 + float64(i)/3})
			s.PosHistory[1] = append(s.PosHistory[1], posSample{T: tm, X: 72 + float64(i)/3, Y: 68 + float64(i)/3})
		}
		s.SmokeModifierAdds = []SmokeModifierAdd{{Time: -73, PlayerIdx: 0}, {Time: -72.5, PlayerIdx: 1}}
		s.SmokeModifierRemoves = []SmokeModifierAdd{{Time: -40, PlayerIdx: 0}, {Time: -38, PlayerIdx: 1}}
		evs := detectSmokeEvents(s)
		if len(evs) != 1 {
			t.Fatalf("events = %d, want 1", len(evs))
		}
		ev := evs[0]
		if ev.GameTime != -73 {
			t.Errorf("gameTime = %v, want -73", ev.GameTime)
		}
		if ev.X == 0 || ev.Y == 0 {
			t.Errorf("activation = (%v,%v), want a real point, not the missing one that hid the smoke", ev.X, ev.Y)
		}
		if ev.EndTime != -38 {
			t.Errorf("event endTime = %v, want -38 (the last participant's, negative)", ev.EndTime)
		}
		r0 := ev.Routes[0]
		if r0.EndTime != -40 || r0.EndX == 0 {
			t.Errorf("route0 end = %v at (%v,%v), want -40 with a position", r0.EndTime, r0.EndX, r0.EndY)
		}
		if len(r0.Path) < 2 {
			t.Fatalf("route0 path has %d points, want a walked route", len(r0.Path))
		}
		if last := r0.Path[len(r0.Path)-1]; last.T > -40 {
			t.Errorf("path runs past the buff end: %v", last.T)
		}
	})

	t.Run("no REMOVE found: path capped, no endTime", func(t *testing.T) {
		s := mkState()
		evs := detectSmokeEvents(s)
		if len(evs) != 1 {
			t.Fatalf("events = %d, want 1", len(evs))
		}
		r0 := evs[0].Routes[0]
		if r0.EndTime != 0 || r0.EndX != 0 {
			t.Errorf("endTime/endX = %v/%v, want absent (0)", r0.EndTime, r0.EndX)
		}
		last := r0.Path[len(r0.Path)-1]
		if last.T > 650 {
			t.Errorf("uncapped path: last T = %v", last.T)
		}
	})
}

// v4.7.0: deward vs expiry. The ward entity outlives its combat-log death by
// the corpse decay (~6.3-8.0s measured), so a kill whose (deletion - death)
// lag falls in [5.0, 9.5]s stamps Killed=true and is consumed exactly once;
// anything outside the window is a natural expiry.
func TestFinalizeWardKilled(t *testing.T) {
	mk := func(pending []pendingDeward) *ParserState {
		s := &ParserState{ActiveWards: make(map[int32]*activeWard)}
		s.Players[3] = &PlayerState{Wards: []WardEvent{{Time: 100, Type: 0}, {Time: 200, Type: 0}}}
		s.ActiveWards[42] = &activeWard{playerIdx: 3, sliceIdx: 0, start: 100}
		s.ActiveWards[43] = &activeWard{playerIdx: 3, sliceIdx: 1, start: 200}
		s.PendingDewards = pending
		return s
	}

	t.Run("matched kill marks the ward and is consumed", func(t *testing.T) {
		s := mk([]pendingDeward{{t: 353, wardType: 0}}) // deletion lags by 7s
		finalizeWard(s, 42, 360)
		if !s.Players[3].Wards[0].Killed {
			t.Error("ward not marked killed")
		}
		finalizeWard(s, 43, 361) // second deletion: the pending record is spent
		if s.Players[3].Wards[1].Killed {
			t.Error("one combat-log kill claimed two wards")
		}
	})

	t.Run("type mismatch does not match", func(t *testing.T) {
		s := mk([]pendingDeward{{t: 353, wardType: 1}}) // sentry kill, observer ward
		finalizeWard(s, 42, 360)
		if s.Players[3].Wards[0].Killed {
			t.Error("sentry kill claimed an observer ward")
		}
	})

	t.Run("outside the corpse-lag window = natural expiry", func(t *testing.T) {
		for _, killT := range []float64{300, 347, 356} { // lags 60 / 13 / 4
			s := mk([]pendingDeward{{t: killT, wardType: 0}})
			finalizeWard(s, 42, 360)
			if s.Players[3].Wards[0].Killed {
				t.Errorf("a kill with lag %v claimed the ward", 360-killT)
			}
		}
	})
}

// Regression for v4.7.1: skillBuild held other heroes' abilities (match
// 8983627958: Terrorblade got nevermore_frenzy, rubick_spellsteal, ...;
// match 9008951145: SF and Pudge swapped level-ups). Level-ups used to be
// keyed by ability NAME and credited to the first player who had that name;
// now only an in-place level rise of an entity claimed by the owner's real
// hero counts. (Illusion hero entities are skipped before this point.)
func TestSkillBuildOwnership(t *testing.T) {
	names := func(s *ParserState, p int) []string {
		out := []string{}
		for _, su := range s.Players[p].SkillBuild {
			out = append(out, fmt.Sprintf("%s:%d", su.AbilityName, su.Level))
		}
		return out
	}

	t.Run("own ability levels up through either path, once", func(t *testing.T) {
		s := NewParserState(nil)
		s.observeHeroAbility(0, 100, "nevermore_shadowraze1", 0, false, 0)
		s.observeAbilityLevel(100, "nevermore_shadowraze1", 1, 10) // ability entity first
		s.observeHeroAbility(0, 100, "nevermore_shadowraze1", 1, false, 10)
		s.observeHeroAbility(0, 100, "nevermore_shadowraze1", 2, false, 60) // hero entity first
		s.observeAbilityLevel(100, "nevermore_shadowraze1", 2, 60)
		if got := names(s, 0); fmt.Sprint(got) != "[nevermore_shadowraze1:1 nevermore_shadowraze1:2]" {
			t.Errorf("got %v", got)
		}
	})

	t.Run("level-up goes to the entity's owner, not the first same-named player", func(t *testing.T) {
		s := NewParserState(nil)
		// Player 0 holds a copy of pudge_meathook (e.g. morphed) at level 1.
		s.observeHeroAbility(0, 300, "pudge_meathook", 1, false, 0)
		// Player 3 is Pudge.
		s.observeHeroAbility(3, 200, "pudge_meathook", 1, false, 0)
		s.observeAbilityLevel(200, "pudge_meathook", 2, 100)
		if got := names(s, 0); len(got) != 0 {
			t.Errorf("player 0 got Pudge's level-up: %v", got)
		}
		if got := names(s, 3); fmt.Sprint(got) != "[pudge_meathook:2]" {
			t.Errorf("player 3 got %v", got)
		}
	})

	t.Run("a new entity at a higher level is a baseline, not a skill point", func(t *testing.T) {
		s := NewParserState(nil)
		// Doom devours a creep with ability level 1, later another at level 3.
		s.observeHeroAbility(0, 400, "black_dragon_fireball", 1, false, 300)
		s.observeHeroAbility(0, 401, "black_dragon_fireball", 3, false, 900)
		if got := names(s, 0); len(got) != 0 {
			t.Errorf("devoured ability recorded as skill points: %v", got)
		}
	})

	t.Run("stolen spells never count, even when re-stolen at a higher level", func(t *testing.T) {
		s := NewParserState(nil)
		s.observeHeroAbility(0, 500, "lina_dragonslave", 2, true, 400)
		s.observeHeroAbility(0, 500, "lina_dragonslave", 4, true, 1200) // Rubick reuses the entity
		s.observeAbilityLevel(500, "lina_dragonslave", 4, 1200)
		if got := names(s, 0); len(got) != 0 {
			t.Errorf("stolen spell recorded: %v", got)
		}
	})

	t.Run("unclaimed ability entities (illusion copies) are ignored", func(t *testing.T) {
		s := NewParserState(nil)
		s.observeAbilityLevel(600, "earthspirit_rollingboulder", 2, 900)
		for p := 0; p < 10; p++ {
			if got := names(s, p); len(got) != 0 {
				t.Errorf("player %d got %v", p, got)
			}
		}
	})

	t.Run("a recycled entity index is re-baselined for its new ability", func(t *testing.T) {
		s := NewParserState(nil)
		s.observeHeroAbility(0, 700, "nevermore_necromastery", 1, false, 0)
		s.observeHeroAbility(0, 700, "terrorblade_reflection", 2, false, 500)
		s.observeAbilityLevel(700, "nevermore_necromastery", 3, 600)
		if got := names(s, 0); len(got) != 0 {
			t.Errorf("got %v", got)
		}
	})
}

// Regression: skill points taken before the horn were recorded while
// GameStartTime was still 0, so ActualGameSeconds returned the raw server
// time (seconds since the demo started) instead of a pre-horn time. Match
// 8665357419: Invoker's first point (exort, hero level 1) landed at 200s,
// after quas at 79s. Once m_flGameStartTime arrives (286.4s raw) those early
// entries must be rebased onto the game clock.
func TestPreHornRebaseKeepsFirstSkillPointPreHorn(t *testing.T) {
	// Recorded while the horn was unknown: parked on the pregame epoch (raw 200.5 s).
	s := &ParserState{}
	s.Players[1] = &PlayerState{SkillBuild: []SkillLevelUp{
		{Time: 200.5 - preHornEpoch, AbilityName: "invoker_exort", Level: 1, HeroLevel: 1},
	}}
	s.rebasePreHorn(286.4)
	s.GameStartTime = 286.4
	s.Players[1].SkillBuild = append(s.Players[1].SkillBuild,
		SkillLevelUp{Time: 79.4, AbilityName: "invoker_quas", Level: 1, HeroLevel: 2})

	got := filterSkillBuild(s.Players[1].SkillBuild)
	if len(got) != 2 || got[0].AbilityName != "invoker_exort" || got[1].AbilityName != "invoker_quas" {
		t.Fatalf("order = %+v, want exort then quas", got)
	}
	if d := got[0].Time - (200.5 - 286.4); d > 1e-6 || d < -1e-6 {
		t.Errorf("exort time = %v, want %v (pre-horn)", got[0].Time, 200.5-286.4)
	}
	if got[1].Time != 79.4 {
		t.Errorf("quas time = %v, want 79.4 (recorded after start, untouched)", got[1].Time)
	}
}

// The count reports are built from maps: without an explicit order the JSON
// arrays came out shuffled on every parse of the same demo (39/39 replays),
// and the web app's "top 6 casts" broke count ties by that order.
func TestReportArraysDeterministic(t *testing.T) {
	build := func() *PlayerStats {
		s := NewParserState(nil)
		ps := s.Players[0]
		ps.AbilityCasts = map[string]int{
			"pudge_meat_hook": 30, "pudge_rot": 12, "pudge_dismember": 12,
			"item_tpscroll": 5, "pudge_flesh_heap": 0, "ability_capture": 5,
		}
		ps.DamageByTarget = map[int]*DamageTarget{
			9: {Target: 9, PhysicalDamage: 100}, 5: {Target: 5, MagicalDamage: 50},
			7: {Target: 7, PureDamage: 10}, 6: {Target: 6, PhysicalDamage: 1},
			8: {Target: 8, MagicalDamage: 3},
		}
		ps.ItemUsage = map[string]int{
			"item_tango": 4, "item_flask": 2, "item_clarity": 2,
			"item_blink": 7, "item_bottle": 2, "item_ward_observer": 4,
		}
		return buildMatchOutput(s, 1800).Players[0].Stats
	}
	first := build()
	for run := 0; run < 50; run++ {
		if got := build(); !reflect.DeepEqual(got.AbilityCastReport, first.AbilityCastReport) ||
			!reflect.DeepEqual(got.HeroDamageReport, first.HeroDamageReport) ||
			!reflect.DeepEqual(got.ItemUsed, first.ItemUsed) {
			t.Fatalf("run %d: report order differs between builds of the same state", run)
		}
	}
	var casts, targets, items []string
	for _, a := range first.AbilityCastReport {
		casts = append(casts, fmt.Sprintf("%s=%d", a.AbilityName, a.Count))
	}
	for _, d := range first.HeroDamageReport {
		targets = append(targets, fmt.Sprint(d.Target))
	}
	for _, u := range first.ItemUsed {
		items = append(items, fmt.Sprintf("%s=%d", u.ItemName, u.Count))
	}
	wantCasts := []string{"pudge_meat_hook=30", "pudge_dismember=12", "pudge_rot=12",
		"ability_capture=5", "item_tpscroll=5", "pudge_flesh_heap=0"}
	wantTargets := []string{"5", "6", "7", "8", "9"}
	wantItems := []string{"item_blink=7", "item_tango=4", "item_ward_observer=4",
		"item_bottle=2", "item_clarity=2", "item_flask=2"}
	if !reflect.DeepEqual(casts, wantCasts) {
		t.Errorf("abilityCastReport: %v, want %v", casts, wantCasts)
	}
	if !reflect.DeepEqual(targets, wantTargets) {
		t.Errorf("heroDamageReport targets: %v, want %v", targets, wantTargets)
	}
	if !reflect.DeepEqual(items, wantItems) {
		t.Errorf("itemUsed: %v, want %v", items, wantItems)
	}
}

// A camp whose leader votes tie between two tiers has no tier: the winner
// used to be whichever tier the map iteration handed out first, so
// stackEvents[].campTier flipped between runs (2/39 replays).
func TestCampTiersTieIsUnknown(t *testing.T) {
	s := &ParserState{CampSpawners: [][2]float64{{90, 158}, {158, 88}}}
	s.HeroNeutHits = []neutHit{
		// camp 0: one large leader, one medium leader — a tie
		{T: 100, Player: 8, X: 91, Y: 157, Species: "polar_furbolg_ursa_warrior"},
		{T: 160, Player: 8, X: 90, Y: 158, Species: "mud_golem"},
		// camp 1: 2 medium vs 1 large — medium wins
		{T: 100, Player: 1, X: 158, Y: 88, Species: "mud_golem"},
		{T: 130, Player: 1, X: 158, Y: 89, Species: "ogre_magi"},
		{T: 160, Player: 1, X: 157, Y: 88, Species: "polar_furbolg_ursa_warrior"},
	}
	for run := 0; run < 50; run++ {
		tiers := campTiers(s)
		if tiers[0] != "" || tiers[1] != "medium" {
			t.Fatalf("run %d: tiers %q, want [\"\" \"medium\"]", run, tiers)
		}
	}
}

// Match 9032897977 (league 20335 practice lobby, Luna vs Puck): the first
// CParticleSystem baseline holds m_iServerControlPointAssignments = 255, a
// fixed8 uint8 that manta v1.4.7 read as a varint, so the parse died at tick
// 2200 with "nextByte: insufficient buffer (380 of 379)". Fixed by the
// third_party/manta patch. Replay (zstd under the .dem.bz2 name):
// http://replay151.valve.net/570/9032897977_1496998234.dem.bz2
func TestFixed8ParticleBaselineReplay(t *testing.T) {
	demPath := filepath.Join("test-replays", "9032897977.dem.bz2")
	if _, err := os.Stat(demPath); err != nil {
		t.Skipf("no replay: %v", err)
	}

	bin := filepath.Join(t.TempDir(), "parser")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, demPath)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("parser run: %v\n%s", err, stderr.String())
	}
	var got Match
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("parser stdout not JSON: %v", err)
	}

	// Ground truth: OpenDota /api/matches/9032897977.
	if got.ID != 9032897977 || got.DurationSeconds != 588 || !got.DidRadiantWin {
		t.Errorf("match: id=%d duration=%d radiantWin=%v, want 9032897977/588/true",
			got.ID, got.DurationSeconds, got.DidRadiantWin)
	}
	want := map[int][5]int{ // heroId → kills, deaths, assists, last hits, level
		48: {5, 0, 0, 79, 10}, // Luna
		13: {0, 6, 0, 1, 3},   // Puck
	}
	for _, p := range got.Players {
		w, ok := want[p.HeroID]
		if !ok {
			continue
		}
		delete(want, p.HeroID)
		if g := [5]int{p.Kills, p.Deaths, p.Assists, p.NumLastHits, p.Level}; g != w {
			t.Errorf("hero %d K/D/A/LH/level = %v, want %v", p.HeroID, g, w)
		}
	}
	for id := range want {
		t.Errorf("hero %d missing from players", id)
	}
	// Slots 2–9 are empty. Puck's 335s death was a Radiant creep's last hit
	// and used to land on slot 2 (see TestHeroNameToPlayerIndexEmptySlots).
	for i, p := range got.Players {
		if p.HeroID == 0 && p.Kills != 0 {
			t.Errorf("empty slot %d has %d kills, want 0", i, p.Kills)
		}
	}
}

// lobbyType was always 0: CDemoFileInfo has no lobby type, only the game rules
// entity does (m_pGameRules.m_lobbyType: 7 on ranked pub 9003397670, 1 on league
// game 8943477775 — as OpenDota says). The decoder may hand it over signed or not.
func TestEntityIntReadsAnyIntegerWidth(t *testing.T) {
	for _, c := range []struct {
		in   interface{}
		want int
		ok   bool
	}{
		{int32(7), 7, true}, {uint32(1), 1, true}, {uint64(2), 2, true}, {int64(7), 7, true},
		{nil, 0, false}, {"7", 0, false}, {float32(7), 0, false},
	} {
		if got, ok := entityInt(c.in); got != c.want || ok != c.ok {
			t.Errorf("entityInt(%#v) = %d, %v; want %d, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// v4.10.0: damage, kills and creep kills count for the unit's owner, as Valve's scoreboard does — Lycan's wolves
// for Lycan, a Reflection illusion of Medusa (damage source Terrorblade) for Terrorblade — and for no player when
// no hero is behind them.
func TestOwnerByNames(t *testing.T) {
	s := NewParserState(nil)
	for i, h := range []int{77, 109, 94, 8, 27, 3, 4, 5, 6, 7} { // Lycan, Terrorblade, Medusa, Juggernaut, Shadow Shaman, …
		s.Players[i].HeroID = h
	}
	for _, c := range []struct {
		src, attacker string
		want          int
	}{
		{"npc_dota_hero_lycan", "npc_dota_lycan_wolf4", 0},
		{"npc_dota_hero_terrorblade", "npc_dota_hero_medusa", 1},
		{"npc_dota_hero_medusa", "npc_dota_hero_medusa", 2},
		{"", "npc_dota_hero_medusa", 2},
		{"npc_dota_creep_badguys_melee", "npc_dota_creep_badguys_melee", -1},
		{"npc_dota_roshan", "npc_dota_roshan", -1},
		// a unit with no damage source: its name names the hero
		{"", "npc_dota_juggernaut_healing_ward", 3},
		{"npc_dota_shadow_shaman_ward_1", "npc_dota_shadow_shaman_ward_1", 4},
		{"", "npc_dota_furion_treant", -1}, // no Nature's Prophet in this game
	} {
		if got := s.ownerByNames(c.src, c.attacker); got != c.want {
			t.Errorf("%s / %s: got %d, want %d", c.src, c.attacker, got, c.want)
		}
	}
}

// v4.10.0: with the hero's spent skill points known, a level rise is a skill-build entry only against a point —
// the visible ability over its hidden twin, nothing for an Aghanim's grant; talents cost no point (7.41) and are
// entries; an attribute bonus is an entry when chosen over an open ability, not when forced.
func TestSkillPointsMatch(t *testing.T) {
	build := func(s *ParserState) string {
		var out []string
		for _, su := range filterSkillBuild(s.Players[0].SkillBuild) { // the output's order: by time
			out = append(out, fmt.Sprintf("%s:%d", su.AbilityName, su.Level))
		}
		return strings.Join(out, " ")
	}
	s := NewParserState(nil)
	s.skillSpent(0, 0, 0)
	s.recordSkillUp(0, "tusk_launch_snowball", 1, 10, true)
	s.recordSkillUp(0, "tusk_snowball", 1, 10, false)
	s.skillSpent(0, 1, 10.03)
	s.recordSkillUp(0, "special_bonus_unique_tusk_7", 1, 20, false)
	s.recordSkillUp(0, "pangolier_rollup", 1, 30, false) // granted by the shard: no point spent
	s.matchSkills(0, 40)
	if got := build(s); got != "tusk_snowball:1 special_bonus_unique_tusk_7:1" {
		t.Errorf("got %q", got)
	}

	attr := func(slots [6]int) string {
		s := NewParserState(nil)
		s.Players[0].Level, s.Players[0].SlotLevels = 15, slots
		s.skillSpent(0, 14, 0)
		s.recordSkillUp(0, "special_bonus_attributes", 1, 100, false)
		s.skillSpent(0, 15, 100)
		s.matchSkills(0, math.Inf(1))
		return build(s)
	}
	if got := attr([6]int{4, 4, 4, 0, 0, 2}); got != "" {
		t.Errorf("forced attribute bonus (all maxed) listed: %q", got)
	}
	if got := attr([6]int{1, 4, 4, 0, 0, 2}); got != "special_bonus_attributes:1" {
		t.Errorf("chosen attribute bonus (an ability at 1) missing: %q", got)
	}
}

// v4.10.0: a starting item is in the spawn inventory; its own combat-log purchase, when it arrives after the
// inventory was read, is the same item — a purchase made after that moment is a new one.
func TestPendingPurchasesAgainstStartingItems(t *testing.T) {
	s := NewParserState(nil)
	s.Players[0].HeroID = 9 // Mirana
	s.Players[0].StartingT = -80
	s.Players[0].StartingLeft = map[string]int{"item_smoke_of_deceit": 1}
	s.PendingPurchases = []PendingPurchase{
		{Time: -85, Hero: "npc_dota_hero_mirana", Item: "item_smoke_of_deceit"},
		{Time: -60, Hero: "npc_dota_hero_mirana", Item: "item_smoke_of_deceit"},
	}
	s.flushPendingPurchases()
	if got := s.Players[0].ItemPurchases; len(got) != 1 || got[0].Time != -60 {
		t.Errorf("want only the later smoke, got %+v", got)
	}
}

// v4.10.0: stunDurationDealt is Valve's m_fStuns when the replay has it.
func TestStunsOut(t *testing.T) {
	if got := stunsOut(&PlayerState{StunDurationDealt: 46, ValveStuns: 12.6349, HasValveStuns: true}); got != 12.63 {
		t.Errorf("valve stuns: got %v", got)
	}
	if got := stunsOut(&PlayerState{StunDurationDealt: 46}); got != 46 {
		t.Errorf("no valve field: got %v", got)
	}
}

// v4.10.0: heroDamage and towerDamage are Valve's counters when the replay has them.
func TestValveOr(t *testing.T) {
	if valveOr(true, 89260, 125315) != 89260 || valveOr(false, 0, 125315) != 125315 {
		t.Error("valveOr picks the wrong source")
	}
}

// v4.10.1: when one Meepo dies the others die at the same tick, each logged with Meepo as the attacker, and Valve
// counts one death (9032885465: 10 deaths, 25 death entries, 15 of them kills of himself). A player dies once per
// tick: the death kept is the first one not credited to himself; one credited to himself alone (a suicide) stays.
func TestLinkedDeath(t *testing.T) {
	const meepo, sniper = 8, 0
	real := DeathEvent{Time: 469.6, Killer: sniper}
	clone := DeathEvent{Time: 469.6, Killer: meepo}
	for _, c := range []struct {
		name   string
		evs    []DeathEvent
		killer int
		want   bool
	}{
		{"first death", nil, sniper, false},
		{"suicide", []DeathEvent{{Time: 100, Killer: sniper}}, meepo, false},
		{"clone after the real death", []DeathEvent{real}, meepo, true},
		{"clone after a clone", []DeathEvent{clone}, meepo, true},
		{"real death after a clone", []DeathEvent{clone}, sniper, false},
		{"second real death in the tick", []DeathEvent{real}, 2, true},
	} {
		if got := linkedDeath(c.evs, 469.6, meepo, c.killer); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	kept, dropped := dropSelfDeaths([]DeathEvent{{Time: 300, Killer: sniper}, clone, clone}, 469.6, meepo)
	if len(kept) != 1 || kept[0].Time != 300 || len(dropped) != 2 {
		t.Errorf("a real death drops the clones logged before it: kept %+v, dropped %+v", kept, dropped)
	}
}

// v4.10.1: Valve's hero damage counts the hits on Lone Druid's Spirit Bear (whose death is no kill): they count
// for the bear's owner — the target's source hero (any hero in Ability Draft), else the hero its name starts with.
func TestDamageVictim(t *testing.T) {
	s := NewParserState(nil)
	for i, h := range []int{80, 2, 77, 4, 5, 6, 7, 8, 9, 10} { // Lone Druid, Axe, Lycan, …
		s.Players[i].HeroID = h
	}
	for _, c := range []struct {
		target, source string
		want           int
	}{
		{"npc_dota_hero_axe", "npc_dota_hero_axe", 1},
		{"npc_dota_lone_druid_bear3", "npc_dota_hero_lone_druid", 0},
		{"npc_dota_lone_druid_bear1", "", 0},
		{"npc_dota_lone_druid_bear2", "npc_dota_hero_axe", 1},
		{"npc_dota_lycan_wolf1", "npc_dota_hero_lycan", -1}, // other summons are no heroes
		{"npc_dota_creep_badguys_melee", "", -1},
	} {
		if got := s.damageVictim(c.target, c.source); got != c.want {
			t.Errorf("%s / %s: got %d, want %d", c.target, c.source, got, c.want)
		}
	}
}

// Valve's scoreboard credits assists the combat log does not list: assist_players holds the heroes that damaged
// the victim, while the scoreboard also counts a disable without damage (Hex, Orchid, X Marks the Spot) and more.
// Assist events follow the scoreboard: each rise of m_iAssists is one assist, put on the enemy death of that tick.
func TestAssistEventsFromScoreboard(t *testing.T) {
	s := &ParserState{ValveAssistsSeen: true}
	for i := range s.Players {
		s.Players[i] = &PlayerState{IsRadiant: i < 5}
	}
	// 7 dies at 100: the log lists 0 and 4; the scoreboard credits 0 and 1 (no damage), not 4
	s.Players[7].DeathEvents = []DeathEvent{{Time: 100, Killer: 2, Assists: []int{0, 4}}}
	// 8 and 9 die in the same tick at 200
	s.Players[8].DeathEvents = []DeathEvent{{Time: 200, Killer: 2, Assists: []int{0}}}
	s.Players[9].DeathEvents = []DeathEvent{{Time: 200, Killer: 2, Assists: []int{1}}}
	s.Players[0].ValveAssistTimes = []float64{100.03, 200.03}
	// 1: unlisted on 7; listed on 9; a second assist that tick can only be 8's; one with no death near it
	s.Players[1].ValveAssistTimes = []float64{100.03, 200.03, 200.03, 650}
	// 3: listed on neither death of a two-death tick — the victim is unknown
	s.Players[3].ValveAssistTimes = []float64{200.03}
	// 5 (Dire) has no assist; its combat-log event must go
	s.Players[5].AssistEvents = []AssistEvent{{Time: 50, Target: 0}}
	// 2 is listed on 7's death at 300 and 8's at 300.4, Valve credits only 8's: the rise goes to 8, not to 7
	s.Players[7].DeathEvents = append(s.Players[7].DeathEvents, DeathEvent{Time: 300, Killer: 0, Assists: []int{2}})
	s.Players[8].DeathEvents = append(s.Players[8].DeathEvents, DeathEvent{Time: 300.4, Killer: 0, Assists: []int{2}})
	s.Players[2].ValveAssistTimes = []float64{300.43}

	assistEventsFromScoreboard(s)

	want := map[int][]AssistEvent{
		0: {{100, 7}, {200, 8}},
		1: {{100, 7}, {200, 8}, {200, 9}, {650, -1}},
		2: {{300.4, 8}},
		3: {{200.03, -1}},
	}
	for p := 0; p < 10; p++ {
		if got := s.Players[p].AssistEvents; !reflect.DeepEqual(got, want[p]) {
			t.Errorf("player %d assist events = %v, want %v", p, got, want[p])
		}
		if got, w := s.Players[p].LaneAssists, len(want[p]); p != 1 && got != w {
			t.Errorf("player %d lane assists = %d, want %d", p, got, w)
		}
	}
	if got := s.Players[1].LaneAssists; got != 3 {
		t.Errorf("player 1 lane assists = %d, want 3 (650s is past the lane)", got)
	}
	for v, w := range map[int][]int{7: {0, 1}, 8: {0, 1}, 9: {1}} {
		if got := s.Players[v].DeathEvents[0].Assists; !reflect.DeepEqual(got, w) {
			t.Errorf("death of %d assists = %v, want %v", v, got, w)
		}
	}
	if got := s.Players[7].DeathEvents[1].Assists; got != nil {
		t.Errorf("uncredited death of 7 at 300 assists = %v, want none", got)
	}
	if got := s.Players[8].DeathEvents[1].Assists; !reflect.DeepEqual(got, []int{2}) {
		t.Errorf("death of 8 at 300.4 assists = %v, want [2]", got)
	}

	// a replay without the scoreboard counter keeps the combat log's events
	old := &ParserState{}
	for i := range old.Players {
		old.Players[i] = &PlayerState{}
	}
	old.Players[0].AssistEvents = []AssistEvent{{Time: 10, Target: 7}}
	assistEventsFromScoreboard(old)
	if got := old.Players[0].AssistEvents; len(got) != 1 {
		t.Errorf("no scoreboard: assist events = %v, want the combat log's one", got)
	}
}

// Match 8664300772: the combat log listed 23 of Shadow Shaman's 29 assists and 23 of Spirit Breaker's 26.
func TestAssistEventsMatchScoreboardReplay(t *testing.T) {
	demPath := filepath.Join("test-replays", "8664300772.dem")
	if _, err := os.Stat(demPath); err != nil {
		t.Skipf("no replay: %v", err)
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
	for i, p := range got.Players {
		if p.Stats == nil {
			t.Fatalf("player %d has no stats", i)
		}
		if n := len(p.Stats.AssistEvents); n != p.Assists {
			t.Errorf("player %d (%s): %d assist events, scoreboard %d", i, p.HeroName, n, p.Assists)
		}
		for _, a := range p.Stats.AssistEvents {
			if a.Target < 0 {
				continue
			}
			listed := false
			for _, d := range got.Players[a.Target].Stats.DeathEvents {
				if d.Time == a.Time && slices.Contains(d.Assists, i) {
					listed = true
				}
			}
			if !listed {
				t.Errorf("player %d: assist on %d at %.2f is missing from that death's assists", i, a.Target, a.Time)
			}
		}
	}
}

// v4.13.0: the 1 Hz track. A row holds the ten heroes' cells; a dying or dead hero and one not seen yet are -1,-1.
// The rows past the game's last second (the replay's post-game tail) are cut.
func TestPositionTrack(t *testing.T) {
	s := &ParserState{}
	s.RealPos[0] = [2]float64{120, 130}
	s.RealPos[1] = [2]float64{90, 160}
	s.LifePrev[1] = 1 // dying
	s.RealPos[3] = [2]float64{176, 88}
	s.LifePrev[3] = 2 // dead
	row := trackRow(s, 42)
	want := []int{120, 130, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1}
	if row.T != 42 || !slices.Equal(row.P, want) {
		t.Errorf("row %+v, want t 42 p %v", row, want)
	}
	rows := []PositionTrackRow{{T: 0}, {T: 1}, {T: 2}, {T: 3}}
	if got := trackUntil(rows, 2); len(got) != 3 || got[2].T != 2 {
		t.Errorf("trackUntil: %+v", got)
	}
}

// v4.15.0: a creep's lane comes from its spawn by the barracks; each lane's front is the creep furthest towards the
// enemy base (radiant: largest x+y, dire: smallest), ties to the lower entity index; a side without creeps is -1, -1.
func TestLaneWaves(t *testing.T) {
	for _, c := range []struct {
		x, y float64
		lane int
	}{{70, 100, 0}, {86, 86, 1}, {100, 70, 2}, {156, 186, 0}, {170, 170, 1}, {186, 156, 2}} {
		if got := spawnLane(c.x, c.y); got != c.lane {
			t.Errorf("spawnLane(%v, %v) = %d, want %d", c.x, c.y, got, c.lane)
		}
	}
	s := &ParserState{LaneCreeps: map[int32]*laneCreep{
		1: {idx: 1, radiant: true, lane: 2, x: 160, y: 80},
		2: {idx: 2, radiant: true, lane: 2, x: 168, y: 82},
		3: {idx: 3, radiant: true, lane: 2, x: 166, y: 84},
		4: {idx: 4, radiant: false, lane: 2, x: 172, y: 86},
		5: {idx: 5, radiant: false, lane: 2, x: 176, y: 96},
		6: {idx: 6, radiant: false, lane: 0, x: 90, y: 174},
	}}
	row := waveRow(s, 75)
	want := []int{-1, -1, 0, 90, 174, 1, -1, -1, 0, -1, -1, 0, 168, 82, 3, 172, 86, 2} // 168,82 and 166,84 tie on x+y: entity 2
	if row.T != 75 || !slices.Equal(row.W, want) {
		t.Errorf("waveRow %+v, want w %v", row, want)
	}
	rows := []LaneWaveRow{{T: 0}, {T: 1}, {T: 2}}
	if got := waveUntil(rows, 1); len(got) != 2 {
		t.Errorf("waveUntil: %+v", got)
	}
	towers := towerCells(map[string][2]float64{"dota_goodguys_tower1_bot": {164, 78}, "dota_badguys_tower1_bot": {176, 110}})
	if len(towers) != 2 || towers[0].Name != "dota_badguys_tower1_bot" || towers[1].X != 164 {
		t.Errorf("towerCells: %+v", towers)
	}
}

// v4.13.0: a counter rising by two at once is two camps stacked in one pull — the second stack goes to the other camp
// that spawned at that mark with its earlier creeps out, not to the nearest camp again; a single stack goes to the
// nearest camp that shows a stack, past a nearer one that did not spawn then.
func TestDetectStacksCampsOfOnePull(t *testing.T) {
	s := &ParserState{CampSpawners: [][2]float64{{154, 116}, {162, 128}, {150, 108}}}
	for i := 0; i < 10; i++ {
		s.Players[i] = &PlayerState{}
	}
	for tt := 1300.0; tt <= 1321; tt++ {
		s.PosHistory[8] = append(s.PosHistory[8], posSample{T: tt, X: 155, Y: 118})
	}
	// camps 0 and 1: creeps from 19:00 still alive at 22:00 and a wave spawned at 22:00; camp 2 did not spawn then
	for _, ci := range []int{0, 1} {
		s.SpawnLives = append(s.SpawnLives, spawnLife{camp: ci, woke: 1140.1}, spawnLife{camp: ci, woke: 1320.1})
	}
	s.SpawnLives = append(s.SpawnLives, spawnLife{camp: 2, woke: 1140.1})
	s.StackIncrs = []stackIncr{{T: 1320.1, Player: 8}, {T: 1320.1, Player: 8}}
	ev := detectStacks(s, campTiers(s))[8]
	if len(ev) != 2 || ev[0].CampX != 154 || ev[1].CampX != 162 {
		t.Fatalf("two camps of one pull: %+v", ev)
	}
	// the stacker nearest camp 2, which did not spawn at 22:00: the stack is camp 0's
	s.PosHistory[8] = nil
	for tt := 1300.0; tt <= 1321; tt++ {
		s.PosHistory[8] = append(s.PosHistory[8], posSample{T: tt, X: 151, Y: 110})
	}
	s.StackIncrs = []stackIncr{{T: 1320.1, Player: 8}}
	if ev := detectStacks(s, campTiers(s))[8]; len(ev) != 1 || ev[0].CampX != 154 {
		t.Errorf("stack on a camp that did not spawn: %+v", ev)
	}
}

// v4.13.0: who cleared a stack. Camp 0 (spawner 154,116): a wave from 4:00 (A1, A2), the wave stacked at 5:00 (B1, B2)
// and the one stacked at 8:00 (C1). Player 8 stacks at 5:00 and 8:00; his carry (slot 5) and an illusion of the carry
// clear A1, A2, B1 at 9:53, the mid (slot 7) takes C1 — the 5:00 stack holds A and B, the 8:00 stack only C. The 5:00
// stack's B2 died to a lane creep. Camp 1 (162,128), stacked by slot 9 at 2:00: lane creeps of a pull kill two of its
// three creeps, a hero the third — nobody's. Camp 2 (150,108), stacked at 3:00, was never cleared. A skeleton a camp
// creep summoned is no creep of the stack, and its death steals no hero's.
func TestStackOutcomes(t *testing.T) {
	s := &ParserState{CampSpawners: [][2]float64{{154, 116}, {162, 128}, {150, 108}}}
	life := func(camp int, woke, killed float64) spawnLife {
		sp := s.CampSpawners[camp]
		return spawnLife{camp: camp, woke: woke, killed: killed, kx: sp[0], ky: sp[1]}
	}
	s.SpawnLives = []spawnLife{
		life(0, 240.1, 593.73), life(0, 240.1, 593.73), // A1, A2
		life(0, 300.1, 594.8), life(0, 300.1, 310.2), // B1, B2 (B2: a lane creep)
		life(0, 480.1, 598.2),                        // C1
		life(1, 60.1, 130.3), life(1, 120.1, 131.4), life(1, 120.1, 133.0),
		life(2, 120.1, 0), life(2, 180.1, 0),
		{camp: 0, woke: 590.0, killed: 593.65, kx: 154, ky: 116, summoned: true}, // nearer that tick than A1, A2
	}
	hx, hy := 155.0, 118.0 // the carry's cell
	s.NeutDeaths = []neutDeath{
		{t: 130.2, owner: -1}, {t: 131.3, owner: -1}, {t: 132.9, owner: 9, hx: 163, hy: 127},
		{t: 310.1, owner: -1},
		{t: 593.63, owner: 5, hx: hx, hy: hy}, {t: 593.63, owner: 5, hx: hx, hy: hy}, // the carry's cleave: two at once
		{t: 594.73, owner: 5, hx: hx, hy: hy}, // his illusion's last hit, owned by him
		{t: 598.17, owner: 7, hx: 153, hy: 117},
	}
	s.NeutGold = []goldTick{{t: 593.63, player: 5, gold: 41}, {t: 594.73, player: 5, gold: 21}, {t: 598.17, player: 7, gold: 20}, {t: 132.9, player: 9, gold: 15}}
	events := [10][]StackEvent{}
	events[8] = []StackEvent{{Time: 300.1, CampX: 154, CampY: 116}, {Time: 480.1, CampX: 154, CampY: 116}}
	events[9] = []StackEvent{{Time: 120.1, CampX: 162, CampY: 128}, {Time: 180.1, CampX: 150, CampY: 108}}
	stackOutcomes(s, &events)
	want := map[int][]StackEvent{
		8: {
			{Time: 300.1, CampX: 154, CampY: 116, ClearedBy: 5, ClearedAt: 593.6, ClearedCreeps: 3, ClearedGold: 62},
			{Time: 480.1, CampX: 154, CampY: 116, ClearedBy: 7, ClearedAt: 598.2, ClearedCreeps: 1, ClearedGold: 20},
		},
		9: {
			{Time: 120.1, CampX: 162, CampY: 128, ClearedBy: -1},
			{Time: 180.1, CampX: 150, CampY: 108, ClearedBy: -1},
		},
	}
	for p, w := range want {
		if !slices.Equal(events[p], w) {
			t.Errorf("player %d:\n got %+v\nwant %+v", p, events[p], w)
		}
	}
}

// v4.13.0: a deward's bounty. Valve's announcement names the killer, the hero paid and the gold: an observer the
// student (slot 8) killed paid to the mid (7), a sentry paid nothing. Without an announcement the ward-kill gold of
// that tick to a hero of his team stands in; a ward of his own team (denied) has no bounty; nothing found leaves -1.
func TestDewardBounties(t *testing.T) {
	s := &ParserState{}
	for i := 0; i < 10; i++ {
		s.Players[i] = &PlayerState{IsRadiant: i < 5}
	}
	s.Players[8].Dewards = []DewardEvent{
		{Time: 231.7, WardType: "observer", GoldTo: -1},
		{Time: 449.2, WardType: "sentry", GoldTo: -1},
		{Time: 600.0, WardType: "observer", GoldTo: -1},
		{Time: 700.0, WardType: "sentry", GoldTo: -1, Denied: true},
		{Time: 800.0, WardType: "observer", GoldTo: -1},
	}
	s.WardChats = []wardChat{
		{t: 231.73, killer: 8, to: 7, value: 115},
		{t: 449.2, sentry: true, killer: 8, to: 8, value: 0},
		{t: 700.0, sentry: true, killer: 3, to: 3, value: 0}, // another player's kill at the deny's tick
	}
	s.WardGold = []goldTick{{t: 600.0, player: 2, gold: 150}, {t: 600.0, player: 6, gold: 140}}
	dewardBounties(s)
	want := []DewardEvent{
		{Time: 231.7, WardType: "observer", Gold: 115, GoldTo: 7},
		{Time: 449.2, WardType: "sentry", Gold: 0, GoldTo: 8},
		{Time: 600.0, WardType: "observer", Gold: 140, GoldTo: 6},
		{Time: 700.0, WardType: "sentry", GoldTo: -1, Denied: true},
		{Time: 800.0, WardType: "observer", GoldTo: -1},
	}
	if !slices.Equal(s.Players[8].Dewards, want) {
		t.Errorf("\n got %+v\nwant %+v", s.Players[8].Dewards, want)
	}
}

// v4.13.0 on a real replay (9020064111, sieg klas's Lion, 2026-09-28; a copy is in the founder's
// ~/dota-replays/1550818411/): one deward event per wardsDewarded, a track row for every second of the game, every
// stack with a clearer slot or -1.
func TestSupportExportsReplay(t *testing.T) {
	demPath := filepath.Join("test-replays", "9020064111.dem.bz2")
	if _, err := os.Stat(demPath); err != nil {
		t.Skipf("no replay: %v", err)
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
	if n := len(got.PositionTrack); n != got.DurationSeconds+1 {
		t.Errorf("%d track rows, want %d", n, got.DurationSeconds+1)
	}
	for i, r := range got.PositionTrack {
		if r.T != i || len(r.P) != 20 {
			t.Fatalf("row %d: t %d, %d values", i, r.T, len(r.P))
		}
	}
	stacks, cleared := 0, 0
	for i, p := range got.Players {
		if n := len(p.Stats.DewardEvents); n != p.Stats.VisionStats.WardsDewarded {
			t.Errorf("player %d: %d deward events, wardsDewarded %d", i, n, p.Stats.VisionStats.WardsDewarded)
		}
		for _, e := range p.Stats.StackEvents {
			stacks++
			if e.ClearedBy < -1 || e.ClearedBy > 9 {
				t.Errorf("player %d: stack %+v", i, e)
			}
			if e.ClearedBy >= 0 {
				cleared++
			}
		}
	}
	// the student (slot 8): six stacks, all cleared by his carry Sven (slot 5)
	if s := got.Players[8].Stats.StackEvents; len(s) != 6 || s[0].ClearedBy != 5 {
		t.Errorf("Lion's stacks: %+v", s)
	}
	if stacks == 0 || cleared*10 < stacks*9 {
		t.Errorf("%d of %d stacks cleared", cleared, stacks)
	}
}

// Match 9038946200 (reported, web_feedback 509db04d): a mid Storm Spirit was
// moved to the off lane by the Spirit Breaker who kept ganking him, and a
// Techies who stood the off lane for two minutes and then roamed got "mid"
// from the mean. The fixture is every 8th LanePositions sample of the real parse.
func TestDetectLanesGankingPartnerAndRoamer(t *testing.T) {
	raw, err := os.ReadFile("testdata/lanes-9038946200.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		IsRadiant []bool        `json:"isRadiant"`
		Positions [][][2]float64 `json:"positions"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	state := &ParserState{}
	for i := 0; i < 10; i++ {
		ps := &PlayerState{IsRadiant: fx.IsRadiant[i]}
		for _, p := range fx.Positions[i] {
			ps.LanePositions = append(ps.LanePositions, struct{ X, Y float64 }{p[0], p[1]})
		}
		state.Players[i] = ps
	}
	_, _, lanes, roamed := detectLanes(state)
	want := []struct {
		hero   string
		lane   string
		roamed bool
	}{
		{"Spirit Breaker", "off", false},
		{"Storm Spirit", "mid", false},
		{"Pudge", "safe", false},
		{"Bristleback", "off", false},
		{"Terrorblade", "safe", false},
		{"Techies", "off", true},
		{"Jakiro", "safe", false},
		{"Shadow Fiend", "mid", false},
		{"Chaos Knight", "safe", false},
		{"Sand King", "mid", false},
	}
	for i, w := range want {
		if lanes[i] != w.lane || roamed[i] != w.roamed {
			t.Errorf("%s: lane %q roamed %v, want %q roamed %v", w.hero, lanes[i], roamed[i], w.lane, w.roamed)
		}
	}
}

func TestDetectStartLane(t *testing.T) {
	var pos []struct{ X, Y float64 }
	for i := 0; i < 40; i++ {
		pos = append(pos, struct{ X, Y float64 }{X: 176, Y: 96}) // bottom lane
	}
	for i := 0; i < 60; i++ {
		pos = append(pos, struct{ X, Y float64 }{X: 190, Y: 125}) // roam
	}
	for i := 0; i < 400; i++ {
		pos = append(pos, struct{ X, Y float64 }{X: 130, Y: 130}) // mid
	}
	if got := detectStartLane(pos, false); got != "off" {
		t.Errorf("dire start in bottom: got %q, want \"off\"", got)
	}
	if got := detectStartLane(pos[40:], false); got != "" {
		t.Errorf("no lane in the first fifth must give \"\", got %q", got)
	}
}

// Match 9013821098: Zeus stood the safe lane through minutes 2–6, then rotated
// to mid; the mean said "mid". The lane those minutes stood wins, not roamed.
func TestDetectLanesMeanMidStoodSideLane(t *testing.T) {
	state := &ParserState{}
	for i := 0; i < 10; i++ {
		state.Players[i] = &PlayerState{IsRadiant: i < 5}
	}
	var pos []struct{ X, Y float64 }
	for i := 0; i < 450; i++ {
		pos = append(pos, struct{ X, Y float64 }{X: 150, Y: 80}) // radiant bottom = safe
	}
	for i := 0; i < 250; i++ {
		pos = append(pos, struct{ X, Y float64 }{X: 110, Y: 190}) // rotations: pulls the mean onto the diagonal
	}
	state.Players[0].LanePositions = pos
	if got := detectLane(pos, true); got != "mid" {
		t.Fatalf("fixture must reproduce the mean verdict mid, got %q", got)
	}
	_, _, lanes, roamed := detectLanes(state)
	if lanes[0] != "safe" || roamed[0] {
		t.Errorf("got lane %q roamed %v, want \"safe\" not roamed", lanes[0], roamed[0])
	}
}

// v4.16.0: a tpTimeline row only when the teleport state changes. The cooldown end read off the scroll jitters by a
// tick between reads; a cooldown that runs out on its own writes nothing, one reset early (Refresher Orb) does.
func TestRecordTP(t *testing.T) {
	ps := &PlayerState{}
	ps.recordTP(0.1, 1) // the horn: one scroll, no cooldown
	ps.TPCdEnd = 380.04
	ps.recordTP(300, 1) // the cast: an 80 s cooldown starts
	ps.TPCdEnd = 380.1
	ps.recordTP(300.2, 1) // the same cooldown, read a tick later
	ps.recordTP(303, 0)   // the channel ends and spends the last scroll; its cooldown end stays
	ps.recordTP(320, 1)   // a scroll bought during the cooldown
	ps.recordTP(400, 1)   // the cooldown ran out: nothing changed
	ps.TPTravel = 1
	ps.recordTP(500, 1) // Boots of Travel
	ps.TPCdEnd = 540
	ps.recordTP(500.5, 1) // a 40 s teleport
	ps.TPCdEnd = 510
	ps.recordTP(510, 1) // Refresher Orb resets it
	want := []TPState{
		{T: 0.1, Charges: 1},
		{T: 300, Charges: 1, CDEnd: 380},
		{T: 303, Charges: 0, CDEnd: 380.1},
		{T: 320, Charges: 1, CDEnd: 380.1},
		{T: 500, Charges: 1, Travel: 1},
		{T: 500.5, Charges: 1, CDEnd: 540, Travel: 1},
		{T: 510, Charges: 1, Travel: 1},
	}
	if !reflect.DeepEqual(ps.TPTimeline, want) {
		t.Errorf("timeline\n got %+v\nwant %+v", ps.TPTimeline, want)
	}
}

// v4.16.0, match 8664300772: nobody had Boots of Travel or a cooldown reduction, so every teleport starts the
// scroll's 80 s cooldown and spends one charge, and the cooldown starts are the tpCount teleports.
func TestTPTimelineReplay(t *testing.T) {
	demPath := filepath.Join("test-replays", "8664300772.dem")
	if _, err := os.Stat(demPath); err != nil {
		t.Skipf("no replay: %v", err)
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
	total := 0
	for i, p := range got.Players {
		tl := p.Stats.TPTimeline
		if len(tl) == 0 || tl[0].T > 1 {
			t.Errorf("player %d (%s): timeline starts %+v, want a row at the horn", i, p.HeroName, tl)
			continue
		}
		uses, spent := 0, 0
		for k := 1; k < len(tl); k++ {
			r, prev := tl[k], tl[k-1]
			if r.T < prev.T || r.Charges < 0 || r.Travel != 0 {
				t.Errorf("player %d: row %+v after %+v", i, r, prev)
			}
			if r.CDEnd > 0 && math.Abs(r.CDEnd-prev.CDEnd) > 1 {
				uses++
				if l := r.CDEnd - r.T; math.Abs(l-80) > 0.5 {
					t.Errorf("player %d: a %.1f s cooldown at %.1f, want 80", i, l, r.T)
				}
			}
			if r.Charges < prev.Charges {
				spent += prev.Charges - r.Charges
			}
		}
		if uses != p.Stats.TPCount || spent != uses {
			t.Errorf("player %d (%s): %d cooldowns, %d charges spent, tpCount %d", i, p.HeroName, uses, spent, p.Stats.TPCount)
		}
		total += uses
	}
	if total < 50 {
		t.Errorf("%d teleports in the match, want the 57 seen", total)
	}
}

func TestNextCooldown(t *testing.T) {
	cases := []struct {
		name    string
		t, left float64
		prev    float64
		seen    bool
		end     float64
		row     bool
	}{
		{"first start", 100, 90, 0, false, 190, true},
		{"same cooldown, a tick of jitter", 100.25, 89.8, 190, true, 190.05, false},
		{"recast after it was ready", 300, 90, 190, true, 390, true},
		{"refreshed and recast at once: the end moves later", 120, 90, 190, true, 210, true},
		{"cut short (Refresher Orb)", 150, 0, 190, true, 150, true},
		{"ready on time: no row", 190.5, 0, 190, true, 190, false},
		{"an internal tick (Bottle) is no cooldown", 50, 0.4, 0, false, 0, false},
		{"never seen, nothing running", 10, 0, 0, false, 0, false},
	}
	for _, c := range cases {
		end, row := nextCooldown(c.t, c.left, c.prev, c.seen)
		if row != c.row || math.Abs(end-c.end) > 1e-9 {
			t.Errorf("%s: got end %.2f row %v, want end %.2f row %v", c.name, end, row, c.end, c.row)
		}
	}
}

// TestCooldownsReplay: on a real replay at least 90 % of the casts (abilityCastEvents, itemCastEvents) of abilities
// and items that ever show a cooldown have a cooldown start within a second of the cast. CD_REPLAY names the .dem;
// skipped without one. (9013821098: 1165 of 1200; the misses are recasts — Io's Tether, Tusk's Snowball launch —
// and Quelling Blade's tree cut.)
func TestCooldownsReplay(t *testing.T) {
	demPath := os.Getenv("CD_REPLAY")
	if demPath == "" {
		t.Skip("CD_REPLAY not set")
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
	casts, matched, rows := 0, 0, 0
	for _, p := range got.Players {
		if p.Stats == nil {
			continue
		}
		rows += len(p.Stats.Cooldowns)
		has := map[string]bool{}
		for _, cd := range p.Stats.Cooldowns {
			has[cd.Name] = true
			if cd.End < cd.T {
				t.Errorf("%s: cooldown ends before it starts (%.1f < %.1f)", cd.Name, cd.End, cd.T)
			}
		}
		check := func(name string, at float64) {
			if !has[name] {
				return
			}
			casts++
			for _, cd := range p.Stats.Cooldowns {
				if cd.Name == name && math.Abs(cd.T-at) <= 1 {
					matched++
					return
				}
			}
		}
		for _, c := range p.Stats.AbilityCastEvents {
			check(c.Ability, c.Time)
		}
		for _, c := range p.Stats.ItemCastEvents {
			check(c.Item, c.Time)
		}
	}
	if rows == 0 || casts < 100 {
		t.Fatalf("%d cooldown rows, %d casts to check", rows, casts)
	}
	if float64(matched) < 0.9*float64(casts) {
		t.Errorf("%d of %d casts have a cooldown start within 1 s", matched, casts)
	}
}
