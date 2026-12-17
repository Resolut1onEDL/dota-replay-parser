package main

// v4.20.0: what the objectives part of the dashboard and the founder's fight and item questions need from the replay
// (ResoAI-web specs/2026-12-01-parser-objectives.md): every building's HP over the game, the lane waves past 12:00
// (laneWaveTrack, main.go), healing, illusions' damage and last hits apart from their hero, the neutral item and its
// enhancement over the game (wide.go), glyph presses. All additive; no existing field changes meaning.
//
// Not here: when a hero is visible to the enemy team. The spec's source, m_iTaggedAsVisibleByTeam, is not in the
// hero's networked fields in 7.42 replays (9107641265, 9107983470, 9109105100: absent from the class serializer, no
// other class carries a per-team visibility field), and a vision model of our own would be a guess.

import (
	"math"
	"sort"
	"strings"

	"github.com/dotabuff/manta"
	"github.com/dotabuff/manta/dota"
)

// Building is a tower, barracks or ancient (fort), listed once. Name: its unit name without npc_dota_, the same as
// buildingKills' (goodguys_tower1_bot, badguys_melee_rax_mid, goodguys_fort); a side's two tier-4 towers share
// goodguys_tower4 and differ by cell. X, Y: its cell, as positionTrack's; MaxHP: m_iMaxHealth when first seen.
type Building struct {
	Name  string `json:"name"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
	MaxHP int    `json:"maxHp"`
}

// BuildingHP is a building's HP (m_iHealth) at the end of game second T, written when it changed in that second:
// at most one row per building and second. B: the index in buildings. Before its first row a building stands at
// maxHp; a destroyed building's last row is 0. A dip healed back within the second may repeat the previous HP.
type BuildingHP struct {
	T  int `json:"t"`
	B  int `json:"b"`
	HP int `json:"hp"`
}

// HealSecond is the HP one healer restored to one hero with a named ability or item within one game second
// (combat-log heals). Src: the healer's slot — a summon's heal is its owner's, as heroHealing — else a src* code
// (wide.go); Src == Dst is a self-heal with a named item or ability (Magic Wand, Faerie Fire, Mask of Madness).
// Ill: the heal landed on Dst's illusions, not on the hero (Voodoo Restoration on Phantom Lancer's copies) —
// the combat-log sum counts those too. A supplied final scoreboard can differ from this sum. Heals the log names no ability or
// item for (dota_unknown) are left out: in the replays checked all of them were self-heals and they were 62–86 %
// of all healing logged on heroes; what they are the log does not say, so a hero's full self-healing is not here.
type HealSecond struct {
	T      int    `json:"t"`
	Src    int    `json:"src"`
	Dst    int    `json:"dst"`
	By     string `json:"by"`
	Amount int    `json:"amount"`
	Ill    int    `json:"ill,omitempty"`
}

// IllusionDamageSecond is the damage a player's illusions dealt to one real enemy hero within one game second —
// a part of the player's heroDamage (and of damageSeconds' rows with A = the player). A: the illusions' player
// (whose hero they copy, or who controls another hero's copy). Src: the item or ability that made the illusions the
// player had alive then (item_manta, dark_seer_wall_of_replica, grimstroke_dark_portrait…; "rune" for an illusion
// rune's copies), when they all came from one; empty when the replay does not name it (Phantom Lancer's own copies)
// or copies of several sources were alive.
type IllusionDamageSecond struct {
	T   int    `json:"t"`
	A   int    `json:"a"`
	V   int    `json:"v"`
	D   int    `json:"d"`
	Src string `json:"src,omitempty"`
}

// IllusionKill is a lane creep or a neutral that a player's illusion last-hit (Deny: the player's own lane creep).
// The gold goes to the player; the combat log does not tie a gold entry to the creep, so it is not here — Unit (the
// creep's unit name without npc_dota_) and T price it. A and Src as in IllusionDamageSecond.
type IllusionKill struct {
	T    float64 `json:"t"`
	A    int     `json:"a"`
	Unit string  `json:"unit"`
	Deny bool    `json:"deny,omitempty"`
	Src  string  `json:"src,omitempty"`
}

// GlyphEvent is a team pressing the Glyph of Fortification: Valve's chat announcement, whose playerid_1 is the
// team (2 radiant, 3 dire) — on 9107641265 every one fell on the tick the team's m_fGlyphActiveEndTime moved.
type GlyphEvent struct {
	T    float64 `json:"t"`
	Team string  `json:"team"` // "radiant" or "dire"
}

type buildingTrack struct {
	b   Building
	hp  int
	row int // index of its last row in objTrack.hpRows, -1 none
}

type buildingHPRow struct {
	t   int
	ent int32
	hp  int
}

// healHit and illusionHit carry an exported T: rebasePreHorn moves a pregame stamp only through exported fields.
type healHit struct {
	T             float64
	src, dst, amt int
	by            string
	ill           bool
}

type illusionHit struct {
	T       float64
	a, v, d int
	src     string
}

// illusionTrack is one illusion entity (a hero entity with m_hReplicatingOtherHeroModel set). 7.42 reuses an
// illusion entity: the same entity is a rune's copy, later a Manta copy. Each life starts with a new modifier_illusion
// (its creation time is the life's birth, its duration the life's); the life's source is the modifier made with an
// item or ability in the same tick and for the same duration (modifier_manta, Wall of Replica's, Dark Portrait's),
// else "rune" when modifier_illusion's illusion_label is rune_N. Player -1 and alive false until its entity is seen:
// the modifiers often come before the entity, in the same packet.
type illusionTrack struct {
	player int
	alive  bool
	born   float32 // modifier_illusion's creation time of the current life, 0 none yet
	dur    float32
	src    string
	cands  []illusionCand // the newest modifiers made with an item or ability, at most maxIllusionCands
	noted  float64        // when the track began (for dropping one whose entity never showed)
}

type illusionCand struct {
	created, dur float32
	src          string
}

const maxIllusionCands = 8

// objTrack holds the v4.20.0 raw streams until the output is built.
type objTrack struct {
	buildings  map[int32]*buildingTrack
	hpRows     []buildingHPRow // after the horn only
	Heals      []healHit       // exported, as the next two: they can hold parked pregame stamps
	IllusHits  []illusionHit
	IllusKills []IllusionKill
	Glyphs     []GlyphEvent
	illusions  map[uint32]*illusionTrack // entity handle → illusion
}

func entityHandle(e *manta.Entity) uint32 { return uint32(e.GetIndex()) | uint32(e.GetSerial())<<14 }

func isBuildingClass(cn string) bool {
	return cn == "CDOTA_BaseNPC_Tower" || cn == "CDOTA_BaseNPC_Barracks" || cn == "CDOTA_BaseNPC_Fort"
}

// observeBuilding lists a building the first time it is seen and writes its HP whenever it changes after the horn.
func (s *ParserState) observeBuilding(e *manta.Entity) {
	o := &s.Obj
	if o.buildings == nil {
		o.buildings = make(map[int32]*buildingTrack)
	}
	idx := e.GetIndex()
	hp32, okHP := e.GetInt32("m_iHealth")
	b := o.buildings[idx]
	if b == nil {
		name := ""
		if ni, okN := e.GetInt32("m_iUnitNameStringTableIndex"); okN {
			if un, okS := s.Parser.LookupStringByIndex("UnitNames", ni); okS && strings.HasPrefix(un, "npc_dota_") {
				name = strings.TrimPrefix(un, "npc_dota_")
			}
		}
		if name == "" {
			name = buildingUnitName(s.entityName(e))
		}
		cx, okX := e.GetUint64("CBodyComponent.m_cellX")
		cy, okY := e.GetUint64("CBodyComponent.m_cellY")
		mx, okM := e.GetInt32("m_iMaxHealth")
		if name == "" || !okX || !okY || cx == 0 || cy == 0 || !okM || mx <= 0 || !okHP {
			return
		}
		b = &buildingTrack{b: Building{Name: name, X: int(cx), Y: int(cy), MaxHP: int(mx)}, hp: int(mx), row: -1}
		o.buildings[idx] = b
	}
	if !okHP || int(hp32) == b.hp {
		return
	}
	if s.GameStartTime <= 0 || s.entityActual() < 0 {
		b.hp = int(hp32)
		return
	}
	o.writeHP(b, idx, floorSec(s.entityActual()), int(hp32))
}

// writeHP puts a building's new HP on its row of game second sec: the row it already has for that second, else a new one.
func (o *objTrack) writeHP(b *buildingTrack, ent int32, sec, hp int) {
	b.hp = hp
	if b.row >= 0 && o.hpRows[b.row].t == sec {
		o.hpRows[b.row].hp = hp
		return
	}
	b.row = len(o.hpRows)
	o.hpRows = append(o.hpRows, buildingHPRow{t: sec, ent: ent, hp: hp})
}

// buildingUnitName is a building's unit name without npc_dota_ from its entity name, for replays whose buildings
// carry no m_iUnitNameStringTableIndex (7.41 and older): dota_goodguys_tower1_bot → goodguys_tower1_bot,
// dota_badguys_tower4_top → badguys_tower4, good_rax_melee_mid → goodguys_melee_rax_mid, dota_goodguys_fort →
// goodguys_fort (all 36 buildings of 7.42's 9107641265, where both names are present, map so). "" for other names.
func buildingUnitName(ent string) string {
	if strings.HasPrefix(ent, "good_rax_") || strings.HasPrefix(ent, "bad_rax_") {
		side, rest, _ := strings.Cut(ent, "_rax_")
		kind, lane, ok := strings.Cut(rest, "_")
		if !ok || (kind != "melee" && kind != "range") || (lane != "top" && lane != "mid" && lane != "bot") {
			return ""
		}
		return side + "guys_" + kind + "_rax_" + lane
	}
	name, ok := strings.CutPrefix(ent, "dota_")
	if !ok || !(strings.HasPrefix(name, "goodguys_") || strings.HasPrefix(name, "badguys_")) {
		return ""
	}
	_, what, _ := strings.Cut(name, "_")
	switch {
	case what == "fort":
		return name
	case what == "tower4_top" || what == "tower4_bot":
		return strings.TrimSuffix(strings.TrimSuffix(name, "_top"), "_bot")
	case len(what) == 10 && strings.HasPrefix(what, "tower") && what[5] >= '1' && what[5] <= '3' &&
		(strings.HasSuffix(what, "_top") || strings.HasSuffix(what, "_mid") || strings.HasSuffix(what, "_bot")):
		return name
	}
	return ""
}

// buildingsOut lists the buildings by name and cell and maps the HP rows onto that list, up to the game's last second.
func buildingsOut(bs map[int32]*buildingTrack, rows []buildingHPRow, last int) ([]Building, []BuildingHP) {
	if len(bs) == 0 {
		return nil, nil
	}
	ents := make([]int32, 0, len(bs))
	for idx := range bs {
		ents = append(ents, idx)
	}
	sort.Slice(ents, func(i, j int) bool {
		a, b := bs[ents[i]].b, bs[ents[j]].b
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.X != b.X {
			return a.X < b.X
		}
		return a.Y < b.Y
	})
	pos := make(map[int32]int, len(ents))
	out := make([]Building, len(ents))
	for i, idx := range ents {
		pos[idx], out[i] = i, bs[idx].b
	}
	hp := make([]BuildingHP, 0, len(rows))
	for _, r := range rows {
		if r.t <= last {
			hp = append(hp, BuildingHP{T: r.t, B: pos[r.ent], HP: r.hp})
		}
	}
	sort.SliceStable(hp, func(i, j int) bool {
		if hp[i].T != hp[j].T {
			return hp[i].T < hp[j].T
		}
		return hp[i].B < hp[j].B
	})
	return out, hp
}

// nextWaveSecond is the game second of laneWaveTrack's next row: every second to 12:00 (laneWaveLast), then every
// other second to the end.
func nextWaveSecond(sec int) int {
	if sec < laneWaveLast {
		return sec + 1
	}
	return sec + 2
}

// recordHeal keeps one combat-log heal on a hero or its illusion that names its ability or item.
func (s *ParserState) recordHeal(m *dota.CMsgDOTACombatLogEntry, t float64, attackerName, targetName string, value int) {
	if value <= 0 || !strings.HasPrefix(targetName, "npc_dota_hero_") {
		return
	}
	by := s.LookupName(m.GetInflictorName())
	if by == "" || by == "dota_unknown" {
		return
	}
	dst := heroNameToPlayerIndex(targetName, s)
	if dst < 0 || dst >= 10 {
		return
	}
	src := s.damageOwner(m, attackerName)
	if src < 0 || src >= 10 {
		src = damageSource(attackerName, s)
	}
	s.Obj.Heals = append(s.Obj.Heals, healHit{T: t, src: src, dst: dst, amt: value, by: by, ill: m.GetIsTargetIllusion()})
}

// healSeconds sums the heals per (second, healer, hero, ability), in time order.
func healSeconds(hits []healHit) []HealSecond {
	type key struct {
		t, src, dst int
		by          string
		ill         bool
	}
	sums := make(map[key]int)
	for _, h := range hits {
		sums[key{floorSec(h.T), h.src, h.dst, h.by, h.ill}] += h.amt
	}
	out := make([]HealSecond, 0, len(sums))
	for k, v := range sums {
		ill := 0
		if k.ill {
			ill = 1
		}
		out = append(out, HealSecond{T: k.t, Src: k.src, Dst: k.dst, By: k.by, Amount: v, Ill: ill})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.T != b.T {
			return a.T < b.T
		}
		if a.Dst != b.Dst {
			return a.Dst < b.Dst
		}
		if a.Src != b.Src {
			return a.Src < b.Src
		}
		if a.By != b.By {
			return a.By < b.By
		}
		return a.Ill < b.Ill
	})
	return out
}

func floorSec(t float64) int { return int(math.Floor(t)) }

// observeIllusion follows an illusion entity of a player: alive while m_lifeState is 0.
func (s *ParserState) observeIllusion(e *manta.Entity, player int) {
	il := s.Obj.illusion(entityHandle(e), s.entityActual())
	il.player = player
	ls, ok := e.GetUint64("m_lifeState")
	il.alive = !ok || ls == 0
}

// illusion is the track of an illusion entity, begun if new. Tracks whose entity never showed (the modifiers of
// another unit made in its first packet) are dropped after 5 s once there are many.
func (o *objTrack) illusion(h uint32, now float64) *illusionTrack {
	if o.illusions == nil {
		o.illusions = make(map[uint32]*illusionTrack)
	}
	if il := o.illusions[h]; il != nil {
		return il
	}
	if len(o.illusions) > 512 {
		for k, il := range o.illusions {
			if il.player < 0 && now-il.noted > 5 {
				delete(o.illusions, k)
			}
		}
	}
	il := &illusionTrack{player: -1, noted: now}
	o.illusions[h] = il
	return il
}

// illusionModifier passes an active modifier on a possible illusion to illusionEntry: modifier_illusion, or one
// made with an item or ability for longer than an aura's 0.5 s.
func (s *ParserState) illusionModifier(m *dota.CDOTAModifierBuffTableEntry) {
	if m.GetEntryType() != dota.DOTA_MODIFIER_ENTRY_TYPE_DOTA_MODIFIER_ENTRY_TYPE_ACTIVE {
		return
	}
	h := m.GetParent()
	known := s.Obj.illusions[h] != nil || s.Parser.FindEntityByHandle(uint64(h)) == nil
	if mod, _ := s.Parser.LookupStringByIndex("ModifierNames", m.GetModifierClass()); mod == "modifier_illusion" {
		s.Obj.illusionEntry(h, s.entityActual(), true, m.GetIllusionLabel(), m.GetCreationTime(), m.GetDuration(), "")
		return
	}
	if !known || m.GetAbility() == 0 || m.GetDuration() <= 0.5 {
		return
	}
	ab := s.Parser.FindEntityByHandle(uint64(m.GetAbility()))
	if ab == nil {
		return
	}
	name := s.entityName(ab)
	if name == "" && strings.HasPrefix(ab.GetClassName(), "CDOTA_Item_") {
		name = normalizeEntityItemName(strings.TrimPrefix(ab.GetClassName(), "CDOTA_Item_"))
	}
	if name != "" {
		s.Obj.illusionEntry(h, s.entityActual(), false, "", m.GetCreationTime(), m.GetDuration(), name)
	}
}

// illusionEntry takes one modifier on illusion h: modifier_illusion (isIllusion) begins a life when its creation
// time is new; any other is a candidate source, src its item or ability. The life's source is the candidate made in
// the same tick (one tick is 1/30 s) for the same duration — whichever of the two arrives first.
func (o *objTrack) illusionEntry(h uint32, now float64, isIllusion bool, label string, created, dur float32, src string) {
	il := o.illusion(h, now)
	sameLife := func(c illusionCand) bool {
		return math.Abs(float64(c.created-il.born)) <= 0.04 && math.Abs(float64(c.dur-il.dur)) <= 0.1
	}
	if isIllusion {
		if created == il.born {
			return
		}
		il.born, il.dur, il.src = created, dur, ""
		for i := len(il.cands) - 1; i >= 0; i-- {
			if sameLife(il.cands[i]) {
				il.src = il.cands[i].src
				break
			}
		}
		if il.src == "" && strings.HasPrefix(label, "rune_") {
			il.src = "rune"
		}
		return
	}
	c := illusionCand{created: created, dur: dur, src: src}
	if len(il.cands) == maxIllusionCands {
		il.cands = il.cands[1:]
	}
	il.cands = append(il.cands, c)
	if il.born != 0 && il.src == "" && sameLife(c) {
		il.src = src
	}
}

// illusionSrc is the source of a player's illusions alive now when they all share one, else "".
func (s *ParserState) illusionSrc(player int) string {
	src, n := "", 0
	for _, il := range s.Obj.illusions {
		if il.player != player || !il.alive {
			continue
		}
		if n > 0 && il.src != src {
			return ""
		}
		src, n = il.src, n+1
	}
	return src
}

// recordIllusionDamage keeps an illusion's hit on a real enemy hero, counted as heroDamage counts it.
func (s *ParserState) recordIllusionDamage(m *dota.CMsgDOTACombatLogEntry, t float64, attackerName, targetName string, damage int) {
	if damage <= 0 || !m.GetIsAttackerIllusion() || m.GetIsTargetIllusion() || !strings.HasPrefix(targetName, "npc_dota_hero_") ||
		s.LookupName(m.GetInflictorName()) == "terrorblade_sunder" {
		return
	}
	a := s.damageOwner(m, attackerName)
	v := heroNameToPlayerIndex(targetName, s)
	if a < 0 || a >= 10 || v < 0 || v >= 10 || s.Players[a] == nil || s.Players[v] == nil || s.Players[a].IsRadiant == s.Players[v].IsRadiant {
		return
	}
	s.Obj.IllusHits = append(s.Obj.IllusHits, illusionHit{T: t, a: a, v: v, d: damage, src: s.illusionSrc(a)})
}

// recordIllusionKill keeps a lane creep or a neutral an illusion last-hit.
func (s *ParserState) recordIllusionKill(m *dota.CMsgDOTACombatLogEntry, t float64, attackerName, targetName string) {
	if !m.GetIsAttackerIllusion() || !(isLaneCreepName(targetName) || isNeutralCreepName(targetName)) {
		return
	}
	a := s.damageOwner(m, attackerName)
	if a < 0 || a >= 10 || s.Players[a] == nil {
		return
	}
	k := IllusionKill{T: math.Round(t*10) / 10, A: a, Unit: strings.TrimPrefix(targetName, "npc_dota_"), Src: s.illusionSrc(a)}
	if isRad, ok := buildingIsRadiant(targetName); ok && isLaneCreepName(targetName) && isRad == s.Players[a].IsRadiant {
		k.Deny = true
	}
	s.Obj.IllusKills = append(s.Obj.IllusKills, k)
}

// illusionSeconds sums the illusions' hits per (second, player, hero, source), in time order.
func illusionSeconds(hits []illusionHit) []IllusionDamageSecond {
	type key struct {
		t, a, v int
		src     string
	}
	sums := make(map[key]int)
	for _, h := range hits {
		sums[key{floorSec(h.T), h.a, h.v, h.src}] += h.d
	}
	out := make([]IllusionDamageSecond, 0, len(sums))
	for k, d := range sums {
		out = append(out, IllusionDamageSecond{T: k.t, A: k.a, V: k.v, D: d, Src: k.src})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.T != b.T {
			return a.T < b.T
		}
		if a.A != b.A {
			return a.A < b.A
		}
		if a.V != b.V {
			return a.V < b.V
		}
		return a.Src < b.Src
	})
	return out
}

// glyphTeam maps the glyph announcement's team number to its side, "" for anything else.
func glyphTeam(team int32) string {
	switch team {
	case 2:
		return "radiant"
	case 3:
		return "dire"
	}
	return ""
}
