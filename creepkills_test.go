package main

import (
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// v4.21.0: kills joined to their creeps' deaths, the tick's gold shared by its kills, Midas paid to the Midas'd creep.
func TestCreepKillTrack(t *testing.T) {
	s := NewParserState(nil)
	s.GameStartTime = 100
	s.CampSpawners = [][2]float64{{90, 158}, {120, 80}}
	s.CreepKills = []creepKill{
		// slot 0's hero cleaves two creeps in one tick: 81 gold, 41 + 40
		{t: 100.03, owner: 0, name: "npc_dota_creep_badguys_melee", nd: -1, hx: 100, hy: 100},
		{t: 100.03, owner: 0, name: "npc_dota_creep_badguys_melee", nd: -1, hx: 100, hy: 100},
		// slot 5's hero in the same tick across the map: the creep that died next to him, though listed first
		{t: 100.03, owner: 5, name: "npc_dota_creep_badguys_melee", nd: -1, hx: 150, hy: 150},
		// a neutral of camp 1, killed where it was pulled to
		{t: 200.5, owner: 0, neutral: true, name: "npc_dota_neutral_ghost", nd: 0, hx: 110, hy: 85},
		// Hand of Midas on a lane creep: its 160 gold
		{t: 300.0, owner: 3, name: "npc_dota_creep_goodguys_ranged", midas: true, nd: -1, hx: 60, hy: 60},
		// an illusion's kill far from its hero, nothing paid in that tick
		{t: 400.0, owner: 0, name: "npc_dota_creep_badguys_ranged", unit: true, nd: -1},
		// a kill whose creep was never seen dying
		{t: 500.0, owner: 1, name: "npc_dota_goodguys_siege", nd: -1, hx: 70, hy: 70},
	}
	s.LaneDeaths = []laneDeath{
		{t: 100.06, x: 150.42, y: 149.81, name: "npc_dota_creep_badguys_melee"},
		{t: 100.06, x: 100.31, y: 100.64, name: "npc_dota_creep_badguys_melee"},
		{t: 100.1, x: 101.05, y: 99.2, name: "npc_dota_creep_badguys_melee"},
		{t: 100.1, x: 100.9, y: 99.9, name: "npc_dota_creep_goodguys_melee"}, // a deny nearer the hero: another name
		{t: 300.07, x: 60.5, y: 61.5, name: "npc_dota_creep_goodguys_ranged"},
		{t: 400.1, x: 140.24, y: 95.75, name: "npc_dota_creep_badguys_ranged"},
	}
	s.SpawnLives = []spawnLife{{camp: 1, species: "ghost", killed: 200.55, kx: 112, ky: 84, kf: [2]float64{112.38, 84.04}}}
	s.NeutDeaths = []neutDeath{{t: 200.5, species: "ghost", owner: 0, hx: 110, hy: 85}}
	s.CreepGold = []goldTick{{t: 100.03, player: 0, gold: 81}, {t: 100.03, player: 5, gold: 37}, {t: 500, player: 1, gold: 70}}
	s.NeutGold = []goldTick{{t: 200.5, player: 0, gold: 23}}
	s.MidasGold = []goldTick{{t: 300.0, player: 3, gold: 160}}

	got := creepKillTrack(s)
	want := []CreepKillRow{
		{100, 0, 0, -1, 100.3, 100.6, 41, 0},
		{100, 0, 0, -1, 101.1, 99.2, 40, 0},
		{100, 5, 0, -1, 150.4, 149.8, 37, 0},
		{200.5, 0, 1, 1, 112.4, 84, 23, 0},
		{300, 3, 0, -1, 60.5, 61.5, 160, 0},
		{400, 0, 0, -1, 140.2, 95.8, 0, 1},
		{500, 1, 0, -1, -1, -1, 70, 0},
	}
	if got == nil || len(got.Rows) != len(want) {
		t.Fatalf("rows %+v, want %d", got, len(want))
	}
	for i := range want {
		if got.Rows[i] != want[i] {
			t.Errorf("row %d: %v, want %v", i, got.Rows[i], want[i])
		}
	}
	if len(got.Camps) != 2 || got.Camps[1] != [2]float64{120, 80} {
		t.Errorf("camps %v", got.Camps)
	}
	b, _ := json.Marshal(got)
	if want := `{"camps":[[90,158],[120,80]],"rows":[[100,0,0,-1,100.3,100.6,41,0],`; string(b[:len(want)]) != want {
		t.Errorf("json %s", b)
	}
	if creepKillTrack(NewParserState(nil)) != nil {
		t.Error("a game with no kills has a track")
	}
}

// v4.21.0 on a real replay (CKT_REPLAY=<.dem>): rows in time order, to 0.1, inside the map; a neutral row names a camp,
// a lane row none; per player and phase the rows are creepKills less the denies (lane) and the neutrals a player
// controlled (jungle); a kill the hero landed himself lies near his own positionTrack cell (but for Meepo's and
// Arc Warden's, whose clones count as the hero). On 9129824827 (the
// founder's Anti-Mage) every Anti-Mage row far from his hero is a Manta illusion's.
func TestCreepKillTrackReplay(t *testing.T) {
	demPath := os.Getenv("CKT_REPLAY")
	if demPath == "" {
		t.Skip("CKT_REPLAY not set")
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
	ck := got.CreepKillTrack
	if ck == nil || len(ck.Rows) == 0 || len(ck.Camps) == 0 {
		t.Fatalf("no creepKillTrack")
	}
	tenth := func(v float64) bool { return math.Abs(v*10-math.Round(v*10)) < 1e-6 }
	track := map[int][]int{}
	for _, r := range got.PositionTrack {
		track[r.T] = r.P
	}
	// the nearest the hero stood to (x, y) from a second before the kill to two after; −1 when he was not seen
	heroDist := func(slot int, t, x, y float64) float64 {
		best := -1.0
		for sec := int(t) - 1; sec <= int(t)+2; sec++ {
			if p := track[sec]; p != nil && p[2*slot] >= 0 {
				if d := math.Hypot(float64(p[2*slot])-x, float64(p[2*slot+1])-y); best < 0 || d < best {
					best = d
				}
			}
		}
		return best
	}
	var lane, jungle [10][3]int
	unseen, near, own := 0, 0, 0
	for i, r := range ck.Rows {
		tt, slot, kind, camp, x, y, gold, unit := r[0], int(r[1]), int(r[2]), int(r[3]), r[4], r[5], r[6], r[7]
		if i > 0 && tt < ck.Rows[i-1][0] {
			t.Fatalf("row %d out of time order: %v after %v", i, r, ck.Rows[i-1])
		}
		if !tenth(tt) || !tenth(x) || !tenth(y) || slot < 0 || slot > 9 || (kind != 0 && kind != 1) || (unit != 0 && unit != 1) || gold < 0 {
			t.Fatalf("row %d malformed: %v", i, r)
		}
		if x == -1 && y == -1 {
			unseen++
		} else if x < 50 || x > 200 || y < 50 || y > 200 {
			t.Errorf("row %d off the map: %v", i, r)
		}
		if (kind == 0 && camp != -1) || (kind == 1 && (camp < -1 || camp >= len(ck.Camps))) {
			t.Errorf("row %d camp: %v", i, r)
		}
		ph := 0
		if tt >= 1500 {
			ph = 2
		} else if tt >= 600 {
			ph = 1
		}
		if kind == 0 {
			lane[slot][ph]++
		} else {
			jungle[slot][ph]++
		}
		// Meepo's clones and Arc Warden's Tempest Double are heroes in the combat log: their kills are unit 0 (README)
		if h := got.Players[slot].HeroID; unit == 0 && x != -1 && h != 82 && h != 113 {
			if d := heroDist(slot, tt, x, y); d >= 0 {
				own++
				if d <= 12 {
					near++
				}
			}
		}
	}
	if unseen*1000 > len(ck.Rows) {
		t.Errorf("%d of %d rows with no place", unseen, len(ck.Rows))
	}
	// the rare spell that kills far away (Powershot, a thrown Celestial Hammer) aside, the hero's own kills are his
	if float64(near) < 0.97*float64(own) {
		t.Errorf("%d of %d kills the hero landed lie within 12 cells of him", near, own)
	}
	for i, p := range got.Players {
		c := p.Stats.CreepKills
		ckLane := [3]int{c.LaneCreepsPre10, c.LaneCreeps10to25, c.LaneCreeps25Plus}
		ckJungle := [3]int{c.JungleCreepsPre10, c.JungleCreeps10to25, c.JungleCreeps25Plus}
		for ph := 0; ph < 3; ph++ {
			if lane[i][ph] > ckLane[ph] || jungle[i][ph] > ckJungle[ph] || ckJungle[ph]-jungle[i][ph] > 2 {
				t.Errorf("player %d phase %d: lane rows %d of creepKills %d, jungle rows %d of %d", i, ph, lane[i][ph], ckLane[ph], jungle[i][ph], ckJungle[ph])
			}
		}
	}
	t.Logf("%d rows, %d camps; %d of %d hero kills within 12 cells of him; %d with no place", len(ck.Rows), len(ck.Camps), near, own, unseen)

	if got.ID == 9129824827 {
		am, ill, far := 0, 0, 0
		for _, r := range ck.Rows {
			if int(r[1]) != 6 {
				continue
			}
			am++
			if r[7] == 1 {
				ill++
			}
			if d := heroDist(6, r[0], r[4], r[5]); d > 12 {
				far++
				if r[7] != 1 {
					t.Errorf("Anti-Mage's kill %v lies %.1f cells from him and is not an illusion's", r, d)
				}
			}
		}
		if len(ck.Rows) != 1873 || am != 470 || ill != 38 || far < 30 {
			t.Errorf("9129824827: %d rows (want 1873), Anti-Mage %d (470), illusions' %d (38), far %d (≥30)", len(ck.Rows), am, ill, far)
		}
	}
}
