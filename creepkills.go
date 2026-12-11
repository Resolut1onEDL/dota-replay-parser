package main

// v4.21.0 creepKillTrack: every enemy lane creep and neutral a player's unit killed — when, by whose unit, where it
// died, which camp it belonged to and the gold the game paid for it — so a player's own farm loops (waves and camps
// in order, seconds and gold) can be drawn from the stored JSON. Raw kills, not loops: the rule of what makes a stop
// and a loop lives with the consumer (ResoAI-web `specs/2026-12-11-own-farm-loop.md`, «Договор канала парсера») and
// changes without a re-parse.

import (
	"math"
	"sort"

	"github.com/dotabuff/manta"
	"github.com/dotabuff/manta/dota"
)

// CreepKillTrack is the match's creepKillTrack. Camps: the camps' anchor cells (stackEvents' campX/campY), indexed by
// a row's camp. Rows: one per creep, in time order:
//
//	[t, slot, kind, camp, x, y, gold, unit]
//
// t the combat log's game second of the kill (positionTrack's axis, 0 = horn), to 0.1 s; slot the player the kill
// counts for (creepKills' rule: the owner of the unit that landed it); kind 0 an enemy lane creep (siege included),
// 1 a neutral; camp the neutral's camp (by its spawner, so a stacked or pulled creep keeps its camp), −1 for a lane
// creep or a neutral of no known camp; x, y where the creep died, in cells to 0.1 (−1, −1 when its death was not seen
// on the entity); gold what the game paid the player for it in the kill's tick: the bounty (GOLD reason 13 for a lane
// creep, 14 for a neutral), or for a creep Hand of Midas killed its gold (reason 23) — several kills of one kind in one
// tick share that tick's gold evenly, the remainder to the first; other bonuses (reason 19, 22) are not a kill's;
// unit 0 the hero himself, 1 his illusion, summon or dominated creep. Denies are not rows, nor a neutral a player
// controlled when it died (Infest's host, a dominated creep).
type CreepKillTrack struct {
	Camps [][2]float64   `json:"camps"`
	Rows  []CreepKillRow `json:"rows"`
}

// CreepKillRow is one row of creepKillTrack: [t, slot, kind, camp, x, y, gold, unit].
type CreepKillRow [8]float64

// creepKill is a combat-log kill behind a row: midas Hand of Midas landed it, nd its entry in NeutDeaths (a neutral;
// −1 none), hx, hy the killer's hero cell then (a kill the hero himself landed).
type creepKill struct {
	t       float64
	owner   int
	neutral bool
	name    string
	unit    bool
	midas   bool
	nd      int
	hx, hy  float64
}

// laneDeath is a lane creep's death as its entity shows it: the tick its m_lifeState left alive (on the combat-log
// axis), its exact cell then and its unit name.
type laneDeath struct {
	t    float64
	x, y float64
	name string
}

// recordCreepKill keeps an enemy lane creep or a neutral that player owner's unit killed (a creepKills kill that is
// not a deny).
func (s *ParserState) recordCreepKill(m *dota.CMsgDOTACombatLogEntry, t float64, owner int, attackerName, targetName string) {
	if s.GameStartTime <= 0 || s.Players[owner] == nil {
		return
	}
	k := creepKill{t: t, owner: owner, neutral: isNeutralCreepName(targetName), name: targetName, nd: -1}
	if !k.neutral {
		if rad, ok := buildingIsRadiant(targetName); !ok || rad == s.Players[owner].IsRadiant {
			return
		}
	} else if team := m.GetTargetTeam(); team == 2 || team == 3 {
		return // a neutral a player controls (Infest's host, a dominated creep) is no camp's creep any more
	}
	k.unit = m.GetIsAttackerIllusion() || heroNameToPlayerIndex(attackerName, s) != owner
	k.midas = s.LookupName(m.GetInflictorName()) == "item_hand_of_midas"
	if !k.unit {
		k.hx, k.hy = s.RealPos[owner][0], s.RealPos[owner][1]
	}
	// recordNeutDeath appended this death a moment ago, in the same combat-log entry
	if n := len(s.NeutDeaths); k.neutral && n > 0 && s.NeutDeaths[n-1].t == t && s.NeutDeaths[n-1].owner == owner {
		k.nd = n - 1
	}
	s.CreepKills = append(s.CreepKills, k)
}

// recordLaneDeath keeps a lane creep's death off its entity, at the first update that shows it dying.
func (s *ParserState) recordLaneDeath(e *manta.Entity) {
	cx, ok1 := e.GetUint64("CBodyComponent.m_cellX")
	cy, ok2 := e.GetUint64("CBodyComponent.m_cellY")
	if !ok1 || !ok2 {
		return
	}
	d := laneDeath{t: s.entityActual()}
	f := cellFine(e, cx, cy)
	d.x, d.y = f[0], f[1]
	if ni, ok := e.GetInt32("m_iUnitNameStringTableIndex"); ok && s.Parser != nil {
		d.name, _ = s.Parser.LookupStringByIndex("UnitNames", ni)
	}
	s.LaneDeaths = append(s.LaneDeaths, d)
}

// laneKillDeaths joins each lane-creep kill to its creep's entity death, as campKills does for neutrals: a death from
// a sameTick before the kill to entityDeathLag after it, the same unit name first, then the one nearest the killer's
// hero (a kill the hero landed) — creeps die in the same tick all over the map. Index = CreepKills index, −1 none.
func laneKillDeaths(s *ParserState) []int {
	out := make([]int, len(s.CreepKills))
	type pair struct {
		k, d  int
		score float64
	}
	var pairs []pair
	for ki, k := range s.CreepKills {
		out[ki] = -1
		if k.neutral {
			continue
		}
		lo := sort.Search(len(s.LaneDeaths), func(j int) bool { return s.LaneDeaths[j].t >= k.t-sameTick })
		for j := lo; j < len(s.LaneDeaths) && s.LaneDeaths[j].t <= k.t+entityDeathLag; j++ {
			d := s.LaneDeaths[j]
			score := 50.0
			if !k.unit && (k.hx > 0 || k.hy > 0) {
				score = math.Hypot(k.hx-d.x, k.hy-d.y)
			}
			if d.name != k.name {
				score += 1000
			}
			pairs = append(pairs, pair{ki, j, score + 10*math.Abs(d.t-k.t)})
		}
	}
	sort.SliceStable(pairs, func(a, b int) bool { return pairs[a].score < pairs[b].score })
	used := make([]bool, len(s.LaneDeaths))
	for _, p := range pairs {
		if used[p.d] || out[p.k] >= 0 {
			continue
		}
		used[p.d], out[p.k] = true, p.d
	}
	return out
}

// creepKillTrack builds the match's creepKillTrack; nil when no player killed a creep.
func creepKillTrack(s *ParserState) *CreepKillTrack {
	if len(s.CreepKills) == 0 {
		return nil
	}
	life := map[int]int{} // NeutDeaths index → the SpawnLives creep it killed
	for li, c := range campKills(s) {
		if c.j >= 0 {
			life[c.j] = li
		}
	}
	lane := laneKillDeaths(s)

	// a tick's gold by what paid it: 0 lane bounty, 1 neutral bounty, 2 Hand of Midas
	type key struct {
		player int
		t      float64
		class  int
	}
	class := func(k creepKill) int {
		switch {
		case k.midas:
			return 2
		case k.neutral:
			return 1
		}
		return 0
	}
	paid, kills := map[key]int{}, map[key]int{}
	for c, gs := range [][]goldTick{s.CreepGold, s.NeutGold, s.MidasGold} {
		for _, g := range gs {
			paid[key{g.player, g.t, c}] += g.gold
		}
	}
	for _, k := range s.CreepKills {
		kills[key{k.owner, k.t, class(k)}]++
	}
	// gold of a kind the player killed nothing of in that tick (a Midas'd creep's bounty) goes to his other kills then
	for kk, g := range paid {
		if kills[kk] > 0 {
			continue
		}
		for c := 0; c < 3; c++ {
			if to := (key{kk.player, kk.t, c}); kills[to] > 0 {
				paid[to] += g
				break
			}
		}
	}
	tenth := func(v float64) float64 { return math.Round(v*10) / 10 }
	first := map[key]bool{}
	rows := make([]CreepKillRow, 0, len(s.CreepKills))
	for ki, k := range s.CreepKills {
		kind, camp, x, y, unit := 0.0, -1.0, -1.0, -1.0, 0.0
		if k.neutral {
			kind = 1
			if li, ok := life[k.nd]; ok && k.nd >= 0 {
				l := s.SpawnLives[li]
				camp, x, y = float64(l.camp), tenth(l.kf[0]), tenth(l.kf[1])
			}
		} else if j := lane[ki]; j >= 0 {
			x, y = tenth(s.LaneDeaths[j].x), tenth(s.LaneDeaths[j].y)
		}
		if k.unit {
			unit = 1
		}
		kk := key{k.owner, k.t, class(k)}
		gold := paid[kk] / kills[kk]
		if !first[kk] {
			first[kk] = true
			gold += paid[kk] % kills[kk]
		}
		rows = append(rows, CreepKillRow{tenth(k.t), float64(k.owner), kind, camp, x, y, float64(gold), unit})
	}
	sort.SliceStable(rows, func(a, b int) bool { return rows[a][0] < rows[b][0] })
	camps := make([][2]float64, len(s.CampSpawners))
	copy(camps, s.CampSpawners)
	return &CreepKillTrack{Camps: camps, Rows: rows}
}
