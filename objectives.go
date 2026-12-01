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
	"slices"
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

// HealSecond is the HP one healer restored to one hero with one ability or item within one game second
// (combat-log heals). Src: the healer's slot — a summon's heal is its owner's, as heroHealing — else a src* code
// (wide.go); Src == Dst is a self-heal (lifesteal, Magic Wand, Faerie Fire). Ill: the heal landed on Dst's
// illusions, not on the hero (Voodoo Restoration on Phantom Lancer's copies) — Valve's heroHealing counts those too:
// it is the sum over allied Dst ≠ Src. Heals the log gives no ability or item for are left out: in the replays
// checked they were all self-heals, a third or more of every hero's healing, origin unknown.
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
// player had alive then (item_manta, grimstroke_dark_portrait…), when they all came from one; empty when the source
// is not in the replay (an illusion rune's copies, Phantom Lancer's own) or several were alive.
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

// illusionTrack is one illusion entity (a hero entity with m_hReplicatingOtherHeroModel set): its player, the
// item or ability that made it (from the modifier its own hero put on it), and whether it is alive.
type illusionTrack struct {
	player int
	src    string
	alive  bool
}

// objTrack holds the v4.20.0 raw streams until the output is built.
type objTrack struct {
	buildings   map[int32]*buildingTrack
	hpRows      []buildingHPRow // after the horn only
	Heals       []healHit       // exported, as the next two: they can hold parked pregame stamps
	IllusHits   []illusionHit
	IllusKills  []IllusionKill
	Glyphs      []GlyphEvent
	illusions   map[uint32]*illusionTrack // entity handle → illusion
	pendingMods map[uint32]pendingMod     // entity handle → a source-naming modifier that came before its entity
	heroHandle  [10]uint32                // each player's real hero entity handle
}

type pendingMod struct {
	t      float64
	src    string
	caster uint32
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
	o := &s.Obj
	if o.illusions == nil {
		o.illusions = make(map[uint32]*illusionTrack)
	}
	h := entityHandle(e)
	il := o.illusions[h]
	if il == nil {
		il = &illusionTrack{player: player}
		o.illusions[h] = il
		if pm, ok := o.pendingMods[h]; ok {
			o.nameIllusion(il, pm.src, pm.caster)
			delete(o.pendingMods, h)
		}
	}
	ls, ok := e.GetUint64("m_lifeState")
	il.alive = !ok || ls == 0
}

// illusionModifier names an illusion's source from a modifier put on it: the first timed one (over 1 s) its player's
// real hero put on it with an item or an ability — Manta Style's modifier_manta, Dark Portrait's. A buff an ally
// casts on it, or an aura, has another caster or no duration. Copies with no such modifier stay without a source:
// an illusion rune's (its modifier_rune_illusion sits on the hero), Phantom Lancer's own. The modifier often arrives
// before the illusion's entity (same packet): it waits for it in pendingMods.
func (s *ParserState) illusionModifier(m *dota.CDOTAModifierBuffTableEntry) {
	if m.GetEntryType() != dota.DOTA_MODIFIER_ENTRY_TYPE_DOTA_MODIFIER_ENTRY_TYPE_ACTIVE {
		return
	}
	src, caster := s.modifierSource(m)
	if src == "" {
		return
	}
	o := &s.Obj
	h := m.GetParent()
	if il := o.illusions[h]; il != nil {
		o.nameIllusion(il, src, caster)
		return
	}
	if s.Parser.FindEntityByHandle(uint64(h)) != nil {
		return // an entity already seen that is no illusion
	}
	if o.pendingMods == nil {
		o.pendingMods = make(map[uint32]pendingMod)
	}
	t := s.entityActual()
	if len(o.pendingMods) > 256 {
		for k, pm := range o.pendingMods {
			if t-pm.t > 5 {
				delete(o.pendingMods, k)
			}
		}
	}
	if _, have := o.pendingMods[h]; !have {
		o.pendingMods[h] = pendingMod{t: t, src: src, caster: caster}
	}
}

// modifierSource is the item or ability of a timed modifier a player's hero put on, and that hero; "" for any other.
func (s *ParserState) modifierSource(m *dota.CDOTAModifierBuffTableEntry) (string, uint32) {
	if m.GetDuration() <= 1 || m.GetCaster() == 0 || !slices.Contains(s.Obj.heroHandle[:], m.GetCaster()) {
		return "", 0
	}
	ab := s.Parser.FindEntityByHandle(uint64(m.GetAbility()))
	if ab == nil {
		return "", 0
	}
	name := s.entityName(ab)
	if name == "" && strings.HasPrefix(ab.GetClassName(), "CDOTA_Item_") {
		name = normalizeEntityItemName(strings.TrimPrefix(ab.GetClassName(), "CDOTA_Item_"))
	}
	return name, m.GetCaster()
}

// nameIllusion sets an illusion's source once, from a modifier its own player's hero put on.
func (o *objTrack) nameIllusion(il *illusionTrack, src string, caster uint32) {
	if il.src == "" && il.player >= 0 && il.player < 10 && caster != 0 && caster == o.heroHandle[il.player] {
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
	k := IllusionKill{T: t, A: a, Unit: strings.TrimPrefix(targetName, "npc_dota_"), Src: s.illusionSrc(a)}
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
