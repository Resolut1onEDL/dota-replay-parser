package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/dotabuff/manta"
	"github.com/dotabuff/manta/dota"
)

// parserVersion is the single source of truth for the output-contract
// version: it goes into every JSON (parserVersion field), is printed by
// `parser --version` for distribution tooling (parse-service /healthz,
// companion/uploader bin verification, scripts/release-sync.sh), and must
// match the release tag (vX.Y.Z) that ships the binaries.
const parserVersion = "4.21.1"

// ============= TYPES (Stratz-compatible + extras) =============

type ItemPurchase struct {
	ItemID   int     `json:"itemId"`
	Time     float64 `json:"time"`
	ItemName string  `json:"itemName,omitempty"`
}

// TPState is one change point of a player's teleport (v4.16.0): from T until the next row's T the hero held
// Charges Town Portal Scrolls in the TP slot, and the teleport cooldown ran until CDEnd. A row is written only
// when something changes — a scroll arrives or is spent, a cooldown starts (or is reset early), Boots of Travel
// go on or off; the first row is at the horn, the last state lasts to the game's end.
//
// The cooldown is the engine's own (the scroll's m_fCooldown), so Octarine Core, talents, Spell Prism, neutral
// items and Boots of Travel are already in it. Boots of Travel keep the scroll in the TP slot and never spend it
// (Charges stays ≥ 1); their teleport is the scroll's, on a 40 s cooldown. After the last scroll is spent the
// scroll is gone, and CDEnd keeps the end read at that use, so a new scroll bought before it would still wait.
// Times are game seconds on the combat-log axis, like deathEvents. Seconds with no teleport ready that the
// cooldown does not excuse: alive, Charges == 0 and t ≥ CDEnd.
type TPState struct {
	T       float64 `json:"t"`
	Charges int     `json:"charges"`
	CDEnd   float64 `json:"cdEnd,omitempty"`  // omitted: no cooldown running at T
	Travel  int     `json:"travel,omitempty"` // Boots of Travel in the main slots: 1, or 2 for level 2
}

// CooldownStart is a cooldown starting on one of the hero's abilities (slots 0–5) or items (main slots and the
// neutral slot), read off the entity (v4.17.0): t = when it was seen, end = when it is ready again (game clock,
// combat-log axis). A cooldown cut short (Refresher Orb) is a row with end = t. Ready at x = no row with t ≤ x < end.
type CooldownStart struct {
	T    float64 `json:"t"`
	Name string  `json:"name"`
	End  float64 `json:"end"`
}

type WardEvent struct {
	Time      float64 `json:"time"`
	Type      int     `json:"type"` // 0 = observer, 1 = sentry
	PositionX float64 `json:"positionX,omitempty"`
	PositionY float64 `json:"positionY,omitempty"`
	PlayerID  int     `json:"playerId,omitempty"`
	// v4.3.0: ward lifecycle from entity create→delete. EndTime/Duration absent
	// (omitempty) when the ward was still alive at game end.
	EndTime  float64 `json:"endTime,omitempty"`
	Duration float64 `json:"durationSeconds,omitempty"`
	// v4.7.0: destroyed by the enemy (deward) vs natural expiry — a combat-log
	// ward DEATH of the same ward type within 2s of the entity deletion claims
	// it. Expired and still-alive wards keep the zero value.
	Killed bool `json:"killed,omitempty"`
}

// v4.3.0: in-flight ward, для расчёта длительности на удалении сущности.
type activeWard struct {
	playerIdx int
	sliceIdx  int // индекс в Players[playerIdx].Wards
	start     float64
}

type RuneEvent struct {
	Time     float64 `json:"time"`
	RuneType int     `json:"rune"` // 0=DD, 1=Haste, 2=Illusion, 3=Invis, 4=Regen, 5=Bounty, 6=Arcane, 7=Water, 9=Shield
	Action   int     `json:"action"` // 0 = spawned, 1 = pickup
}

type RoshanEvent struct {
	Time   float64 `json:"time"`
	Killer int     `json:"killer,omitempty"`
	Team   string  `json:"team"` // "radiant" or "dire"
}

// v4.4.1: who picked up the Aegis (no omitempty on PlayerIdx — slot 0 is real).
// Source: chat events, NOT the combat log — AEGIS_TAKEN (type 30) never occurs
// in real demos (verified on multiple replays); Valve announces pickups via
// CHAT_MESSAGE_AEGIS / _AEGIS_STOLEN / _DENIED_AEGIS, which also hands us the
// steal classification for free.
type AegisEvent struct {
	Time      float64 `json:"time"`
	PlayerIdx int     `json:"playerIdx"`
	Event     string  `json:"event"` // "taken" | "stolen" | "denied"
}

// v4.11.0: a Tormentor killed — Valve's own announcement (CHAT_MESSAGE_MINIBOSS_KILL), as the aegis and the runes:
// the killing team in its value (2 radiant, 3 dire), the hero behind the last hit in playerid_1. No omitempty on
// Killer: slot 0 is real, -1 = no hero.
type TormentorEvent struct {
	Time   float64 `json:"time"`
	Team   string  `json:"team"` // "radiant" | "dire"
	Killer int     `json:"killer"`
}

// v4.12.0: a camp ban — an empty neutral camp that did not spawn at a minute mark (the game skips a spawn while a unit
// stands in the camp's box). Read from the camps themselves: no neutral alive there at the mark and none appearing
// with it. The blocker is the player's unit nearest to the spawner then — his hero, an illusion, a summon (Nature's
// Prophet's treants, Lone Druid's bear, a dominated creep), a courier or a ward; Player -1 / By "" when no player's
// unit stood within reach. Dist: cells from the spawner to that unit. Two units equally near in cells (v4.16.1): the
// one nearer by its exact position; a ward loses a tie to a unit.
type SpawnBlock struct {
	Time     float64 `json:"time"`
	CampX    float64 `json:"campX"`
	CampY    float64 `json:"campY"`
	CampTier string  `json:"campTier,omitempty"`
	Player   int     `json:"player"`
	By       string  `json:"by"`
	Dist     float64 `json:"dist"`
}

// tormentorKill reads one CHAT_MESSAGE_MINIBOSS_KILL; team is "" when the value is neither team.
func tormentorKill(t float64, value, playerID int32) TormentorEvent {
	team := ""
	switch value {
	case 2:
		team = "radiant"
	case 3:
		team = "dire"
	}
	killer := -1
	if playerID >= 0 && playerID < 10 {
		killer = int(playerID)
	}
	return TormentorEvent{Time: t, Team: team, Killer: killer}
}

type BuildingEvent struct {
	Time         float64 `json:"time"`
	Building     string  `json:"building"`
	IsRadiant    bool    `json:"isRadiant"` // which team's building
	Killer       string  `json:"killer,omitempty"`
	KillerPlayer int     `json:"killerPlayer,omitempty"`
}

type BuybackEvent struct {
	Time     float64 `json:"time"`
	PlayerID int     `json:"playerId"`
	GoldCost int     `json:"goldCost,omitempty"`
}

type TeamfightDeath struct {
	Time      float64 `json:"time"`
	PlayerID  int     `json:"playerId"`
	IsRadiant bool    `json:"isRadiant"`
	Killer    int     `json:"killer"`
}

type Teamfight struct {
	StartTime     float64          `json:"startTime"`
	EndTime       float64          `json:"endTime"`
	Duration      float64          `json:"duration"`
	RadiantDeaths int              `json:"radiantDeaths"`
	DireDeaths    int              `json:"direDeaths"`
	Winner        string           `json:"winner"` // "radiant", "dire", "even"
	Deaths        []TeamfightDeath `json:"deaths"`
}

type KillEvent struct {
	Time       float64 `json:"time"`
	Target     int     `json:"target"`
	TargetName string  `json:"targetName,omitempty"`
	PositionX  float64 `json:"positionX,omitempty"`
	PositionY  float64 `json:"positionY,omitempty"`
	// v4.10.0: the victim came back (Aegis, Wraith King's Reincarnation) — Valve's scoreboard counts no kill
	Reincarnated bool `json:"reincarnated,omitempty"`
}

type DeathEvent struct {
	Time            float64 `json:"time"`
	Killer          int     `json:"killer,omitempty"`
	KillerName      string  `json:"killerName,omitempty"`
	Assists         []int   `json:"assist,omitempty"`
	PositionX       float64 `json:"positionX,omitempty"`
	PositionY       float64 `json:"positionY,omitempty"`
	GoldLost        int     `json:"goldLost,omitempty"`
	TimeDead        int     `json:"timeDead,omitempty"`
	IsSmoke         bool    `json:"isSmoke,omitempty"`
	IsGank          bool    `json:"isGank,omitempty"`
	// v4.6.0: measured dead span for this death from m_lifeState (covers
	// aegis/buyback/game-end truncation, unlike the static TimeDead table).
	// Absent = span not observed (e.g. illusion-death noise).
	DeadDurationSec float64 `json:"deadDurationSec,omitempty"`
	NetworthAtDeath int     `json:"networthAtDeath,omitempty"`
	HadTP           bool    `json:"hadTP,omitempty"`
	NearbyAllies    []int   `json:"nearbyAllies,omitempty"`
	NearbyEnemies   []int   `json:"nearbyEnemies,omitempty"`
	// v4.10.0: the hero came back (Aegis, Wraith King's Reincarnation) — Valve's scoreboard counts no death
	Reincarnated bool `json:"reincarnated,omitempty"`
}

type AssistEvent struct {
	Time   float64 `json:"time"`
	Target int     `json:"target"` // player index of the killed hero
}

type DamageReceivedReport struct {
	PhysicalDamage int `json:"physicalDamage"`
	MagicalDamage  int `json:"magicalDamage"`
	PureDamage     int `json:"pureDamage"`
}

type ItemUsed struct {
	ItemName string `json:"itemName"`
	ItemID   int    `json:"itemId,omitempty"`
	Count    int    `json:"count"`
}

type CampStack struct {
	Time       float64 `json:"time"`
	StackCount int     `json:"stackCount"`
}

// Position sampling for zone analysis (every minute)
type PositionSamplePlayer struct {
	Idx int     `json:"idx"`
	X   float64 `json:"x"`
	Y   float64 `json:"y"`
}

type PositionSample struct {
	Minute  int                    `json:"minute"`
	Players []PositionSamplePlayer `json:"players"`
}

// v4.13.0: the ten heroes' positions once per game second, the whole game (positionSamples keep their minute rows).
// T: the game second on the combat-log axis (0 = horn), every second from 0 to the end. P: x,y of slots 0-9 in turn,
// in positionSamples' cells (CBodyComponent.m_cellX/Y, real heroes only); -1,-1 while the hero is dead (from the dying
// state on) or not seen yet.
type PositionTrackRow struct {
	T int   `json:"t"`
	P []int `json:"p"`
}

// v4.15.0: the lane waves, every game second from the horn to 12:00 (or the end), as they stood at its first tick;
// v4.20.0: then every other game second (722, 724, …) to the end.
// W: for each lane in turn — top, mid, bot (the lane a creep spawned for) — the radiant wave's front creep x, y and its
// live creeps, then the dire wave's front x, y and its creeps: 18 numbers. The front is the creep furthest towards the
// enemy base (radiant: the largest x+y, dire: the smallest — both run monotonically along every lane); x, y -1 when the
// side has no live creep on that lane. Cells as positionTrack's. Where the two fronts touch, the waves meet.
type LaneWaveRow struct {
	T int   `json:"t"`
	W []int `json:"w"`
}

// v4.15.0: a tower's cell (CDOTA_BaseNPC_Tower), seen once. Name: the entity name, dota_goodguys_tower1_bot — buildingKills
// carries the unit name of the same tower, npc_dota_goodguys_tower1_bot.
type TowerCell struct {
	Name string `json:"name"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
}

// v4.15.0: the game second a hero reached a level (m_vecPlayerTeamData m_iLevel; level 2 on — level 1 is the start).
type LevelUp struct {
	Level int     `json:"level"`
	Time  float64 `json:"time"`
}

// Creep kill breakdown by phase and source
type CreepKillPhases struct {
	LaneCreepsPre10    int `json:"laneCreepsPre10"`
	LaneCreeps10to25   int `json:"laneCreeps10to25"`
	LaneCreeps25Plus   int `json:"laneCreeps25Plus"`
	JungleCreepsPre10  int `json:"jungleCreepsPre10"`
	JungleCreeps10to25 int `json:"jungleCreeps10to25"`
	JungleCreeps25Plus int `json:"jungleCreeps25Plus"`
	TotalLaneCreeps    int `json:"totalLaneCreeps"`
	TotalJungleCreeps  int `json:"totalJungleCreeps"`
}

type AbilityCast struct {
	AbilityID   int    `json:"abilityId"`
	AbilityName string `json:"abilityName,omitempty"`
	Count       int    `json:"count"`
}

// v4.4.0: timestamped cast/usage timelines — the raw data for "moments"
// detection (clutch escapes, teamfight ults, stolen-spell plays). The old
// count-only reports stay for back-compat.
type AbilityCastEvent struct {
	Time       float64 `json:"time"`
	Ability    string  `json:"ability"`
	IsUltimate bool    `json:"isUltimate,omitempty"`
	IsStolen   bool    `json:"isStolen,omitempty"`
	TargetSelf bool    `json:"targetSelf,omitempty"`
	// Short hero name (no npc_dota_hero_ prefix) when unit-targeted on a hero.
	TargetHero string `json:"targetHero,omitempty"`
}

type ItemCastEvent struct {
	Time float64 `json:"time"`
	Item string  `json:"item"`
	// Unit-target info when the item was cast on a hero (Force/Glimmer/Eul…)
	TargetSelf bool   `json:"targetSelf,omitempty"`
	TargetHero string `json:"targetHero,omitempty"`
}

// Emitted when a hero-vs-hero hit leaves the target at ≤20% max HP (illusions
// excluded), at most one event per 5s window. HpPct is AFTER the hit.
type NearDeathEvent struct {
	Time     float64 `json:"time"`
	HpPct    int     `json:"hpPct"`
	Attacker string  `json:"attacker,omitempty"`
}

type SkillLevelUp struct {
	Time        float64 `json:"time"`
	AbilityName string  `json:"abilityName"`
	Level       int     `json:"level"`     // ability level after this point (1,2,3,4)
	HeroLevel   int     `json:"heroLevel"` // hero level when this was skilled
}

// AbilityEntityInfo tracks a single ability entity for skill build detection
type AbilityEntityInfo struct {
	Name  string
	Level int
}

// skillAbility is an ability entity seen in a player's REAL hero's
// m_vecAbilities (not an illusion's, not a stolen spell): only its in-place
// level rises are skill points.
type skillAbility struct {
	Player int
	Name   string
	Level  int
}

// Talent is a chosen hero talent — a special_bonus_* ability on the hero
// entity with ability level >= 1, snapshotted at the end of the replay.
// Level is the talent tier (10/15/20/25) when derivable, 0 (omitted) otherwise.
type Talent struct {
	Level int    `json:"level,omitempty"`
	Name  string `json:"name"`
}

type DamageTarget struct {
	Target         int `json:"target"`
	PhysicalDamage int `json:"physicalDamage"`
	MagicalDamage  int `json:"magicalDamage"`
	PureDamage     int `json:"pureDamage"`
}

// EXTRA: Vision/stealth metrics
type VisionExposure struct {
	SmokeUsageCount int `json:"smokeUsageCount"` // Times used smoke of deceit
	// v4.3.0: сколько вражеских вардов (obs+sentry) снёс этот игрок (deward).
	// Истечение варда (attacker == target) не считается.
	WardsDewarded int `json:"wardsDewarded"`
}

// SmokeEvent — match-level: группа игроков одной команды одновременно
// (≥4 в окне 1.5s) получила modifier_smoke_of_deceit. Outcome считается за
// 60s после начала smoke: kills/deaths участников, towers сошедшие на этой
// стороне, runes подобранные участниками.
type SmokeEvent struct {
	GameTime     float64      `json:"gameTime"`     // sec since horn
	Participants []int        `json:"participants"` // player indices 0-9
	IsRadiant    bool         `json:"isRadiant"`    // which side smoked
	Outcome      SmokeOutcome `json:"outcome"`
	// v4.7.0: spatial story — activation point (participants' centroid), when
	// the LAST participant lost the buff, and each participant's walk. Built
	// from the illusion-filtered PosHistory + modifier_smoke_of_deceit
	// MODIFIER_REMOVE events; absent on demos without position data.
	X       float64      `json:"x,omitempty"` // cells (~64..192)
	Y       float64      `json:"y,omitempty"`
	EndTime float64      `json:"endTime,omitempty"`
	Routes  []SmokeRoute `json:"routes,omitempty"`
}

// SmokeRoute — one participant's path while smoked. Expiry, proximity reveal
// and death all arrive as the same MODIFIER_REMOVE, so EndTime is "the buff
// ended", not "the smoke was broken" — the web layer tells those apart by
// context (a death at the same second, elapsed ≈ full duration, etc).
type SmokeRoute struct {
	Idx     int         `json:"idx"`               // player index 0-9
	Path    []PathPoint `json:"path,omitempty"`    // ≥1.8s apart, from 15s before activation to buff end
	EndTime float64     `json:"endTime,omitempty"` // absent when no REMOVE landed in the window
	EndX    float64     `json:"endX,omitempty"`    // hero cell at buff end
	EndY    float64     `json:"endY,omitempty"`
}

type PathPoint struct {
	T float64 `json:"t"` // game-clock sec
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

type SmokeOutcome struct {
	KillsWithin60s  int `json:"killsWithin60s"`  // kills BY smokers
	DeathsWithin60s int `json:"deathsWithin60s"` // deaths OF smokers
	TowersWithin60s int `json:"towersWithin60s"` // enemy towers down by smokers' side
	RunesWithin60s  int `json:"runesWithin60s"`  // runes picked by smokers
}

// Rune pickup summary per player
type RuneSummary struct {
	Total        int `json:"total"`                  // all rune pickups
	PowerRunes   int `json:"powerRunes"`             // DD, Haste, Invis, Regen, Arcane, Shield, Illusion
	BountyRunes  int `json:"bountyRunes"`            // bounty rune pickups
	WaterRunes   int `json:"waterRunes"`             // water rune pickups
	// Type 8 in current patches — exact identity unverified (wisdom rune
	// was removed in 7.34+). Could be Lotus pickup or something else.
	// Tracked here as opaque "type 8" for parity with OpenDota's `runes` map.
	Rune8        int `json:"rune8,omitempty"`
	// Breakdown by type
	DoubleDamage int `json:"doubleDamage,omitempty"` // type 0
	Haste        int `json:"haste,omitempty"`        // type 1
	Illusion     int `json:"illusion,omitempty"`     // type 2
	Invis        int `json:"invisibility,omitempty"` // type 3
	Regen        int `json:"regeneration,omitempty"` // type 4
	Arcane       int `json:"arcane,omitempty"`       // type 6
	Shield       int `json:"shield,omitempty"`       // type 9
}

// v4.6.0: creep pull — the player walks his OWN lane wave into a neutral
// camp. Detected from lane-creep<->neutral combat-log deaths clustered in
// time, camp-located via neutral entity deletions (corpse removal lags the
// death by ~7.5s), attributed to the nearest same-side hero at the camp.
type PullEvent struct {
	Time       float64 `json:"time"`
	CampX      float64 `json:"campX"`
	CampY      float64 `json:"campY"`
	CreepsDied int     `json:"creepsDied"` // engaged-wave lane creeps that died to neutrals in this pull
	// v4.6.0: pull direction. False (default) — the player walked his OWN
	// wave into the camp. True — neutrals were dragged onto the ENEMY wave
	// (aggressive stack-pull, e.g. Io 4:23 in 8922693443).
	OntoEnemyWave bool `json:"ontoEnemyWave,omitempty"`
}

// v4.6.0: camp stack event — one per m_iCampsStacked increment (the same
// authoritative team-data counter behind campsStacked), located at the camp
// nearest to the stacker at the increment moment. CampTier is the empirical
// per-demo classification of that camp (small/medium/large/ancient) voted by
// pack-leader species seen in hero->neutral combat there; "" = not enough
// evidence.
type StackEvent struct {
	Time     float64 `json:"time"`
	CampX    float64 `json:"campX"`
	CampY    float64 `json:"campY"`
	CampTier string  `json:"campTier,omitempty"`
	// v4.13.0: who cleared the stack (stackOutcomes). Its creeps: the camp's creeps awake at the stack and still
	// alive, less those an earlier stack of the same camp already holds. ClearedBy: the player whose units (hero,
	// illusions, summons) killed the most of them; -1 when no player's unit killed any (never cleared, dominated) or
	// units of no player (lane creeps of a pull) killed more of them than he did — no omitempty, slot 0 is real.
	// ClearedAt: his first kill of them; ClearedCreeps, ClearedGold: how many he killed and the gold Valve paid him
	// for them (the neutral-kill gold of those ticks). All three absent when ClearedBy is -1.
	ClearedBy     int     `json:"clearedBy"`
	ClearedAt     float64 `json:"clearedAt,omitempty"`
	ClearedCreeps int     `json:"clearedCreeps,omitempty"`
	ClearedGold   int     `json:"clearedGold,omitempty"`
}

// v4.13.0: a ward this player destroyed — one per visionStats.wardsDewarded, the same combat-log deaths. Gold: the
// bounty Valve announced for it (CHAT_MESSAGE_OBSERVER_WARD_KILLED / _SENTRY_WARD_KILLED; the patch of 2026-10 pays
// for observers only, a sentry is 0); GoldTo: the slot it was paid to — Valve pays some to another hero of the
// killer's team — and -1 when no announcement or bounty gold was found (no omitempty, slot 0 is real). Denied: a ward
// of his own team (the combat log's attacker and target teams match) — wardsDewarded counts it too; no bounty.
type DewardEvent struct {
	Time     float64 `json:"time"`
	WardType string  `json:"wardType"` // "observer" | "sentry"
	Gold     int     `json:"gold"`
	GoldTo   int     `json:"goldTo"`
	Denied   bool    `json:"denied,omitempty"`
}

// v4.6.0: laning camp-block war entry (0:00-12:00). Method "ward" — an
// observer/sentry placed inside the spawn box (radius ~9 cells around the
// spawner): blocked from From until To (ward death; omitted when the ward
// outlived the laning window). Method "body" — a hero stood in the spawn box
// at a minute tick while the camp was empty and not ward-blocked: an
// instant block of that one spawn (From == To).
type CampBlock struct {
	CampX    float64 `json:"campX"`
	CampY    float64 `json:"campY"`
	Method   string  `json:"method"`             // "ward" | "body"
	WardType string  `json:"wardType,omitempty"` // "observer" | "sentry" for method=ward
	Player   int     `json:"player"`
	From     float64 `json:"from"`
	To       float64 `json:"to,omitempty"`
}

// v4.6.0: laning stun chain — 2+ disables on one enemy hero from DIFFERENT
// allies where the next lands before the previous control ends (+0.5s
// grace). Overlapped seconds are burned control (bad combo).
type StunComboEvent struct {
	Time       float64  `json:"time"`
	TargetHero string   `json:"targetHero"`
	Abilities  []string `json:"abilities"`
	Partners   []string `json:"partners"`
}

// v4.6.0: highground entry — an episode on the ENEMY base plateau, from
// zone entry to exit/death (re-entries within 10s merge). Outcome fields
// are counted over [entry, exit+10s].
type HgEntry struct {
	Time           float64 `json:"time"`
	DurationSec    float64 `json:"durationSec"`
	AlliesNearby   []int   `json:"alliesNearby,omitempty"` // allies in zone or ≤30 cells at entry
	Died           bool    `json:"died,omitempty"`
	Kills          int     `json:"kills"`
	BuildingDamage int     `json:"buildingDamage"`
}

// EXTRA: Lane stats
type LaneStats struct {
	Lane              string  `json:"lane"` // "safe", "mid", "off", "jungle"
	LanePartner       int     `json:"lanePartner,omitempty"`
	// v4.14.0: the lane is the one he started in, then he roamed the map
	// (his minutes 2–6 stood no lane). Absent = he stood his lane.
	Roamed            bool    `json:"roamed,omitempty"`
	LaneCreepKills    int     `json:"laneCreepKills"`
	LaneCreepDenies   int     `json:"laneCreepDenies"`
	ReaggroCount      int     `json:"reaggroCount"` // v4.4.4: ЧЕСТНОЕ реагро (attack-ордер без урона)
	LaneHarassCount   int     `json:"laneHarassCount"` // долетевший физурон по героям (бывший «reaggroCount»)
	DeathsPreTen      int     `json:"deathsPreTen"`
	LaneDamageTakenPre5 int   `json:"laneDamageTakenPre5"` // EXTRA: enemy-hero dmg taken before 5:00
	KillsPreTen       int     `json:"killsPreTen"`
	AssistsPreTen     int     `json:"assistsPreTen"`
	GPMAtTen          int     `json:"gpmAtTen"`
	XPMAtTen          int     `json:"xpmAtTen"`
	NetWorthAtTen     int     `json:"networthAtTen"`
	LevelAtTen        int     `json:"levelAtTen"`

	// v4.6.0. Zero pulls/combos is a fact, not missing data — counters have
	// no omitempty (CampsStacked precedent); event arrays are omitempty.
	PullsCount           int              `json:"pullsCount"`
	PullEvents           []PullEvent      `json:"pullEvents,omitempty"`
	StunComboCount       int              `json:"stunComboCount"`
	StunOverlapWastedSec float64          `json:"stunOverlapWastedSec"`
	StunComboEvents      []StunComboEvent `json:"stunComboEvents,omitempty"`
	// v4.6.0: allied lane creeps on THIS player's lane killed by neutrals
	// during 0:00-12:00 — the XP the lane lost to enemy pulls (and gave up
	// to its own). Zero is a fact — no omitempty.
	LaneCreepsLostToNeutrals int `json:"laneCreepsLostToNeutrals"`
}

type PlayerStats struct {
	// Per-minute arrays (Stratz format)
	GoldPerMinute       []int `json:"goldPerMinute,omitempty"`
	ExperiencePerMinute []int `json:"experiencePerMinute,omitempty"`
	LastHitsPerMinute   []int `json:"lastHitsPerMinute,omitempty"`
	DeniesPerMinute     []int `json:"deniesPerMinute,omitempty"`
	NetworthPerMinute   []int `json:"networthPerMinute,omitempty"`
	Level               []int `json:"level,omitempty"`
	
	// Events
	KillEvents    []KillEvent    `json:"killEvents,omitempty"`
	DeathEvents   []DeathEvent   `json:"deathEvents,omitempty"`
	AssistEvents  []AssistEvent  `json:"assistEvents,omitempty"`
	Runes         []RuneEvent    `json:"runes,omitempty"`
	Wards         []WardEvent    `json:"wards,omitempty"`
	ItemPurchases []ItemPurchase `json:"itemPurchases,omitempty"`

	// Timestamped timelines (v4.4.0)
	AbilityCastEvents []AbilityCastEvent `json:"abilityCastEvents,omitempty"`
	ItemCastEvents    []ItemCastEvent    `json:"itemCastEvents,omitempty"`
	NearDeathEvents   []NearDeathEvent   `json:"nearDeathEvents,omitempty"`

	// Reports
	AbilityCastReport    []AbilityCast        `json:"abilityCastReport,omitempty"`
	HeroDamageReport     []DamageTarget       `json:"heroDamageReport,omitempty"`
	DamageReceivedReport *DamageReceivedReport `json:"damageReceivedReport,omitempty"`
	StunDurationDealt    float64              `json:"stunDurationDealt,omitempty"`
	SkillBuild           []SkillLevelUp       `json:"skillBuild,omitempty"`
	LevelTimes           []LevelUp            `json:"levelTimes,omitempty"` // v4.15.0
	ItemUsed             []ItemUsed           `json:"itemUsed,omitempty"`
	CampStacks           []CampStack          `json:"campStack,omitempty"`
	CampsStacked         int                  `json:"campsStacked"`
	CreepsStacked        int                  `json:"creepsStacked"`

	// EXTRA metrics
	VisionStats VisionExposure `json:"visionStats"`
	LaneStats   LaneStats      `json:"laneStats"`
	RuneStats   RuneSummary    `json:"runeStats"`

	// General stats
	TPCount    int             `json:"tpCount,omitempty"`
	TPTimeline []TPState       `json:"tpTimeline,omitempty"` // v4.16.0
	Cooldowns  []CooldownStart `json:"cooldowns,omitempty"`  // v4.17.0
	CreepKills CreepKillPhases `json:"creepKills"`

	// v4.6.0: enemy-base highground entries (whole game, not just laning).
	HgEntries      []HgEntry `json:"hgEntries,omitempty"`
	HgEntriesCount int       `json:"hgEntriesCount"`
	HgDeaths       int       `json:"hgDeaths"`

	// v4.6.0: per-increment stack events (see StackEvent) and measured total
	// dead time (sum of m_lifeState==dead spans; the per-death table value in
	// deathEvents[].timeDead ignores aegis, buyback and game end — this one
	// does not).
	StackEvents      []StackEvent `json:"stackEvents,omitempty"`
	TotalDeadTimeSec float64      `json:"totalDeadTimeSec"`

	// v4.13.0: the wards this player destroyed, one per visionStats.wardsDewarded (see DewardEvent).
	DewardEvents []DewardEvent `json:"dewardEvents,omitempty"`

	// v4.9.0 wide export (wide.go): HP/mana per second and items arriving on the hero.
	Vitals    *Vitals    `json:"vitals,omitempty"`
	ItemGains []ItemGain `json:"itemGains,omitempty"`
	Inventory []InvRow   `json:"inventory,omitempty"` // v4.17.0
	NeutralTimeline []NeutralRow `json:"neutralTimeline,omitempty"` // v4.20.0: neutral item and its enhancement
}

type Player struct {
	SteamAccountID      int64        `json:"steamAccountId"`
	HeroID              int          `json:"heroId"`
	HeroName            string       `json:"heroName,omitempty"`
	IsRadiant           bool         `json:"isRadiant"`
	IsVictory           bool         `json:"isVictory"`
	Kills               int          `json:"kills"`
	Deaths              int          `json:"deaths"`
	Assists             int          `json:"assists"`
	Networth            int          `json:"networth"`
	GoldPerMinute       int          `json:"goldPerMinute"`
	ExperiencePerMinute int          `json:"experiencePerMinute"`
	NumLastHits         int          `json:"numLastHits"`
	NumDenies           int          `json:"numDenies"`
	Level               int          `json:"level"`
	HeroDamage          int          `json:"heroDamage"`
	TowerDamage         int          `json:"towerDamage"`
	HeroHealing         int          `json:"heroHealing"`
	HeroHealingSource   string       `json:"heroHealingSource,omitempty"`
	Lane                int          `json:"lane"`     // 1=safe, 2=mid, 3=off, 4=jungle
	Role                int          `json:"role"`     // 0=core, 1=support
	Position            int          `json:"position"` // 1-5
	
	// Final items (IDs)
	Item0ID    int `json:"item0Id,omitempty"`
	Item1ID    int `json:"item1Id,omitempty"`
	Item2ID    int `json:"item2Id,omitempty"`
	Item3ID    int `json:"item3Id,omitempty"`
	Item4ID    int `json:"item4Id,omitempty"`
	Item5ID    int `json:"item5Id,omitempty"`
	Backpack0  int `json:"backpack0Id,omitempty"`
	Backpack1  int `json:"backpack1Id,omitempty"`
	Backpack2  int `json:"backpack2Id,omitempty"`
	Neutral0ID int `json:"neutral0Id,omitempty"`
	
	// Final items (names)
	Item0Name    string `json:"item0Name,omitempty"`
	Item1Name    string `json:"item1Name,omitempty"`
	Item2Name    string `json:"item2Name,omitempty"`
	Item3Name    string `json:"item3Name,omitempty"`
	Item4Name    string `json:"item4Name,omitempty"`
	Item5Name    string `json:"item5Name,omitempty"`
	NeutralName  string `json:"neutralName,omitempty"`

	// Talent tree choices (v4.1.0), final state at end of replay.
	Talents []Talent `json:"talents"`

	Stats *PlayerStats `json:"stats,omitempty"`
}

// PauseEvent records a single in-game pause. GameTime/WallStart are captured at
// pause start; DurationSec is the real-time length of the pause. Voice/chat
// transcripts at wall-clock T can be converted to game-clock by subtracting the
// cumulative duration of all pauses with WallStart <= T from (T - HornDateTime).
type PauseEvent struct {
	GameTime    float64 `json:"gameTime"`           // game-clock sec (0 = horn) at pause start
	WallStart   int64   `json:"wallStart"`          // unix sec when pause started
	DurationSec float64 `json:"durationSec"`        // real-time pause length
	PausedBy    int     `json:"pausedBy,omitempty"` // team that initiated (2=radiant, 3=dire)
}

type Match struct {
	ID               int64    `json:"id"`
	GameMode         int      `json:"gameMode"`
	LobbyType        int      `json:"lobbyType"`
	DidRadiantWin    bool     `json:"didRadiantWin"`
	DurationSeconds  int      `json:"durationSeconds"`
	StartDateTime    int64    `json:"startDateTime,omitempty"`
	// HornDateTime is unix seconds at game-clock 0 (horn). Use this — not
	// StartDateTime — to align wall-clock voice/chat timestamps with game events.
	// StartDateTime points to the demo's first packet (pick/strategy phase).
	HornDateTime int64        `json:"hornDateTime,omitempty"`
	Pauses       []PauseEvent `json:"pauses,omitempty"`

	RadiantNetworthLeads   []int `json:"radiantNetworthLeads,omitempty"`
	RadiantExperienceLeads []int `json:"radiantExperienceLeads,omitempty"`

	// Match events
	RoshanKills   []RoshanEvent   `json:"roshanKills,omitempty"`
	AegisEvents   []AegisEvent    `json:"aegisEvents,omitempty"`
	// v4.11.0: absent when no Tormentor was killed
	TormentorKills []TormentorEvent `json:"tormentorKills,omitempty"`
	Buybacks      []BuybackEvent  `json:"buybacks,omitempty"`
	RuneSpawns    []RuneEvent     `json:"runeSpawns,omitempty"`
	BuildingKills []BuildingEvent `json:"buildingKills,omitempty"`
	Teamfights      []Teamfight      `json:"teamfights,omitempty"`
	PositionSamples []PositionSample `json:"positionSamples,omitempty"`
	PositionTrack   []PositionTrackRow `json:"positionTrack,omitempty"` // v4.13.0: 1 Hz hero positions
	CreepKillTrack  *CreepKillTrack    `json:"creepKillTrack,omitempty"` // v4.21.0: every creep a player killed (creepkills.go)
	LaneWaveTrack   []LaneWaveRow      `json:"laneWaveTrack,omitempty"` // v4.15.0: 1 Hz lane wave fronts, 0-12:00; v4.20.0: then every 2 s
	Towers          []TowerCell        `json:"towers,omitempty"`        // v4.15.0: every tower's cell
	SmokeEvents     []SmokeEvent     `json:"smokeEvents,omitempty"` // v4: group smoke detection
	CampBlocks      []CampBlock      `json:"campBlocks,omitempty"`  // v4.6.0: laning camp-block war
	SpawnBlocks     []SpawnBlock     `json:"spawnBlocks,omitempty"` // v4.12.0: camp bans, the whole game
	// v4.9.0 wide export (wide.go): damage to heroes per second, control modifiers on heroes.
	DamageSeconds  []DamageSecond  `json:"damageSeconds,omitempty"`
	// players' damage to enemy buildings, Roshan and Tormentors per second (wide.go)
	ObjectiveDamageSeconds []ObjectiveDamageSecond `json:"objectiveDamageSeconds,omitempty"`
	ControlEvents  []ControlEvent  `json:"controlEvents,omitempty"`
	// v4.20.0 (objectives.go): buildings' HP, healing, illusions apart from their heroes, glyph presses
	Buildings             []Building             `json:"buildings,omitempty"`
	BuildingHealth        []BuildingHP           `json:"buildingHealth,omitempty"`
	HealSeconds           []HealSecond           `json:"healSeconds,omitempty"`
	IllusionDamageSeconds []IllusionDamageSecond `json:"illusionDamageSeconds,omitempty"`
	IllusionKills         []IllusionKill         `json:"illusionKills,omitempty"`
	GlyphEvents           []GlyphEvent           `json:"glyphEvents,omitempty"`

	Players []Player `json:"players"`
	
	ParsedFromReplay bool   `json:"parsedFromReplay"`
	ParserVersion    string `json:"parserVersion"`
}

// ============= HERO NAMES =============

var heroNames = map[int32]string{
	1: "Anti-Mage", 2: "Axe", 3: "Bane", 4: "Bloodseeker", 5: "Crystal Maiden",
	6: "Drow Ranger", 7: "Earthshaker", 8: "Juggernaut", 9: "Mirana", 10: "Morphling",
	11: "Shadow Fiend", 12: "Phantom Lancer", 13: "Puck", 14: "Pudge", 15: "Razor",
	16: "Sand King", 17: "Storm Spirit", 18: "Sven", 19: "Tiny", 20: "Vengeful Spirit",
	21: "Windranger", 22: "Zeus", 23: "Kunkka", 25: "Lina", 26: "Lion",
	27: "Shadow Shaman", 28: "Slardar", 29: "Tidehunter", 30: "Witch Doctor",
	31: "Lich", 32: "Riki", 33: "Enigma", 34: "Tinker", 35: "Sniper",
	36: "Necrophos", 37: "Warlock", 38: "Beastmaster", 39: "Queen of Pain", 40: "Venomancer",
	41: "Faceless Void", 42: "Wraith King", 43: "Death Prophet", 44: "Phantom Assassin",
	45: "Pugna", 46: "Templar Assassin", 47: "Viper", 48: "Luna", 49: "Dragon Knight",
	50: "Dazzle", 51: "Clockwerk", 52: "Leshrac", 53: "Nature's Prophet", 54: "Lifestealer",
	55: "Dark Seer", 56: "Clinkz", 57: "Omniknight", 58: "Enchantress", 59: "Huskar",
	60: "Night Stalker", 61: "Broodmother", 62: "Bounty Hunter", 63: "Weaver", 64: "Jakiro",
	65: "Batrider", 66: "Chen", 67: "Spectre", 68: "Ancient Apparition", 69: "Doom",
	70: "Ursa", 71: "Spirit Breaker", 72: "Gyrocopter", 73: "Alchemist", 74: "Invoker",
	75: "Silencer", 76: "Outworld Destroyer", 77: "Lycan", 78: "Brewmaster", 79: "Shadow Demon",
	80: "Lone Druid", 81: "Chaos Knight", 82: "Meepo", 83: "Treant Protector", 84: "Ogre Magi",
	85: "Undying", 86: "Rubick", 87: "Disruptor", 88: "Nyx Assassin", 89: "Naga Siren",
	90: "Keeper of the Light", 91: "Io", 92: "Visage", 93: "Slark", 94: "Medusa",
	95: "Troll Warlord", 96: "Centaur Warrunner", 97: "Magnus", 98: "Timbersaw",
	99: "Bristleback", 100: "Tusk", 101: "Skywrath Mage", 102: "Abaddon", 103: "Elder Titan",
	104: "Legion Commander", 105: "Techies", 106: "Ember Spirit", 107: "Earth Spirit",
	108: "Underlord", 109: "Terrorblade", 110: "Phoenix", 111: "Oracle", 112: "Winter Wyvern",
	113: "Arc Warden", 114: "Monkey King", 119: "Dark Willow", 120: "Pangolier",
	121: "Grimstroke", 123: "Hoodwink", 126: "Void Spirit", 128: "Snapfire", 129: "Mars",
	135: "Dawnbreaker", 136: "Marci", 137: "Primal Beast", 138: "Muerta", 131: "Ringmaster",
	145: "Kez", 150: "Bex & Bogg", 155: "Largo",
}

func getHeroName(heroID int) string {
	if name, ok := heroNames[int32(heroID)]; ok {
		return name
	}
	return fmt.Sprintf("Hero_%d", heroID)
}

// decodeSelectedHeroID decodes m_vecPlayerTeamData.*.m_nSelectedHeroID.
// Older replays expose it as int32 carrying the hero ID directly. Newer
// replays expose it as uint32 with the ID doubled (shifted left by one bit) —
// the same encoding artifact m_iPlayerID has (see replayPlayerToIndex).
// Verified against match 8824123966: all ten uint32 slot values were exactly
// 2x the Stratz ground-truth hero IDs (82→41 Faceless Void, 310→155 Largo).
// Returns ok=false when the property is absent (manta Get returns nil).
func decodeSelectedHeroID(raw interface{}) (int, bool) {
	switch v := raw.(type) {
	case int32:
		return int(v), true
	case uint32:
		return int(v >> 1), true
	}
	return 0, false
}

// Dota 2 cumulative XP thresholds per hero level (index = level, value = total XP needed)
// Used as fallback when entity XP is not available
var xpForLevel = []int{
	0,     // level 0 (unused)
	0,     // level 1
	230,   // level 2
	600,   // level 3
	1080,  // level 4
	1660,  // level 5
	2260,  // level 6
	2980,  // level 7
	3820,  // level 8
	4780,  // level 9
	5860,  // level 10
	7060,  // level 11
	8380,  // level 12
	9820,  // level 13
	11380, // level 14
	13060, // level 15
	14860, // level 16
	16780, // level 17
	18820, // level 18
	20980, // level 19
	23260, // level 20
	25660, // level 21
	28180, // level 22
	30820, // level 23
	33580, // level 24
	36460, // level 25
	39460, // level 26
	42560, // level 27
	45760, // level 28
	49060, // level 29
	52460, // level 30
}

// ============= ITEM MAPPINGS =============

// entityClassToItemName maps CDOTA_Item_* class name (with prefix stripped) to standard item_ name
var entityClassToItemName = map[string]string{
	// Weapons & Damage
	"AbyssalBlade":      "item_abyssal_blade",
	"Battlefury":        "item_bfury",
	"BlinkDagger":       "item_blink",
	"Butterfly":         "item_butterfly",
	"CraniumBasher":     "item_basher",
	"Desolator":         "item_desolator",
	"Diffusal_Blade":    "item_diffusal_blade",
	"GreaterCritical":   "item_greater_crit",
	"Gungir":            "item_gungir",
	"GunpowderGauntlets":"item_gunpowder_gauntlets",
	"HandOfMidas":       "item_hand_of_midas",
	"Heart":             "item_heart",
	"Hyperstone":        "item_hyperstone",
	"Mjollnir":          "item_mjollnir",
	"MonkeyKingBar":     "item_monkey_king_bar",
	"Nullifier":         "item_nullifier",
	"OrchidMalevolence": "item_orchid",
	"Radiance":          "item_radiance",
	"Rapier":            "item_rapier",
	"RefresherOrb":      "item_refresher",
	"RefresherOrb_Shard":"item_refresher_shard",
	"Skadi":             "item_skadi",
	"SheepStick":        "item_sheepstick",
	"MantaStyle":        "item_manta",
	"Misericorde":       "item_misericorde",
	"EchoSabre":         "item_echo_sabre",
	"Satanic":           "item_satanic",
	"DragonLance":       "item_dragon_lance",
	"Maelstrom":         "item_maelstrom",
	"LesserCritical":    "item_lesser_crit",
	"Bloodthorn":        "item_bloodthorn",
	"Daedalus":          "item_greater_crit",

	// Armor & Defense
	"Assault_Cuirass":   "item_assault",
	"Black_King_Bar":    "item_black_king_bar",
	"Blade_Mail":        "item_blade_mail",
	"Crimson_Guard":     "item_crimson_guard",
	"GaleGuard":         "item_gale_guard",
	"GhostScepter":      "item_ghost",
	"GlimmerCape":       "item_glimmer_cape",
	"HeavensHalberd":    "item_heavens_halberd",
	"Pipe":              "item_pipe",
	"PyrrhicCloak":      "item_pyrrhic_cloak",
	"ShadowAmulet":      "item_shadow_amulet",
	"Shivas_Guard":      "item_shivas_guard",
	"Solar_Crest":       "item_solar_crest",
	"Vanguard":          "item_vanguard",
	"PlaneswalkersCloak":"item_planewalkers_cloak",
	"Lotus_Orb":         "item_lotus_orb",
	"LinkensSphere":     "item_sphere",
	"Halberd":           "item_heavens_halberd",

	// Boots
	"Arcane_Boots":      "item_arcane_boots",
	"PhaseBoots":        "item_phase_boots",
	"PowerTreads":       "item_power_treads",
	"TranquilBoots":     "item_tranquil_boots",
	"Boots":             "item_boots",
	"TravelBoots":       "item_travel_boots",
	"SamuraiTabi":       "item_samurai_tabi",
	"HermesSandals":     "item_hermes_sandals",
	"WitchesSwitch":     "item_witches_switch",

	// Intelligence / Caster
	"Aether_Lens":       "item_aether_lens",
	"Ancient_Janggo":    "item_ancient_janggo",
	"Cyclone":           "item_cyclone",
	"ForceStaff":        "item_force_staff",
	"Octarine_Core":     "item_octarine_core",
	"UltimateScepter":   "item_ultimate_scepter",
	"VeilofDiscord":     "item_veil_of_discord",
	"WindWaker":         "item_wind_waker",
	"Kaya":              "item_kaya",
	"Kaya_And_Sange":    "item_kaya_and_sange",
	"Yasha_And_Kaya":    "item_yasha_and_kaya",
	"Sange_And_Yasha":   "item_sange_and_yasha",
	"Sange":             "item_sange",
	"Yasha":             "item_yasha",
	"WitchBlade":        "item_witch_blade",
	"HurricanePike":     "item_hurricane_pike",
	"RodOfAtos":         "item_rod_of_atos",
	"Dagon":             "item_dagon",

	// Support
	"ObserverWard":      "item_ward_observer",
	"SentryWard":        "item_ward_sentry",
	"Ward_Dispenser":    "item_ward_dispenser",
	"Smoke_Of_Deceit":   "item_smoke_of_deceit",
	"Dust":              "item_dust",
	"HolyLocket":        "item_holy_locket",
	"Spirit_Vessel":     "item_spirit_vessel",
	"Mekansm":           "item_mekansm",
	"Guardian_Greaves":  "item_guardian_greaves",
	"Urn":               "item_urn_of_shadows",
	"Pavise":            "item_pavise",

	// Regen / Consumables
	"EmptyBottle":       "item_bottle",
	"Tango":             "item_tango",
	"Clarity":           "item_clarity",
	"Flask":             "item_flask",
	"Enchanted_Mango":   "item_enchanted_mango",
	"TpScroll":          "item_tpscroll",
	"Cheese":            "item_cheese",
	"Aegis":             "item_aegis",
	"Soul_Ring":         "item_soul_ring",

	// Basic components
	"Bracer":            "item_bracer",
	"WraithBand":        "item_wraith_band",
	"NullTalisman":      "item_null_talisman",
	"MagicStick":        "item_magic_stick",
	"MagicWand":         "item_magic_wand",
	"QuellingBlade":     "item_quelling_blade",
	"IronwoodBranch":    "item_branches",
	"PointBooster":      "item_point_booster",
	"StaffOfWizardry":   "item_staff_of_wizardry",
	"VoidStone":         "item_void_stone",
	"Fluffy_Hat":        "item_fluffy_hat",
	"Blight_Stone":      "item_blight_stone",
	"BladeOfAlacrity":   "item_blade_of_alacrity",
	"Buckler":           "item_buckler",
	"Headdress":         "item_headdress",
	"WindLace":          "item_wind_lace",
	"RingOfBasilius":    "item_ring_of_basilius",
	"OblivionStaff":     "item_oblivion_staff",
	"Perseverance":      "item_pers",
	"Cornucopia":        "item_cornucopia",
	"ManaDraught":       "item_mana_draught",
	"Diadem":            "item_diadem",
	"Crown":             "item_crown",

	// Lifesteal
	"MaskOfMadness":     "item_mask_of_madness",
	"Vladmir":           "item_vladmir",
	"HelmOfTheDominator":"item_helm_of_the_dominator",
	"HelmOfTheOverlord": "item_helm_of_the_overlord",

	// Neutral items
	"Giant_Maul":        "item_giant_maul",
	"SerratedShiv":      "item_serrated_shiv",
	"Chipped_Vest":      "item_chipped_vest",
	"Dezun_Bloodrite":   "item_dezun_bloodrite",
	"Dormant_Curio":     "item_dormant_curio",
	"Magnifying_Monocle":"item_magnifying_monocle",
	"Psychic_Headband":  "item_psychic_headband",
	"TiaraOfSelemene":   "item_tiara_of_selemene",
	"Whisper_Of_The_Dread":"item_whisper_of_the_dread",
}

// itemNameToID is generated from OpenDota constants — see items_constants.go.

// isBuildingTarget returns true if the combat-log target name refers to a
// destructible structure (tower, barracks, fort/ancient, shrine). OpenDota
// counts damage to all of these under tower_damage.
func isBuildingTarget(name string) bool {
	if name == "" {
		return false
	}
	for _, sub := range []string{"tower", "rax", "barrack", "fort", "ancient", "shrine", "building"} {
		if strings.Contains(name, sub) {
			return true
		}
	}
	return false
}

// buildingIsRadiant tells which side a structure belongs to based on naming
// (Dota uses goodguys = radiant, badguys = dire). Returns false for second
// return if undecidable.
func buildingIsRadiant(name string) (bool, bool) {
	if strings.Contains(name, "goodguys") {
		return true, true
	}
	if strings.Contains(name, "badguys") {
		return false, true
	}
	return false, false
}

// normalizeEntityItemName converts entity class name to standard item_ format
func normalizeEntityItemName(entityName string) string {
	if standard, ok := entityClassToItemName[entityName]; ok {
		return standard
	}
	// Fallback: convert CamelCase/Mixed_Case to snake_case with item_ prefix
	return "item_" + camelToSnake(entityName)
}

// camelToSnake converts CamelCase or Mixed_Case to snake_case
func camelToSnake(s string) string {
	var result []byte
	for i, c := range s {
		if c >= 'A' && c <= 'Z' {
			if i > 0 && s[i-1] != '_' {
				result = append(result, '_')
			}
			result = append(result, byte(c+32)) // toLower
		} else {
			result = append(result, byte(c))
		}
	}
	return strings.ToLower(string(result))
}

// ============= PARSER STATE =============

type MinuteSnapshot struct {
	Gold   int
	XP     int
	LH     int
	Denies int
	NW     int
	Level  int
}

type PlayerState struct {
	HeroID          int
	SteamID         int64
	IsRadiant       bool
	Kills           int
	Deaths          int
	Assists         int
	LastHits        int
	Denies          int
	Gold            int
	NetWorth        int
	TotalEarnedGold int // v4.7.4: team-data m_iTotalEarnedGold, frozen at the game's end
	Wide            wideTrack // v4.9.0: vitals and item gains (wide.go)
	XP              int
	Level           int
	LevelTimes      []LevelUp // v4.15.0
	HeroDamage      int
	TowerDamage     int
	HeroHealing     int
	
	// Final items (IDs - legacy)
	Items       [6]int
	Backpack    [3]int
	NeutralItem int
	
	// Final items (names from entity class)
	FinalItems   [6]string
	FinalNeutral string
	
	// Events
	ItemPurchases []ItemPurchase
	StartingItemsDone bool           // v4.10.0: the spawn inventory is recorded as starting purchases
	StartingT         float64        // when that inventory was read
	StartingLeft      map[string]int // starting items not yet met by their own combat-log purchase
	DeathEvents   []DeathEvent
	KillEvents    []KillEvent
	AssistEvents  []AssistEvent
	// v4.10.2: Valve's assist counter as last read, and the combat-log time of each rise
	ValveAssists     int
	ValveAssistTimes []float64
	Wards         []WardEvent
	Runes         []RuneEvent

	// Per-minute snapshots
	MinuteSnapshots []MinuteSnapshot
	LastMinute      int

	// Ability tracking
	AbilityCasts map[string]int

	// Timestamped timelines (v4.4.0)
	AbilityCastEvents []AbilityCastEvent
	ItemCastEvents    []ItemCastEvent
	NearDeathEvents   []NearDeathEvent
	MaxHealth         int     // last known m_iMaxHealth from the hero entity
	LastNearDeathTime float64 // dedup window for NearDeathEvents

	// Damage tracking
	DamageByTarget         map[int]*DamageTarget
	DamageReceivedPhysical int
	DamageReceivedMagical  int
	DamageReceivedPure     int
	StunDurationDealt      float64
	ValveStuns             float64 // m_fStuns of the team data entity — the source of stunDurationDealt when present
	HasValveStuns          bool
	ValveHeroDamage        int // m_flHeroDamage / m_flTowerDamage — the source of heroDamage / towerDamage when present
	ValveTowerDamage       int
	HasValveDamage         bool

	// Item usage tracking (item_name → count)
	ItemUsage  map[string]int
	CampStacks []CampStack
	// v4.4.2: final totals from CDOTA_DataRadiant/Dire m_vecDataTeam —
	// the NEUTRAL_CAMP_STACK combat-log type (20) never fires in real
	// demos (verified empirically), so per-event CampStacks stays empty.
	CampsStacked int
	CreepsStacked int
	
	// Skill build tracking
	SkillBuild      []SkillLevelUp
	PrevAbilityLvls map[string]int // ability name → highest recorded level
	// v4.10.0: skill points spent (m_iTotalAbilityPoints − m_iAbilityPoints, Aghanim's points included) and
	// the level rises waiting for one (see matchSkills)
	SpentSeen    bool
	Spent        int
	SkillCredits []float64 // when each not-yet-matched point was spent
	PendingRises []pendingRise
	SlotLevels   [6]int // levels in ability slots 0-5 at the last hero scan (0-2 basic, 5 ultimate)

	// Talent tracking: ability slot index (m_vecAbilities.NNNN) → talent
	// info for special_bonus_* abilities. Overwritten on every hero entity
	// update so it holds the final state at end of replay.
	TalentSlots map[int]AbilityEntityInfo

	// Lane tracking
	LaneDeaths   int
	LaneKills    int
	LaneAssists  int
	ReaggroCount int
	LanePositions []struct{ X, Y float64 }
	
	// TP tracking
	TPCount      int
	CurrentHasTP bool // tracked from m_hItems.0015 entity
	// v4.16.0: the teleport timeline (see TPState)
	TPHeroEnt  int32   // the hero entity the timeline follows (the first real one seen)
	TPSlotEnt  int32   // item entity in that hero's TP slot, 0 = empty
	TPTravel   int     // Boots of Travel level in the main slots
	TPCdEnd    float64 // last cooldown end read off the scroll, kept after the last one is spent
	TPCdEnt    int32   // the scroll that cooldown was read off
	TPTimeline []TPState
	// v4.17.0: cooldown starts of the hero's abilities and items (see CooldownStart)
	Cooldowns  []CooldownStart
	CdEnd      map[int32]float64 // entity → the last cooldown end seen on it
	CdLastScan float64

	// Smoke tracking
	SmokeCount int

	// Vision: enemy wards destroyed by this player (deward), v4.3.0
	WardsDewarded int
	// v4.13.0: one event per WardsDewarded increment; the bounty is filled in by dewardBounties
	Dewards []DewardEvent

	// Харасс на линии: долетевший физурон по вражеским героям в 1-10 мин.
	// До v4.4.4 это значение выдавалось как reaggroCount («aggro proxy»).
	LaneHarassCount int

	// Честное реагро (v4.4.4): ATTACK_TARGET-ордера по вражескому герою БЕЗ
	// физурона по нему в ближайшие 1.5с — чистый дёрг агро крипов (атака
	// отменена). Идеальное реагро наносит ноль урона и для харасс-метрики
	// невидимо (эталон: ТА 8897841991 — 23 дёрга / 0 ударов за 10 минут).
	TrueReaggroCount int

	// Enemy-hero damage received before 5:00 (lane punishment taken)
	LaneDamageTakenPre5 int

	// v4.6.0: timestamped enemy-building damage (HG episode outcomes).
	BuildingDamageTimes []bdEvent

	// Position tracking
	LastPosX float64
	LastPosY float64

	// Creep kill tracking (lane vs jungle)
	LaneCreepKills     int
	JungleCreepKills   int
	LaneCreepsPre10    int
	LaneCreeps10to25   int
	LaneCreeps25Plus   int
	JungleCreepsPre10  int
	JungleCreeps10to25 int
	JungleCreeps25Plus int
	
	// 10-min snapshots
	GoldAt10      int
	XPAt10        int
	NWAt10        int
	LevelAt10     int
	EntityXPAt10  int // from entity m_iTotalEarnedXP (more accurate than combat log)
}

type ParserState struct {
	Parser       *manta.Parser
	Players      [10]*PlayerState
	DamageHits   []damageHit     // v4.9.0: every damage entry on a real hero → combatSeconds
	ObjectiveHits []objectiveHit // every player's damage to enemy buildings, Roshan and Tormentors → objectiveDamageSeconds
	Obj          objTrack       // v4.20.0: buildings' HP, heals, illusions, glyphs (objectives.go)
	ModEvents    []ControlEvent // v4.9.0: control modifiers on real heroes
	modActive    map[string]int  // "slot|modifier" → applications not yet removed
	// v4.9.0: the spells each player holds stolen right now (Rubick), by their combat-log name —
	// from the ability entities' m_bStolen, since Valve leaves the combat log's flag empty.
	stolenNow [10]map[string]bool
	WardEvents   []WardEvent
	KillEvents   []KillEvent
	MatchID      int64
	GameMode     int
	LobbyType    int
	RadiantWin   bool
	StartTime    int64
	CurrentTick  uint32
	
	// Team tracking for leads
	RadiantGold []int
	DireGold    []int
	RadiantXP   []int
	DireXP      []int
	
	// Match events
	RoshanKills   []RoshanEvent
	AegisEvents   []AegisEvent
	TormentorKills []TormentorEvent
	Buybacks      []BuybackEvent
	RuneSpawns    []RuneEvent
	BuildingKills []BuildingEvent
	
	// Item entity tracking for final items
	ItemEntities map[int32]string

	// Ability entity tracking for skill build
	AbilityEntities map[int32]*AbilityEntityInfo
	// v4.7.1: ability entity index → owning player, filled only from real
	// heroes' own abilities (see observeHeroAbility).
	SkillAbilities map[int32]*skillAbility
	// v4.10.0: rune pickups from the game's announcements (CHAT_MESSAGE_RUNE_PICKUP); they replace the
	// heuristic ones when the replay has any (exported: rebasePreHorn moves their parked times)
	ChatRunes    [10][]RuneEvent
	HasChatRunes bool
	// purchases whose hero had no player yet (exported: rebasePreHorn moves their parked times)
	PendingPurchases []PendingPurchase
	SkillHidden    map[int32]bool // ability entity → m_bHidden at its last sighting

	// Ward entity → in-flight ward, для длительности (v4.3.0)
	ActiveWards map[int32]*activeWard

	// Game timing from CDOTAGamerulesProxy
	GameStartTime float64 // m_flGameStartTime (server time when game clock starts)
	GameEndTime   float64 // m_flGameEndTime (server time when game ends)

	// Wall-clock alignment. TickInterval comes from CSVCMsg_ServerInfo (seconds
	// per tick; ~1/30 for Dota 2). HornTick is the parser tick when GameStartTime
	// first became non-zero — i.e. the horn moment. Combined with StartTime
	// (replay-start unix sec) they yield hornDateTime in unix sec at output.
	TickInterval float32
	HornTick     uint32

	// Pause tracking. PauseActive mirrors m_pGameRules.m_bGamePaused. On false→true
	// we snapshot tick + game-time + team; on true→false we compute duration and
	// append to Pauses. PauseStartTicks is a parallel slice of start ticks used
	// by buildMatch to fill WallStart once StartTime is known.
	PauseActive        bool
	PauseStartTick     uint32
	PauseStartGameSec  float64
	PauseStartedByTeam int
	Pauses             []PauseEvent
	PauseStartTicks    []uint32
	// v4.4.3: суммарные тики завершённых пауз — вычитаются в GameTime(),
	// чтобы тиковые часы совпадали с серверной игровой осью (m_fGameTime),
	// на которой живут m_flGameStartTime/EndTime и таймстампы комбатлога.
	PausedTicksTotal uint32

	// Rune entity tracking for pickup attribution
	PendingRunes map[int32]*RuneEntityInfo // entityIdx → rune info

	// Реагро-детект (v4.4.4): entity-индекс героя → игрок (иллюзии включены —
	// агро крипов триггерится и об иллюзию), незакрытые attack-ордера и
	// анти-спам-дедуп дёргов по паре (игрок, цель).
	HeroEntityToPlayer map[int32]int
	PendingAggro       []pendingAggroOrder
	LastAggroPull      [10][10]float64

	// Bounty rune gold tracking (gold_reason=17) for confirmation
	BountyGoldEvents []BountyGoldEvent

	// Position sampling (every minute)
	PositionSamples   []PositionSample
	LastSampledMinute int
	// v4.13.0: the 1 Hz track and the next game second it takes
	PositionTrack []PositionTrackRow
	TrackNext     int
	// v4.15.0: the live lane creeps, the lane wave track and the next game second it takes, every tower's cell
	LaneCreeps    map[int32]*laneCreep
	LaneWaveTrack []LaneWaveRow
	WaveNext      int
	TowerCells    map[string][2]float64

	// Gold lost tracking (GOLD event fires BEFORE DEATH event, so we buffer)
	PendingGoldLost [10]PendingGoldLoss

	// Raw smoke modifier-add events (time + player index). Группируются в
	// buildMatchOutput в SmokeEvent при ≥4 одной команды в окне 1.5s.
	SmokeModifierAdds []SmokeModifierAdd

	// v4.7.0: raw smoke modifier-remove events — pair with SmokeModifierAdds
	// so each participant's smoke gets an end (expiry/reveal/death).
	SmokeModifierRemoves []SmokeModifierAdd
	// v4.7.0: combat-log ward kills waiting to be matched to the ward entity
	// deletion in finalizeWard (deward vs natural expiry).
	PendingDewards []pendingDeward

	// v4.6.0: raw signals for pulls / stun combos / highground entries.
	CampSpawners      [][2]float64         // CDOTA_NeutralSpawner cells = camp anchors
	CampSpawnerFine   [][2]float64          // v4.16.1: the same spawners' exact positions (see cellFine)
	NeutralSpawnCells map[int32][2]float64 // live neutral creep → first-seen cell (≈ its camp)
	NeutDeletions     []neutDeletion       // neutral entity deletions ≤13 min (corpse lag ~7.5s)
	PullDeaths        []pullDeathRec       // lane-creep<->neutral combat-log deaths ≤13 min
	StunApps          []stunApp            // enemy-hero stun applications, laning window
	PosHistory        [10][]posSample      // real-hero (illusion-filtered) positions ~1/s
	HgTowerCells      map[string][2]float64 // tier-3 tower cells → plateau thresholds

	// v4.6.0 pull-v2 signals: hero aggro pokes, wave-at-camp presence runs,
	// live real-hero positions, per-camp neutral occupancy, camp tier votes.
	HeroNeutHits   []neutHit           // hero->neutral damage ≤13 min, illusion-filtered
	CampWaveRuns   map[int]*campRuns   // campIdx -> per-side wave presence at the camp
	RealPos        [10][2]float64      // live real-hero cells (illusion-filtered)
	NeutCampIdx    map[int32]int       // neutral entityIdx -> campIdx (≤8 cells at first sight)
	CampSeenTimes  [][]float64         // campIdx -> neutral first-seen times ≤13 min
	CampDelTimes   [][]float64         // campIdx -> neutral deletion times ≤13 min
	// v4.12.0: camp bans over the whole game — neutral occupancy per camp (apart from the laning maps above, which
	// stop at 13 min) and the players' units at each minute mark
	SpawnNeutCamp map[int32]int   // neutral entityIdx -> index in SpawnLives (-1: not a camp's creep)
	SpawnLives    []spawnLife     // every neutral of a camp: camp, species, first sight, waiting to spawn
	SpawnerCamp   map[int32]int   // CDOTA_NeutralSpawner entityIdx -> campIdx
	SpawnWakes    [][]float64     // campIdx -> moments its creeps stopped waiting to spawn (the camp spawned)
	SpawnHits     []map[string]int // campIdx -> species heroes hit there, the whole game (camp kind and tier when the
	// replay's creeps carry no species: builds before ~2026-10-10 name them by an index the replay does not resolve)
	SpawnSnaps    []spawnSnap     // the players' units at each minute mark
	SpawnLastMin  int             // the last minute mark snapped
	// v4.13.0: stack outcomes and deward bounties — the combat log's neutral deaths and the gold Valve paid for
	// neutrals and wards, joined to the camps' creeps (SpawnLives) and the dewards at the end
	NeutDeaths []neutDeath
	NeutGold   []goldTick // GOLD, reason 14 (neutral kill)
	// v4.21.0 (creepkills.go): the kills behind creepKillTrack, the lane creeps' entity deaths, GOLD reason 13
	CreepKills []creepKill
	LaneDeaths []laneDeath
	CreepGold  []goldTick
	MidasGold  []goldTick // GOLD, reason 23 (Hand of Midas)
	WardGold   []goldTick // GOLD, reason 20 (ward kill)
	WardChats  []wardChat // CHAT_MESSAGE_OBSERVER_WARD_KILLED / _SENTRY_WARD_KILLED
	StackIncrs     []stackIncr         // m_iCampsStacked increments (time+player)
	PrevCampsStacked [10]int
	// v4.6.0 dead-time: m_lifeState==2 spans per player (whole game).
	DeadSpans  [10][]deadSpan
	DeadOpenT  [10]float64
	DeadIsOpen [10]bool
	LifePrev   [10]uint64

	// v4.6.0: measured (combat-log axis − entity-tick axis) offset. The new
	// pull/HG features match entity events against combat-log events across
	// the two clocks, so instead of assuming the v4.4.3 pause model holds in
	// every demo, the offset is MEASURED on every combat-log entry and added
	// to the new entity-side timestamps (NeutDeletions, PosHistory). On the
	// ODB S3 corpus (incl. 8878884400 with in-game pauses) it stays ≈0.07s —
	// re-validating the v4.4.3 model; any demo that violates it self-corrects
	// here. Existing 4.5.0 fields keep using raw GameTime() untouched.
	// Beware naive tooling: raw NetTick×interval minus m_flGameStartTime
	// runs AHEAD of the combat axis by the accumulated pause total — probes
	// mixing those axes produce phantom mismatches on paused demos.
	EntityAxisOffset float64

	// v4.10.2: the replay carries Valve's assist counter (m_iAssists); assist events follow it
	ValveAssistsSeen bool
}

type PendingPurchase struct {
	Time    float64
	Hero    string
	Item    string
	Counted bool // already subtracted from the starting items when they were read
}

// flushPendingPurchases hands the waiting purchases to their players and keeps each list in time order.
func (s *ParserState) flushPendingPurchases() {
	if len(s.PendingPurchases) == 0 {
		return
	}
	touched := map[int]bool{}
	kept := s.PendingPurchases[:0]
	for _, p := range s.PendingPurchases {
		idx := heroNameToPlayerIndex(p.Hero, s)
		if idx < 0 || idx >= 10 {
			kept = append(kept, p)
			continue
		}
		if !p.Counted && p.Time <= s.Players[idx].StartingT && s.Players[idx].StartingLeft[p.Item] > 0 {
			s.Players[idx].StartingLeft[p.Item]-- // bought before the inventory was read, logged after: in the starting items
			continue
		}
		s.Players[idx].ItemPurchases = append(s.Players[idx].ItemPurchases, ItemPurchase{Time: p.Time, ItemName: p.Item, ItemID: itemNameToID[p.Item]})
		touched[idx] = true
	}
	s.PendingPurchases = kept
	for idx := range touched {
		list := s.Players[idx].ItemPurchases
		sort.SliceStable(list, func(i, j int) bool { return list[i].Time < list[j].Time })
	}
}

// abilityEntityName is an ability's own name (luna_lucent_beam, as the combat log and Valve's ability_upgrades
// name it), or its lower-cased class suffix (luna_lucentbeam) when the replay has no name for the entity.
func abilityEntityName(s *ParserState, e *manta.Entity, className string) string {
	if name := s.entityName(e); name != "" {
		return name
	}
	name := strings.TrimPrefix(className, "CDOTA_Ability_")
	name = strings.TrimPrefix(name, "CDOTA_Item_Ability_")
	return strings.ToLower(name)
}

// itemEntityName is the item's own name (item_boots) from the EntityNames string table. The class name does not
// always carry it — CDOTA_Item_Boots_Of_Speed, CDOTA_Item_DustofAppearance and others had no entry in
// entityClassToItemName and came out as item id 0, so final items lost boots, dust, gem, travel boots.
func (s *ParserState) itemEntityName(e *manta.Entity) string {
	if name := s.entityName(e); strings.HasPrefix(name, "item_") {
		return name
	}
	return ""
}

// entityName is an entity's own name from the EntityNames string table. The index field was renamed between
// replay versions — m_nameStringableIndex in replays of 2026-01, m_nameStringTableIndex in newer ones — and a
// lookup by one name alone silently found nothing in the others (talents, item names, tier-3 towers).
func (s *ParserState) entityName(e *manta.Entity) string {
	for _, field := range []string{"m_pEntity.m_nameStringTableIndex", "m_pEntity.m_nameStringableIndex"} {
		if idx, ok := e.GetInt32(field); ok && idx >= 0 {
			if name, ok := s.Parser.LookupStringByIndex("EntityNames", idx); ok {
				return name
			}
		}
	}
	return ""
}

// damageOwner is the player a combat-log damage or death entry counts for: its damage source (the owner of a
// summon, a dominated creep or an illusion — also an illusion of an enemy hero that Reflection, Disruption or
// Wall of Replica made), else the attacker hero. -1 when no player is behind it (creeps, towers, Roshan).
func (s *ParserState) damageOwner(m *dota.CMsgDOTACombatLogEntry, attackerName string) int {
	return s.ownerByNames(s.LookupName(m.GetDamageSourceName()), attackerName)
}

// linkedDeath reports a death entry for a player who already died at this tick, the death kept being the first one
// not credited to the player himself: when one Meepo dies the others die with him, each logged with Meepo as the
// attacker, and Valve counts one death.
func linkedDeath(evs []DeathEvent, t float64, player, killer int) bool {
	if len(evs) == 0 || evs[len(evs)-1].Time != t {
		return false
	}
	return killer == player || evs[len(evs)-1].Killer != player
}

// dropSelfDeaths takes off the deaths at tick t credited to the player himself: Meepo's clones, logged before the
// Meepo whose death is real.
func dropSelfDeaths(evs []DeathEvent, t float64, player int) (kept, dropped []DeathEvent) {
	n := len(evs)
	for n > 0 && evs[n-1].Time == t && evs[n-1].Killer == player {
		n--
	}
	return evs[:n], evs[n:]
}

// assistEventsFromScoreboard rebuilds the assist events from Valve's assist counter. The combat log's
// assist_players holds the heroes that damaged the victim; the scoreboard also credits a disable without
// damage (Hex, Orchid, X Marks the Spot) and more — match 8664300772 listed 23 of Shadow Shaman's 29 assists.
// Each rise of the counter is one assist, put on an enemy death: first the deaths whose log lists the player,
// then the only death left in the nearest tick; with two or more left the victim is unknown (-1). A death's
// assist list follows the events. Without the counter the combat log's events stay.
func assistEventsFromScoreboard(s *ParserState) {
	if !s.ValveAssistsSeen {
		return
	}
	// the counter rises in the death's tick or the next one (0–0.04s on 8664300772 and 8882707088)
	const lag = 0.5
	type ref struct{ v, i int }
	credited := map[ref][]int{}
	for p := 0; p < 10; p++ {
		ps := s.Players[p]
		if ps == nil {
			continue
		}
		var deaths []ref
		for v := 0; v < 10; v++ {
			if v != p && s.Players[v] != nil && s.Players[v].IsRadiant != ps.IsRadiant {
				for i := range s.Players[v].DeathEvents {
					deaths = append(deaths, ref{v, i})
				}
			}
		}
		at := func(d ref) float64 { return s.Players[d.v].DeathEvents[d.i].Time }
		times := ps.ValveAssistTimes
		got := make([]*ref, len(times))
		taken := map[ref]bool{}
		// a death that lists the player takes a rise; the closest pairs first, so a rise is never taken by a
		// listed death of a neighbouring tick that Valve did not credit
		type pair struct {
			d  ref
			k  int
			dt float64
		}
		var pairs []pair
		for _, d := range deaths {
			if slices.Contains(s.Players[d.v].DeathEvents[d.i].Assists, p) {
				for k, t := range times {
					if dt := math.Abs(at(d) - t); dt <= lag {
						pairs = append(pairs, pair{d, k, dt})
					}
				}
			}
		}
		sort.SliceStable(pairs, func(a, b int) bool { return pairs[a].dt < pairs[b].dt })
		for _, pr := range pairs {
			if got[pr.k] == nil && !taken[pr.d] {
				d := pr.d
				got[pr.k], taken[d] = &d, true
			}
		}
		for k, t := range times {
			if got[k] != nil {
				continue
			}
			var tick []ref
			for _, d := range deaths {
				if taken[d] || math.Abs(at(d)-t) > lag {
					continue
				}
				if len(tick) > 0 && math.Abs(at(d)-t) < math.Abs(at(tick[0])-t) {
					tick = tick[:0]
				}
				if len(tick) == 0 || at(d) == at(tick[0]) {
					tick = append(tick, d)
				}
			}
			if len(tick) == 1 {
				got[k], taken[tick[0]] = &tick[0], true
			}
		}
		var evs []AssistEvent
		lane := 0
		for k, t := range times {
			ev := AssistEvent{Time: t, Target: -1}
			if d := got[k]; d != nil {
				ev = AssistEvent{Time: at(*d), Target: d.v}
				credited[*d] = append(credited[*d], p)
			}
			evs = append(evs, ev)
			if ev.Time >= 0 && ev.Time < 600 {
				lane++
			}
		}
		sort.SliceStable(evs, func(a, b int) bool {
			if evs[a].Time != evs[b].Time {
				return evs[a].Time < evs[b].Time
			}
			return evs[a].Target < evs[b].Target
		})
		ps.AssistEvents, ps.LaneAssists = evs, lane
	}
	// a death lists whom the scoreboard credited: the log's order, an uncredited name out, the rest after
	for v := 0; v < 10; v++ {
		if s.Players[v] == nil {
			continue
		}
		for i := range s.Players[v].DeathEvents {
			d := &s.Players[v].DeathEvents[i]
			who := credited[ref{v, i}]
			var list []int
			for _, a := range d.Assists {
				if slices.Contains(who, a) {
					list = append(list, a)
				}
			}
			for _, a := range who {
				if !slices.Contains(list, a) {
					list = append(list, a)
				}
			}
			d.Assists = list
		}
	}
}

func (s *ParserState) ownerByNames(src, attackerName string) int {
	if strings.HasPrefix(src, "npc_dota_hero_") {
		if idx := heroNameToPlayerIndex(src, s); idx >= 0 && idx < 10 {
			return idx
		}
	}
	if strings.HasPrefix(attackerName, "npc_dota_hero_") {
		if idx := heroNameToPlayerIndex(attackerName, s); idx >= 0 && idx < 10 {
			return idx
		}
	}
	// a hero's unit that carries no damage source: its name starts with the hero's (Juggernaut's Healing Ward,
	// npc_dota_juggernaut_healing_ward, heals with none)
	if strings.HasPrefix(attackerName, "npc_dota_") {
		return s.unitOwner(strings.TrimPrefix(attackerName, "npc_dota_"))
	}
	return -1
}

// unitOwner is the player whose hero's internal name prefixes a unit name (juggernaut_healing_ward → the
// Juggernaut), the longest name winning (shadow_shaman over a hypothetical shadow); -1 when none is in the game.
func (s *ParserState) unitOwner(unit string) int {
	best, bestLen := -1, 0
	for name, id := range heroNpcNameToID {
		if len(name) <= bestLen || !strings.HasPrefix(unit, name+"_") {
			continue
		}
		for i := 0; i < 10; i++ {
			if s.Players[i].HeroID == id {
				best, bestLen = i, len(name)
			}
		}
	}
	return best
}

// entityActual returns the entity-tick game time projected onto the
// combat-log axis (see EntityAxisOffset).
func (s *ParserState) entityActual() float64 {
	return s.ActualGameSeconds(s.GameTime()) + s.EntityAxisOffset
}

// observeTP reads the scroll in the hero's TP slot and writes a tpTimeline row when the state differs from the
// last row (v4.16.0). m_fCooldown on an item is the time left, not the end; it jitters by a tick between reads,
// so a cooldown end counts as new only when it moves by more than a second.
func (s *ParserState) observeTP(ps *PlayerState) {
	if s.GameStartTime <= 0 || (s.GameEndTime > 0 && s.GameTime() > s.GameEndTime) {
		return
	}
	t := s.entityActual()
	if t < 0 {
		return
	}
	charges := 0
	if ps.TPSlotEnt > 0 {
		if ent := s.Parser.FindEntity(ps.TPSlotEnt); ent != nil && ent.GetClassName() == "CDOTA_Item_TeleportScroll" {
			if c, ok := ent.GetInt32("m_iCurrentCharges"); ok && c > 0 {
				charges = int(c)
			}
			if left, ok := ent.GetFloat32("m_fCooldown"); ok && left > 0 {
				ps.TPCdEnd, ps.TPCdEnt = t+float64(left), ps.TPSlotEnt
			} else if ps.TPCdEnd > t && ps.TPCdEnt == ps.TPSlotEnt {
				ps.TPCdEnd = t // reset early (Refresher Orb); a scroll just bought reads 0 until its cooldown syncs
			}
		}
	}
	ps.recordTP(t, charges)
}

// observeCooldowns reads m_fCooldown (the time left) on the hero's abilities in slots 0–5 and his items in the main
// slots and the neutral slot, at most four times a game second, and writes a row when a cooldown starts or is cut
// short (v4.17.0). As on the TP scroll the end jitters by a tick between reads, so a start counts as new only when the
// end moves by more than a second.
func (s *ParserState) observeCooldowns(ps *PlayerState, hero *manta.Entity) {
	if s.GameStartTime <= 0 || (s.GameEndTime > 0 && s.GameTime() > s.GameEndTime) {
		return
	}
	t := s.entityActual()
	if t < 0 || t-ps.CdLastScan < 0.25 {
		return
	}
	ps.CdLastScan = t
	if ps.CdEnd == nil {
		ps.CdEnd = map[int32]float64{}
	}
	keys := make([]string, 0, 13)
	for i := 0; i < 6; i++ {
		keys = append(keys, fmt.Sprintf("m_vecAbilities.%04d", i))
	}
	for i := 0; i < 6; i++ {
		keys = append(keys, fmt.Sprintf("m_hItems.%04d", i))
	}
	keys = append(keys, "m_hItems.0016")
	for _, key := range keys {
		handle, ok := hero.GetUint32(key)
		if !ok || handle == 0 || handle >= 16777215 {
			continue
		}
		idx := int32(handle & 0x3FFF)
		ent := s.Parser.FindEntity(idx)
		if ent == nil {
			continue
		}
		cls := ent.GetClassName()
		var name string
		switch {
		case strings.HasPrefix(cls, "CDOTA_Ability_"):
			name = abilityEntityName(s, ent, cls)
		case strings.HasPrefix(cls, "CDOTA_Item_"):
			if name = s.itemEntityName(ent); name == "" {
				name = normalizeEntityItemName(strings.TrimPrefix(cls, "CDOTA_Item_"))
			}
		default:
			continue
		}
		if name == "" || strings.HasPrefix(name, "special_bonus_") {
			continue
		}
		left, _ := ent.GetFloat32("m_fCooldown")
		prev, seen := ps.CdEnd[idx]
		end, row := nextCooldown(t, float64(left), prev, seen)
		if row {
			ps.Cooldowns = append(ps.Cooldowns, CooldownStart{T: math.Round(t*10) / 10, Name: name, End: math.Round(end*10) / 10})
		}
		if left > 0 || row {
			ps.CdEnd[idx] = end
		}
	}
}

// minCooldown: a shorter one is an internal tick (Bottle, ward stacks, Io's tether break), not a cooldown to wait out
const minCooldown = 1.0

// nextCooldown decides one read of an entity's m_fCooldown: left = time left now, prev = the last end seen on it.
// It returns the end to keep and whether that is a new row — a start (nothing running, or the end moved later by
// more than the tick jitter of a second) or a cooldown cut short (none left while the last end is still ahead).
func nextCooldown(t, left, prev float64, seen bool) (float64, bool) {
	switch {
	case left >= minCooldown:
		end := t + left
		return end, !seen || prev <= t || end > prev+1
	case left > 0:
		return prev, false
	case seen && prev > t+1:
		return t, true
	}
	return prev, false
}

// recordTP appends a tpTimeline row for the state at t unless it is the last row's.
func (ps *PlayerState) recordTP(t float64, charges int) {
	cdEnd := 0.0
	if ps.TPCdEnd > t {
		cdEnd = math.Round(ps.TPCdEnd*10) / 10
	}
	if n := len(ps.TPTimeline); n > 0 {
		last := ps.TPTimeline[n-1]
		sameCd := math.Abs(cdEnd-last.CDEnd) <= 1 || (cdEnd == 0 && last.CDEnd <= t+1)
		if last.Charges == charges && last.Travel == ps.TPTravel && sameCd {
			return
		}
	}
	ps.TPTimeline = append(ps.TPTimeline, TPState{T: math.Round(t*10) / 10, Charges: charges, CDEnd: cdEnd, Travel: ps.TPTravel})
}

// illusionEcho reports a combat-log entry made by one of the player's
// illusions while the real hero is alive (v4.7.3): Bane's scepter illusions
// repeat every Fiend's Grip, Manta illusions toggle Split Shot, Chaos Knight's
// toggle the Armlet — not the player's input. A dead hero's illusion (Vengeful
// Spirit's scepter) is the player's hands until the respawn, so it still counts.
func (s *ParserState) illusionEcho(m *dota.CMsgDOTACombatLogEntry, playerIdx int) bool {
	return m.GetIsAttackerIllusion() && s.LifePrev[playerIdx] == 0
}

// v4.6.0 internal records.
type posSample struct{ T, X, Y float64 }

// v4.7.0: a combat-log ward DEATH by an enemy, waiting for the matching ward
// entity deletion (≤2s apart on the reconciled axes) to stamp Killed=true.
type pendingDeward struct {
	t        float64
	wardType int // 0 = observer, 1 = sentry
	used     bool
}

type pullDeathRec struct {
	T         float64
	Radiant   bool // side of the WAVE (whose lane creeps fought neutrals)
	CreepDied bool // a lane creep died (vs a neutral died)
}

type neutDeletion struct{ T, X, Y float64 }

type stunApp struct {
	T             float64
	Attacker      int
	Target        int
	Dur           float64
	Ability       string
	AttackerShort string
	TargetShort   string
}

type bdEvent struct {
	T   float64
	Dmg int
}

type neutHit struct {
	T       float64
	Player  int
	X, Y    float64
	Species string // combat-log name without npc_dota_neutral_ prefix
}

type waveRun struct{ T0, T1 float64 }

// campRuns keeps rolling wave-presence runs at a camp per side (gap ≤4s
// merges into the open run).
type campRuns struct {
	Rad  []waveRun
	Dire []waveRun
}

func (c *campRuns) mark(t float64, radiant bool) {
	runs := &c.Dire
	if radiant {
		runs = &c.Rad
	}
	if n := len(*runs); n > 0 && t-(*runs)[n-1].T1 <= 4 {
		(*runs)[n-1].T1 = t
		return
	}
	*runs = append(*runs, waveRun{T0: t, T1: t})
}

type stackIncr struct {
	T      float64
	Player int
}

type deadSpan struct{ T0, T1 float64 }

// campLeaderTier maps unambiguous pack-LEADER species (combat-log names,
// npc_dota_neutral_ prefix stripped) to camp tiers. Pack members shared
// between tiers (satyr_soulstealer, wildkin, centaur_outrunner…) are
// deliberately absent — only leaders vote for a camp's tier.
var campLeaderTier = map[string]string{
	// small
	"kobold_taskmaster":        "small",
	"forest_troll_high_priest": "small",
	"gnoll_assassin":           "small",
	"ghost":                    "small",
	"harpy_storm":              "small",
	"vhoul_assassin":           "small",
	// medium
	"mud_golem":       "medium",
	"ogre_magi":       "medium",
	"ogre_bruiser":    "medium",
	"alpha_wolf":      "medium",
	"satyr_banisher":  "medium",
	"kobold_flagbearer": "medium",
	// large
	"centaur_khan":               "large",
	"satyr_hellcaller":           "large",
	"dark_troll_warlord":         "large",
	"polar_furbolg_ursa_warrior": "large",
	"enraged_wildkin":            "large",
	"wildwing_ripper":            "large",
	"hellbear_smasher":           "large",
	"warpine_raider":             "large",
	// ancient
	"black_dragon":          "ancient",
	"granite_golem":         "ancient",
	"big_thunder_lizard":    "ancient",
	"prowler_shaman":        "ancient",
	"frostbitten_golem":     "ancient",
	"ancient_golem":         "ancient",
	"rock_golem":            "ancient",
}

// isLaneCreepName reports whether a combat-log unit name is a lane creep
// (incl. siege). Same name set as the creep-kill tracking in the DEATH case.
func isLaneCreepName(n string) bool {
	return strings.Contains(n, "npc_dota_creep_goodguys") || strings.Contains(n, "npc_dota_creep_badguys") ||
		strings.Contains(n, "npc_dota_goodguys_siege") || strings.Contains(n, "npc_dota_badguys_siege")
}

func isNeutralCreepName(n string) bool { return strings.Contains(n, "npc_dota_neutral_") }

// nearestCampIdx returns the index in CampSpawners of the camp within maxD
// cells of (x, y), or -1. Squared-distance loop — this sits on the creep
// entity hot path.
func nearestCampIdx(s *ParserState, x, y, maxD float64) int {
	best, bestD := -1, maxD*maxD
	for i, sp := range s.CampSpawners {
		dx, dy := sp[0]-x, sp[1]-y
		if d := dx*dx + dy*dy; d <= bestD {
			bestD, best = d, i
		}
	}
	return best
}

type SmokeModifierAdd struct {
	Time      float64
	PlayerIdx int
}

type PendingGoldLoss struct {
	Time     float64
	GoldLost int
}

// RuneEntityInfo tracks a spawned rune entity for pickup attribution
type RuneEntityInfo struct {
	RuneType  int
	PosX      float64
	PosY      float64
	SpawnTime float64
}

// BountyGoldEvent tracks individual gold_reason=17 events
type BountyGoldEvent struct {
	Time      float64
	PlayerIdx int
	Gold      int
}

func NewParserState(p *manta.Parser) *ParserState {
	state := &ParserState{
		Parser:       p,
		Players:      [10]*PlayerState{},
		WardEvents:   make([]WardEvent, 0),
		KillEvents:   make([]KillEvent, 0),
		RadiantGold:  make([]int, 0),
		DireGold:     make([]int, 0),
		RadiantXP:    make([]int, 0),
		DireXP:       make([]int, 0),
		RoshanKills:   make([]RoshanEvent, 0),
		Buybacks:      make([]BuybackEvent, 0),
		RuneSpawns:    make([]RuneEvent, 0),
		BuildingKills: make([]BuildingEvent, 0),
		ItemEntities:       make(map[int32]string),
		AbilityEntities:    make(map[int32]*AbilityEntityInfo),
		SkillAbilities:     make(map[int32]*skillAbility),
		SkillHidden:        make(map[int32]bool),
		ActiveWards:        make(map[int32]*activeWard),
		PendingRunes:       make(map[int32]*RuneEntityInfo),
		HeroEntityToPlayer: make(map[int32]int),
		BountyGoldEvents:   make([]BountyGoldEvent, 0),
		PositionSamples:    make([]PositionSample, 0),
		Pauses:             make([]PauseEvent, 0),
		NeutralSpawnCells:  make(map[int32][2]float64),
		HgTowerCells:       make(map[string][2]float64),
		LaneCreeps:         make(map[int32]*laneCreep),
		TowerCells:         make(map[string][2]float64),
		CampWaveRuns:       make(map[int]*campRuns),
		NeutCampIdx:        make(map[int32]int),
		SpawnNeutCamp:      make(map[int32]int),
		SpawnerCamp:        make(map[int32]int),
	}
	for i := 0; i < 10; i++ {
		state.Players[i] = &PlayerState{
			// IsRadiant is resolved from CDOTA_PlayerResource.m_vecPlayerData.NNNN.m_iPlayerTeam
			// at parse time. Hardcoding `i < 5` here was wrong — player_id ordering
			// does not always align with team membership (see match 8788500456).
			LastMinute:      -1, // first snapshot fires at gameMinute=0 (horn) so series[i] aligns with OpenDota's gold_t/xp_t/lh_t/dn_t at minute i.
			ItemPurchases:   make([]ItemPurchase, 0),
			DeathEvents:     make([]DeathEvent, 0),
			KillEvents:      make([]KillEvent, 0),
			Wards:           make([]WardEvent, 0),
			Runes:           make([]RuneEvent, 0),
			MinuteSnapshots: make([]MinuteSnapshot, 0),
			AbilityCasts:    make(map[string]int),
			DamageByTarget:  make(map[int]*DamageTarget),
			LanePositions:   make([]struct{ X, Y float64 }, 0),
			PrevAbilityLvls: make(map[string]int),
			SkillBuild:      make([]SkillLevelUp, 0),
			TalentSlots:     make(map[int]AbilityEntityInfo),
		}
	}
	return state
}

func (s *ParserState) LookupName(index uint32) string {
	if name, ok := s.Parser.LookupStringByIndex("CombatLogNames", int32(index)); ok {
		return name
	}
	return fmt.Sprintf("unknown_%d", index)
}

// GameTime возвращает СЕРВЕРНЫЕ игровые часы (ось m_fGameTime, на которой
// живут m_flGameStartTime/EndTime и таймстампы комбатлога): тики демо минус
// все тики пауз. Сырой tick/30 убегает вперёд на сумму пауз: 21.6-минутная
// пауза в драфте (матч 8883829567) сдвигала окно лейн-детекта «1..10 минута»
// целиком в паузу — laneStats/lane умирали у всех десяти игроков, а в любых
// запаузенных матчах entity-таймстампы (касты, варды, руны, поминутные серии)
// расходились с комбатлогом на сумму пауз. Проверка оси: wall-прегейм 2085с −
// паузы 1306с = 779 ≈ m_flGameStartTime 778.4. (v4.4.3)
func (s *ParserState) GameTime() float64 {
	tick := s.CurrentTick
	if s.PauseActive && s.PauseStartTick > 0 && s.PauseStartTick < tick {
		tick = s.PauseStartTick // во время паузы часы стоят
	}
	if tick > s.PausedTicksTotal {
		tick -= s.PausedTicksTotal
	} else {
		tick = 0
	}
	ti := float64(s.TickInterval)
	if ti <= 0 {
		ti = 1.0 / 30.0
	}
	return float64(tick) * ti
}

func (s *ParserState) GameMinute() int {
	return int(s.GameTime() / 60.0)
}

// v4.8.0: the pregame parking epoch. m_flGameStartTime — the only place the
// horn is written down — stays 0 until the horn itself, so while the pregame
// runs there is no clock to put an event on. Before 4.8.0 ActualGameSeconds
// fell back to the RAW server clock, which on a real demo (8989163978) filed
// the entire starting shop — branches, tangoes, the first sentry — at
// 730-737s, i.e. minute 12 of the game, and buried every pregame smoke in the
// same place. Pregame stamps are now parked far below any real value and
// rebased onto the game clock the moment the horn becomes known; anything
// still down there is unmistakably a pregame stamp, since game clocks live in
// ±10⁴ and map cells in ±10³.
const (
	preHornEpoch = 1000000.0
	preHornBand  = -900000.0
)

// ActualGameSeconds converts raw server time to game clock (0 = horn, negative = pregame)
func (s *ParserState) ActualGameSeconds(rawTime float64) float64 {
	if s.GameStartTime > 0 {
		return rawTime - s.GameStartTime
	}
	return rawTime - preHornEpoch
}

// rebasePreHorn moves every parked pregame stamp onto the game clock (0 =
// horn). It runs once, at the instant m_flGameStartTime first arrives: by
// definition nothing recorded before that instant is post-horn, so the whole
// state can be swept in one go. The sweep is reflective on purpose — pregame
// stamps land in a dozen different slices (purchases, wards, smokes, runes,
// pauses…) and a hand-written list of them would rot silently as new ones are
// added. Only values inside the parking band are touched, so cells, gold and
// net worth are never at risk.
func (s *ParserState) rebasePreHorn(gameStart float64) int {
	delta := preHornEpoch - gameStart
	n := rebaseBand(reflect.ValueOf(s).Elem(), delta, 0)
	// Unexported fields are invisible to reflection; the ones that can carry a
	// pregame stamp are handled by hand.
	for _, w := range s.ActiveWards {
		if w != nil && w.start <= preHornBand {
			w.start += delta
			n++
		}
	}
	for i := range s.PendingDewards {
		if s.PendingDewards[i].t <= preHornBand {
			s.PendingDewards[i].t += delta
			n++
		}
	}
	// v4.13.0: a ward killed before the horn is announced then too
	for i := range s.WardChats {
		if s.WardChats[i].t <= preHornBand {
			s.WardChats[i].t += delta
			n++
		}
	}
	return n
}

func rebaseBand(v reflect.Value, delta float64, depth int) int {
	if depth > 16 {
		return 0
	}
	n := 0
	switch v.Kind() {
	case reflect.Float64, reflect.Float32:
		if v.CanSet() && v.Float() <= preHornBand {
			v.SetFloat(v.Float() + delta)
			n++
		}
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			n += rebaseBand(v.Elem(), delta, depth+1)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			n += rebaseBand(v.Index(i), delta, depth+1)
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			ev := v.MapIndex(k)
			if ev.Kind() == reflect.Pointer || ev.Kind() == reflect.Interface {
				n += rebaseBand(ev, delta, depth+1)
				continue
			}
			cp := reflect.New(ev.Type()).Elem()
			cp.Set(ev)
			if got := rebaseBand(cp, delta, depth+1); got > 0 {
				v.SetMapIndex(k, cp)
				n += got
			}
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			// Parser is the live manta reader, not data — never walk into it.
			if f.PkgPath != "" || f.Name == "Parser" {
				continue
			}
			n += rebaseBand(v.Field(i), delta, depth+1)
		}
	}
	return n
}

// entityInt reads an integer entity field whatever width or signedness the
// decoder gave it; anything else is not an integer.
func entityInt(v interface{}) (int, bool) {
	switch x := v.(type) {
	case int32:
		return int(x), true
	case int64:
		return int(x), true
	case uint32:
		return int(x), true
	case uint64:
		return int(x), true
	case int:
		return x, true
	}
	return 0, false
}

// isWardDeward сообщает, что смерть варда — это снос врагом (а не естественное
// истечение). Combat-log называет истёкший вард так, что attacker == target
// ("npc_dota_*_wards" сам себя); снос даёт attacker = герой/юнит. (v4.3.0)
func isWardDeward(targetName, attackerName string) bool {
	if targetName != "npc_dota_observer_wards" && targetName != "npc_dota_sentry_wards" {
		return false
	}
	return attackerName != targetName
}

// finalizeWard закрывает жизнь варда на удалении сущности: проставляет EndTime
// и Duration в соответствующий WardEvent игрока. Варды, дожившие до конца игры,
// не получают удаления → остаются без Duration (omitempty) и исключаются из
// средней длительности агрегатором. (v4.3.0)
func finalizeWard(s *ParserState, idx int32, now float64) {
	w, ok := s.ActiveWards[idx]
	if !ok {
		return
	}
	delete(s.ActiveWards, idx)
	if w.playerIdx < 0 || w.playerIdx >= 10 {
		return
	}
	pw := s.Players[w.playerIdx].Wards
	if w.sliceIdx < 0 || w.sliceIdx >= len(pw) {
		return
	}
	dur := now - w.start
	if dur < 0 {
		dur = 0
	}
	pw[w.sliceIdx].EndTime = now
	pw[w.sliceIdx].Duration = dur
	// v4.7.0: deward vs expiry. The ward ENTITY outlives its combat-log death
	// by the corpse decay — measured 6.3–8.0s on 8878884400 (same ~7.5s lag
	// as neutral corpses), while expired wards sit ≥12.7s from any kill. So
	// the nearest unconsumed kill of the same ward type with
	// (deletion − death) inside [5.0, 9.5]s claims this deletion; nearest to
	// the 7.2s center wins.
	best := -1
	bestOff := math.Inf(1)
	for i := range s.PendingDewards {
		pd := &s.PendingDewards[i]
		if pd.used || pd.wardType != pw[w.sliceIdx].Type {
			continue
		}
		lag := now - pd.t
		if lag < 5.0 || lag > 9.5 {
			continue
		}
		if off := math.Abs(lag - 7.2); off < bestOff {
			bestOff = off
			best = i
		}
	}
	if best >= 0 {
		s.PendingDewards[best].used = true
		pw[w.sliceIdx].Killed = true
	}
}

type pendingAggroOrder struct {
	player, target int
	t              float64
}

// Convert replay player ID to 0-9 index
// Source 2: m_iPlayerID uses even numbers (0,2,4,6,8 radiant; 10,12,14,16,18 dire)
func replayPlayerToIndex(replayID uint32) int {
	if replayID < 10 {
		return int(replayID / 2)
	}
	return int((replayID-10)/2) + 5
}

// ============= RUNE ATTRIBUTION HELPERS =============

// findNearestHero returns the player index (0-9) of the hero closest to the given position.
// Returns -1 if no hero has a valid position.
func findNearestHero(state *ParserState, posX, posY float64) int {
	bestIdx := -1
	bestDist := math.MaxFloat64
	for i := 0; i < 10; i++ {
		ps := state.Players[i]
		if ps.LastPosX == 0 && ps.LastPosY == 0 {
			continue // no position data yet
		}
		dx := ps.LastPosX - posX
		dy := ps.LastPosY - posY
		dist := dx*dx + dy*dy // squared distance is fine for comparison
		if dist < bestDist {
			bestDist = dist
			bestIdx = i
		}
	}
	return bestIdx
}

// heroDistToPoint returns the Euclidean distance from hero to a point.
func heroDistToPoint(state *ParserState, playerIdx int, posX, posY float64) float64 {
	ps := state.Players[playerIdx]
	dx := ps.LastPosX - posX
	dy := ps.LastPosY - posY
	return math.Sqrt(dx*dx + dy*dy)
}

// hasBountyGoldNear checks if there's a gold_reason=17 event for the given player
// within 5 seconds of the specified time (confirms the rune was actually picked up).
func hasBountyGoldNear(state *ParserState, time float64, playerIdx int) bool {
	if playerIdx < 0 || playerIdx >= 10 {
		return false
	}
	// Check if any teammate (same team) got bounty gold within 5 seconds
	isRadiant := state.Players[playerIdx].IsRadiant
	for _, bg := range state.BountyGoldEvents {
		if bg.Time >= time-5 && bg.Time <= time+5 {
			if bg.PlayerIdx < 0 || bg.PlayerIdx >= 10 {
				continue
			}
			if state.Players[bg.PlayerIdx].IsRadiant == isRadiant {
				return true
			}
		}
	}
	return false
}

// ============= MAIN PARSER =============

// claudedashboard diagnostic state (CD_DEBUG_PREHORN): see the combat-log callback.
var (
	debugPreHorn     = os.Getenv("CD_DEBUG_PREHORN") != ""
	preHornSeen      int
	preHornNegative  int
	preHornMinRaw    = math.Inf(1)
	preHornMinActual = math.Inf(1)
	preHornRulesDump bool
)

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "--version" {
		fmt.Println(parserVersion)
		return
	}
	if len(os.Args) < 2 {
		log.Fatal("Usage: dota-replay-parser <replay.dem> [--scoreboard < match.json] | --version")
	}

	replayPath := os.Args[1]
	log.Printf("Parsing replay: %s", replayPath)
	if debugPreHorn {
		defer func() {
			fmt.Fprintf(os.Stderr, "[prehorn] summary: entries=%d negative=%d minRaw=%.2f minActual=%.2f\n", preHornSeen, preHornNegative, preHornMinRaw, preHornMinActual)
		}()
	}

	// claudedashboard: sniff bzip2 / zstd / raw (parser/input.go)
	f, closeInput, err := openDemo(replayPath)
	if err != nil {
		log.Fatalf("Failed to open replay: %v", err)
	}
	defer closeInput()

	p, err := manta.NewStreamParser(f)
	if err != nil {
		log.Fatalf("Failed to create parser: %v", err)
	}

	state := NewParserState(p)

	// Capture tick interval (seconds per tick) for wall-clock conversion of
	// per-tick events. Dota 2 ships at 30 tps so this is normally ~0.0333.
	p.Callbacks.OnCSVCMsg_ServerInfo(func(m *dota.CSVCMsg_ServerInfo) error {
		if ti := m.GetTickInterval(); ti > 0 {
			state.TickInterval = ti
		}
		return nil
	})

	// Demo file info callback (contains match ID)
	p.Callbacks.OnCDemoFileInfo(func(m *dota.CDemoFileInfo) error {
		if gi := m.GetGameInfo(); gi != nil {
			if d := gi.GetDota(); d != nil {
				state.MatchID = int64(d.GetMatchId())
				state.GameMode = int(d.GetGameMode())
				state.RadiantWin = d.GetGameWinner() == 2
				state.StartTime = int64(d.GetEndTime()) - int64(m.GetPlaybackTime())
			}
		}
		return nil
	})

	// Combat log callback
	// v4.4.1: Aegis pickups arrive as chat events (playerid_1 = player slot,
	// verified 0-9 direct — no entity-id remap needed).
	// v4.4.4: реагро-детект. ATTACK_TARGET-ордер по вражескому герою; если в
	// ближайшие 1.5с физурон по этой цели НЕ долетел (см. damage-хендлер) —
	// это дёрг агро крипов, а не харасс. Дедуп спам-кликов пары 2.5с.
	p.Callbacks.OnCDOTAUserMsg_SpectatorPlayerUnitOrders(func(m *dota.CDOTAUserMsg_SpectatorPlayerUnitOrders) error {
		if m.GetOrderType() != 4 || len(m.GetUnits()) == 0 { // DOTA_UNIT_ORDER_ATTACK_TARGET
			return nil
		}
		pl, ok := state.HeroEntityToPlayer[int32(m.GetUnits()[0])]
		if !ok {
			return nil
		}
		tg, ok2 := state.HeroEntityToPlayer[m.GetTargetIndex()]
		if !ok2 || pl == tg || state.Players[pl].IsRadiant == state.Players[tg].IsRadiant {
			return nil
		}
		gt := state.ActualGameSeconds(state.GameTime())
		if state.GameStartTime == 0 || gt <= 0 || gt >= 600 {
			return nil
		}
		if gt-state.LastAggroPull[pl][tg] <= 2.5 {
			return nil
		}
		state.LastAggroPull[pl][tg] = gt
		state.PendingAggro = append(state.PendingAggro, pendingAggroOrder{player: pl, target: tg, t: gt})
		return nil
	})

	p.Callbacks.OnCDOTAUserMsg_ChatEvent(func(m *dota.CDOTAUserMsg_ChatEvent) error {
		// v4.10.0: a rune taken — the game's own announcement (rune type in value). Exact where the three
		// heuristics below were not: wisdom runes were never seen, a bottled rune landed at the bottling, a
		// bounty needed gold within 5 s. A bottled rune is announced when it is used, as Valve counts it.
		if m.GetType() == dota.DOTA_CHAT_MESSAGE_CHAT_MESSAGE_RUNE_PICKUP {
			if pid := int(m.GetPlayerid_1()); pid >= 0 && pid < 10 {
				state.ChatRunes[pid] = append(state.ChatRunes[pid], RuneEvent{Time: state.entityActual(), RuneType: int(m.GetValue()), Action: 1})
				state.HasChatRunes = true
			}
			return nil
		}
		// v4.13.0: a ward destroyed — the killer (playerid_1), the hero paid (playerid_2) and the bounty (value)
		if m.GetType() == dota.DOTA_CHAT_MESSAGE_CHAT_MESSAGE_OBSERVER_WARD_KILLED || m.GetType() == dota.DOTA_CHAT_MESSAGE_CHAT_MESSAGE_SENTRY_WARD_KILLED {
			state.WardChats = append(state.WardChats, wardChat{
				t: state.entityActual(), sentry: m.GetType() == dota.DOTA_CHAT_MESSAGE_CHAT_MESSAGE_SENTRY_WARD_KILLED,
				killer: int(m.GetPlayerid_1()), to: int(m.GetPlayerid_2()), value: int(m.GetValue())})
			return nil
		}
		// v4.20.0: a team pressed the glyph; playerid_1 is the team
		if m.GetType() == dota.DOTA_CHAT_MESSAGE_CHAT_MESSAGE_GLYPH_USED {
			if team := glyphTeam(m.GetPlayerid_1()); team != "" && state.GameStartTime > 0 {
				state.Obj.Glyphs = append(state.Obj.Glyphs, GlyphEvent{T: math.Round(state.entityActual()*10) / 10, Team: team})
			}
			return nil
		}
		// v4.11.0: a Tormentor killed. A team the value does not name falls back to the killer's side.
		if m.GetType() == dota.DOTA_CHAT_MESSAGE_CHAT_MESSAGE_MINIBOSS_KILL {
			ev := tormentorKill(state.ActualGameSeconds(state.GameTime()), int32(m.GetValue()), m.GetPlayerid_1())
			if ev.Team == "" && ev.Killer >= 0 && state.Players[ev.Killer] != nil {
				ev.Team = "dire"
				if state.Players[ev.Killer].IsRadiant {
					ev.Team = "radiant"
				}
			}
			if ev.Team != "" {
				state.TormentorKills = append(state.TormentorKills, ev)
			}
			return nil
		}
		var kind string
		switch m.GetType() {
		case dota.DOTA_CHAT_MESSAGE_CHAT_MESSAGE_AEGIS:
			kind = "taken"
		case dota.DOTA_CHAT_MESSAGE_CHAT_MESSAGE_AEGIS_STOLEN:
			kind = "stolen"
		case dota.DOTA_CHAT_MESSAGE_CHAT_MESSAGE_DENIED_AEGIS:
			kind = "denied"
		default:
			return nil
		}
		pid := int(m.GetPlayerid_1())
		if pid >= 0 && pid < 10 {
			state.AegisEvents = append(state.AegisEvents, AegisEvent{
				Time:      state.ActualGameSeconds(state.GameTime()),
				PlayerIdx: pid,
				Event:     kind,
			})
		}
		return nil
	})

	// v4.20.0: the modifier that made each illusion names its item or ability (objectives.go)
	p.OnModifierTableEntry(func(m *dota.CDOTAModifierBuffTableEntry) error {
		state.illusionModifier(m)
		return nil
	})

	p.Callbacks.OnCMsgDOTACombatLogEntry(func(m *dota.CMsgDOTACombatLogEntry) error {
		gameTime := float64(m.GetTimestamp())
		actualTime := state.ActualGameSeconds(gameTime) // 0 = horn
		logType := m.GetType()

		// claudedashboard diagnostic (CD_DEBUG_PREHORN=1): the parsed output holds no event before the horn —
		// no starting purchases, no wards, no smokes (159 maps checked). This records what the combat log
		// actually delivers so the cause can be seen on a real .dem: the first entries, their raw timestamps,
		// and whether GameStartTime was known at that moment.
		if debugPreHorn {
			preHornSeen++
			if preHornSeen <= 12 || (gameTime < 0 && preHornNegative < 12) {
				if gameTime < 0 {
					preHornNegative++
				}
				fmt.Fprintf(os.Stderr, "[prehorn] #%d type=%v raw=%.2f actual=%.2f gameStart=%.2f target=%q value=%q\n",
					preHornSeen, logType, gameTime, actualTime, state.GameStartTime,
					state.LookupName(m.GetTargetName()), state.LookupName(m.GetValue()))
			}
			if gameTime < preHornMinRaw {
				preHornMinRaw = gameTime
			}
			if actualTime < preHornMinActual {
				preHornMinActual = actualTime
			}
		}

		// HornTick: first combat-log event at or after horn (game-clock >= 0)
		// once GameStartTime is known. Combat-log entries arrive every server
		// tick during gameplay so this lands within ~33ms of true horn. We
		// store the server tick (p.NetTick) — not p.Tick — because tick × the
		// interval from CSVCMsg_ServerInfo must yield server-time, which is
		// what GameStartTime is denominated in.
		if state.HornTick == 0 && state.GameStartTime > 0 && actualTime >= 0 {
			state.HornTick = p.NetTick
		}

		// v4.6.0: keep the entity-tick → combat-log axis offset calibrated
		// (see EntityAxisOffset). Combat entries fire every server tick
		// during gameplay, so this tracks pause-induced drift continuously.
		if state.GameStartTime > 0 {
			state.EntityAxisOffset = actualTime - state.ActualGameSeconds(state.GameTime())
		}

		switch logType {
		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_DEATH:
			targetName := state.LookupName(m.GetTargetName())
			attackerName := state.LookupName(m.GetAttackerName())
			state.recordIllusionKill(m, actualTime, attackerName, targetName) // v4.20.0

			// Deward attribution (v4.3.0): ward убит, если это не естественное
			// истечение (attacker == target = ward "сам себя").
			if isWardDeward(targetName, attackerName) {
				killerIdx := heroNameToPlayerIndex(attackerName, state)
				if killerIdx >= 0 && killerIdx < 10 {
					state.Players[killerIdx].WardsDewarded++
					// v4.13.0: the event behind the count; its bounty comes from Valve's announcement (dewardBounties)
					wardType := "observer"
					if targetName == "npc_dota_sentry_wards" {
						wardType = "sentry"
					}
					denied := m.GetAttackerTeam() >= 2 && m.GetAttackerTeam() == m.GetTargetTeam()
					state.Players[killerIdx].Dewards = append(state.Players[killerIdx].Dewards, DewardEvent{Time: actualTime, WardType: wardType, GoldTo: -1, Denied: denied})
				}
				// v4.7.0: remember the kill so finalizeWard can stamp
				// Killed=true on the ward whose entity deletion follows.
				wt := 0
				if targetName == "npc_dota_sentry_wards" {
					wt = 1
				}
				state.PendingDewards = append(state.PendingDewards, pendingDeward{t: actualTime, wardType: wt})
			}

			// v4.13.0: a neutral's death and whose unit landed it (an illusion's or a summon's owner), for the stack
			// outcomes; the killer's hero cell tells two camps' deaths in one tick apart
			if isNeutralCreepName(targetName) && state.GameStartTime > 0 {
				nd := neutDeath{t: actualTime, species: strings.TrimPrefix(targetName, "npc_dota_neutral_"), owner: state.damageOwner(m, attackerName)}
				if nd.owner >= 0 && nd.owner < 10 {
					nd.hx, nd.hy = state.RealPos[nd.owner][0], state.RealPos[nd.owner][1]
				} else {
					nd.owner = -1
				}
				state.NeutDeaths = append(state.NeutDeaths, nd)
			}

			// an illusion's death is no death and no kill; a kill counts for the owner of the unit that landed it
			if strings.Contains(targetName, "hero") && !m.GetIsTargetIllusion() {
				targetIdx := heroNameToPlayerIndex(targetName, state)
				attackerIdx := state.damageOwner(m, attackerName)
				// v4.10.1: a player dies once per tick — when one Meepo dies the others die with him, each logged
				// with Meepo as the attacker (nothing below the hero block applies to a hero target)
				if targetIdx >= 0 && targetIdx < 10 && linkedDeath(state.Players[targetIdx].DeathEvents, actualTime, targetIdx, attackerIdx) {
					break
				}
				// a death credited to the dying player himself is no kill and has no assists (a Meepo clone's
				// entry lists the enemies near it); alone it is a suicide and stays a death
				selfDeath := attackerIdx >= 0 && attackerIdx == targetIdx
				// an Aegis or Reincarnation death: kept as an event, flagged; no assists, no lane counts
				reincarnated := m.GetWillReincarnate()

				// Extract assist player indices from protobuf
				var assistIndices []int
				assistPlayers := m.GetAssistPlayers()
				if len(assistPlayers) > 0 {
					// the combat log lists the killer among the assists; his assist count does not grow
					for _, apIdx := range assistPlayers {
						idx := int(apIdx)
						if idx >= 0 && idx < 10 && idx != attackerIdx {
							assistIndices = append(assistIndices, idx)
						}
					}
				} else {
					// Legacy fallback: assist_player0..3
					for _, ap := range []uint32{m.GetAssistPlayer0(), m.GetAssistPlayer1(), m.GetAssistPlayer2(), m.GetAssistPlayer3()} {
						if ap > 0 && int(ap) < 10 {
							assistIndices = append(assistIndices, int(ap))
						}
					}
				}
				if selfDeath {
					assistIndices = nil
				}

				if targetIdx >= 0 && targetIdx < 10 {
					// a real death replaces the clones' logged before it in the same tick, with what they took
					var dropped []DeathEvent
					if !selfDeath {
						state.Players[targetIdx].DeathEvents, dropped = dropSelfDeaths(state.Players[targetIdx].DeathEvents, actualTime, targetIdx)
						for _, d := range dropped {
							if d.Time >= 0 && d.Time < 600 && !d.Reincarnated {
								state.Players[targetIdx].LaneDeaths--
							}
						}
					}
					state.Players[targetIdx].Deaths++

					// Compute nearby heroes at death for coaching patterns
					deathX := state.Players[targetIdx].LastPosX
					deathY := state.Players[targetIdx].LastPosY
					targetIsRadiant := state.Players[targetIdx].IsRadiant
					const deathProximity = 30.0 // ~1200 game units, approx spell range
					var nearbyAllies, nearbyEnemies []int
					for j := 0; j < 10; j++ {
						if j == targetIdx {
							continue
						}
						jp := state.Players[j]
						if jp.LastPosX == 0 && jp.LastPosY == 0 {
							continue
						}
						dx := jp.LastPosX - deathX
						dy := jp.LastPosY - deathY
						dist := math.Sqrt(dx*dx + dy*dy)
						if dist <= deathProximity {
							if jp.IsRadiant == targetIsRadiant {
								nearbyAllies = append(nearbyAllies, j)
							} else {
								nearbyEnemies = append(nearbyEnemies, j)
							}
						}
					}

					// Apply pending gold loss (GOLD event fires before DEATH in combat log)
					goldLost := 0
					pending := state.PendingGoldLost[targetIdx]
					if pending.GoldLost > 0 && actualTime-pending.Time < 2.0 && actualTime-pending.Time >= -0.5 {
						goldLost = pending.GoldLost
						state.PendingGoldLost[targetIdx] = PendingGoldLoss{} // clear
					}
					for _, d := range dropped {
						if goldLost == 0 {
							goldLost = d.GoldLost
						}
					}

					state.Players[targetIdx].DeathEvents = append(state.Players[targetIdx].DeathEvents, DeathEvent{
						Time:            actualTime,
						Killer:          attackerIdx,
						KillerName:      attackerName,
						Assists:         assistIndices,
						PositionX:       deathX,
						PositionY:       deathY,
						NetworthAtDeath: state.Players[targetIdx].NetWorth,
						HadTP:           state.Players[targetIdx].CurrentHasTP,
						NearbyAllies:    nearbyAllies,
						NearbyEnemies:   nearbyEnemies,
						TimeDead:        respawnTime(state.Players[targetIdx].Level),
						GoldLost:        goldLost,
						Reincarnated:    reincarnated,
					})
					if actualTime >= 0 && actualTime < 600 && !reincarnated {
						state.Players[targetIdx].LaneDeaths++
					}
				}

				// Track assists (total + events + lane)
				for _, aIdx := range assistIndices {
					if aIdx >= 0 && aIdx < 10 && !reincarnated {
						state.Players[aIdx].Assists++
						state.Players[aIdx].AssistEvents = append(state.Players[aIdx].AssistEvents, AssistEvent{
							Time:   actualTime,
							Target: targetIdx,
						})
						if actualTime >= 0 && actualTime < 600 {
							state.Players[aIdx].LaneAssists++
						}
					}
				}

				if attackerIdx >= 0 && attackerIdx < 10 && !selfDeath {
					state.Players[attackerIdx].Kills++
					state.Players[attackerIdx].KillEvents = append(state.Players[attackerIdx].KillEvents, KillEvent{
						Time:         actualTime,
						Target:       targetIdx,
						TargetName:   targetName,
						Reincarnated: reincarnated,
					})
					if actualTime >= 0 && actualTime < 600 && !reincarnated {
						state.Players[attackerIdx].LaneKills++
					}
				}
			}
			
			// Track Roshan death via combat log (exact match, deduplicate within 10s window)
			if targetName == "npc_dota_roshan" {
				isDuplicate := false
				for _, prev := range state.RoshanKills {
					if actualTime-prev.Time < 10 && actualTime-prev.Time > -10 {
						isDuplicate = true
						break
					}
				}
				if !isDuplicate {
					// a summon's last hit is its owner's (Lycan's wolves took Roshan for radiant, read as dire before)
					killerIdx := state.damageOwner(m, attackerName)
					team := "dire"
					if killerIdx >= 0 && killerIdx < 10 && state.Players[killerIdx].IsRadiant {
						team = "radiant"
					}
					state.RoshanKills = append(state.RoshanKills, RoshanEvent{
						Time:   actualTime,
						Killer: killerIdx,
						Team:   team,
					})
				}
			}

			// Track building deaths
			if strings.Contains(targetName, "tower") || strings.Contains(targetName, "rax") ||
			   strings.Contains(targetName, "barracks") || strings.Contains(targetName, "fort") {
				isRadiantBuilding := strings.Contains(targetName, "goodguys")
				killerPlayerIdx := state.damageOwner(m, attackerName)
				state.BuildingKills = append(state.BuildingKills, BuildingEvent{
					Time:         actualTime,
					Building:     targetName,
					IsRadiant:    isRadiantBuilding,
					Killer:       attackerName,
					KillerPlayer: killerPlayerIdx,
				})
			}

			// Track creep kills: lane vs jungle (for coaching pattern P-014)
			if owner := state.damageOwner(m, attackerName); owner >= 0 {
				isLaneCreep := strings.Contains(targetName, "npc_dota_creep_goodguys") ||
					strings.Contains(targetName, "npc_dota_creep_badguys") ||
					strings.Contains(targetName, "npc_dota_goodguys_siege") ||
					strings.Contains(targetName, "npc_dota_badguys_siege")
				isJungleCreep := strings.Contains(targetName, "npc_dota_neutral_")

				if isLaneCreep || isJungleCreep {
					atkIdx := owner
					if atkIdx >= 0 && atkIdx < 10 {
						state.recordCreepKill(m, actualTime, atkIdx, attackerName, targetName) // v4.21.0
						if isLaneCreep {
							state.Players[atkIdx].LaneCreepKills++
							if actualTime < 600 {
								state.Players[atkIdx].LaneCreepsPre10++
							} else if actualTime < 1500 {
								state.Players[atkIdx].LaneCreeps10to25++
							} else {
								state.Players[atkIdx].LaneCreeps25Plus++
							}
						}
						if isJungleCreep {
							state.Players[atkIdx].JungleCreepKills++
							if actualTime < 600 {
								state.Players[atkIdx].JungleCreepsPre10++
							} else if actualTime < 1500 {
								state.Players[atkIdx].JungleCreeps10to25++
							} else {
								state.Players[atkIdx].JungleCreeps25Plus++
							}
						}
					}
				}
			}

			// v4.6.0: pull signal — the lane wave fighting neutrals, both
			// directions (neutral dies to lane creeps / lane creep dies to
			// neutrals). Hero-killed neutrals alone are jungling, not a pull.
			// Collected slightly past 12:00 so clusters near the edge close.
			if actualTime >= 0 && actualTime <= 780 {
				if isLaneCreepName(attackerName) && isNeutralCreepName(targetName) {
					state.PullDeaths = append(state.PullDeaths, pullDeathRec{
						T: actualTime, Radiant: strings.Contains(attackerName, "goodguys")})
				} else if isNeutralCreepName(attackerName) && isLaneCreepName(targetName) {
					state.PullDeaths = append(state.PullDeaths, pullDeathRec{
						T: actualTime, Radiant: strings.Contains(targetName, "goodguys"), CreepDied: true})
				}
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_PURCHASE:
			targetName := state.LookupName(m.GetTargetName())
			valueName := state.LookupName(m.GetValue())
			playerIdx := heroNameToPlayerIndex(targetName, state)

			if valueName == "item_ward_dispenser" {
				// v4.10.0: not a purchase — an observer and a sentry in one slot combine into it, and the combat log
				// logs the combine next to the ward actually bought (OpenDota's purchase_log leaves it out too)
			} else if playerIdx >= 0 && playerIdx < 10 && state.GameStartTime == 0 && actualTime <= state.Players[playerIdx].StartingT &&
				state.Players[playerIdx].StartingLeft[valueName] > 0 {
				// bought before the inventory was read, logged after it: already in the starting items
				state.Players[playerIdx].StartingLeft[valueName]--
			} else if playerIdx >= 0 && playerIdx < 10 {
				state.Players[playerIdx].ItemPurchases = append(state.Players[playerIdx].ItemPurchases, ItemPurchase{
					Time:     actualTime,
					ItemName: valueName,
					ItemID:   itemNameToID[valueName],
				})
			} else if strings.HasPrefix(targetName, "npc_dota_hero_") {
				// v4.10.0: a starting item bought in the strategy phase, before the hero is mapped to a player —
				// it was dropped, so no pre-horn purchase ever reached the output; it waits for the mapping
				state.PendingPurchases = append(state.PendingPurchases, PendingPurchase{Time: actualTime, Hero: targetName, Item: valueName})
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_DAMAGE:
			attackerName := state.LookupName(m.GetAttackerName())
			targetName := state.LookupName(m.GetTargetName())
			damage := int(m.GetValue())
			damageType := m.GetDamageType()
			state.recordDamage(m, actualTime, attackerName, targetName, damage, damageType)
			state.recordIllusionDamage(m, actualTime, attackerName, targetName, damage) // v4.20.0
			if damage > 0 {
				if owner := state.damageOwner(m, attackerName); owner >= 0 && owner < 10 && state.Players[owner] != nil {
					if o := objectiveName(targetName, state.Players[owner].IsRadiant); o != "" {
						state.ObjectiveHits = append(state.ObjectiveHits, objectiveHit{T: actualTime, A: owner, O: o, D: damage})
					}
				}
			}

			// hero_damage and the per-target report count as Valve's scoreboard does (checked against
			// OpenDota's hero_damage on 70 players, exact for 65): damage to a real enemy hero — not to an
			// illusion — credited to its source (the owner of a summon, a dominated creep or an illusion, even an
			// enemy-hero illusion of Reflection/Disruption/Wall of Replica); Sunder swaps HP, it is not damage.
			if owner := state.damageOwner(m, attackerName); owner >= 0 && damage > 0 && !m.GetIsTargetIllusion() &&
				strings.HasPrefix(targetName, "npc_dota_hero_") && state.LookupName(m.GetInflictorName()) != "terrorblade_sunder" {
				if victim := heroNameToPlayerIndex(targetName, state); victim >= 0 && victim < 10 &&
					state.Players[owner].IsRadiant != state.Players[victim].IsRadiant {
					state.Players[owner].HeroDamage += damage
					if state.Players[owner].DamageByTarget[victim] == nil {
						state.Players[owner].DamageByTarget[victim] = &DamageTarget{Target: victim}
					}
					switch damageType {
					case 1:
						state.Players[owner].DamageByTarget[victim].PhysicalDamage += damage
					case 2:
						state.Players[owner].DamageByTarget[victim].MagicalDamage += damage
					case 4:
						state.Players[owner].DamageByTarget[victim].PureDamage += damage
					}
				}
			}
			// v4.10.1: Valve's hero damage counts the hits on a Spirit Bear too (its death is no kill); the per-target
			// report stays the heroes' — damage to the bear is not damage to Lone Druid
			if owner := state.damageOwner(m, attackerName); owner >= 0 && damage > 0 && !m.GetIsTargetIllusion() && isSpiritBear(targetName) {
				if victim := state.damageVictim(targetName, state.LookupName(m.GetTargetSourceName())); victim >= 0 && victim < 10 &&
					state.Players[owner].IsRadiant != state.Players[victim].IsRadiant {
					state.Players[owner].HeroDamage += damage
				}
			}

			if strings.Contains(targetName, "hero") && strings.Contains(attackerName, "hero") {
				attackerIdx := heroNameToPlayerIndex(attackerName, state)
				targetIdx := heroNameToPlayerIndex(targetName, state)

				// hero_damage = damage dealt to *enemy* heroes only (OpenDota
				// definition). Skip self-damage and ally-damage.
				isEnemyHero := attackerIdx >= 0 && attackerIdx < 10 &&
					targetIdx >= 0 && targetIdx < 10 &&
					attackerIdx != targetIdx &&
					state.Players[attackerIdx].IsRadiant != state.Players[targetIdx].IsRadiant

				if isEnemyHero {
					// Lane damage taken (victim side): enemy-hero damage the target
					// eats before 5:00 — inverse of LaneHarassCount; surfaces poor
					// lane standing ("how much you get punished on the lane").
					if actualTime < 300 {
						state.Players[targetIdx].LaneDamageTakenPre5 += damage
					}

					if damageType == 1 { // Physical
						// Харасс: долетевший физурон по герою на линии
						if actualTime > 60 && actualTime < 600 {
							state.Players[attackerIdx].LaneHarassCount++
						}
						// v4.4.4: урон долетел → недавние attack-ордера этой
						// пары были харассом, из реагро-кандидатов убираем
						kept := state.PendingAggro[:0]
						for _, pd := range state.PendingAggro {
							if pd.player == attackerIdx && pd.target == targetIdx &&
								actualTime >= pd.t && actualTime-pd.t <= 1.5 {
								continue
							}
							kept = append(kept, pd)
						}
						state.PendingAggro = kept
					}
				}

				// v4.4.0: near-death timeline — the raw signal for clutch-escape
				// detection. GetHealth() is the target's HP AFTER this hit;
				// MaxHealth comes from the hero entity scan. Illusions excluded
				// (they die at low HP constantly), one event per 5s window.
				// Hero-attacker hits only (this branch) — enough for clutch
				// moments, tower/creep chip is not tracked here.
				if targetIdx >= 0 && targetIdx < 10 && !m.GetIsTargetIllusion() {
					tp := state.Players[targetIdx]
					if hp := int(m.GetHealth()); hp > 0 && tp.MaxHealth > 0 {
						if pct := hp * 100 / tp.MaxHealth; pct <= 20 &&
							actualTime-tp.LastNearDeathTime >= 5 {
							tp.LastNearDeathTime = actualTime
							ev := NearDeathEvent{Time: actualTime, HpPct: pct}
							if attackerIdx >= 0 && attackerIdx < 10 {
								ev.Attacker = strings.TrimPrefix(attackerName, "npc_dota_hero_")
							}
							tp.NearDeathEvents = append(tp.NearDeathEvents, ev)
						}
					}
				}

				// Track damage received by target (any hero→hero, even ally —
				// this is the inverse view, useful for separate analysis).
				// v4.10.0: not the damage the hero's illusions took.
				if targetIdx >= 0 && targetIdx < 10 && !m.GetIsTargetIllusion() {
					switch damageType {
					case 1:
						state.Players[targetIdx].DamageReceivedPhysical += damage
					case 2:
						state.Players[targetIdx].DamageReceivedMagical += damage
					case 4:
						state.Players[targetIdx].DamageReceivedPure += damage
					}
				}
			}

			// tower_damage = damage by hero to *enemy* buildings only.
			// OpenDota lumps tower/rax/ancient/fort under tower_damage, but
			// excludes ally-side damage (e.g. teammate's tower hit by AoE).
			if isBuildingTarget(targetName) {
				// credited like hero damage: Shadow Shaman's wards and Nature's Prophet's treants are their towers' damage
				attackerIdx := state.damageOwner(m, attackerName)
				if attackerIdx >= 0 && attackerIdx < 10 {
					if isRad, ok := buildingIsRadiant(targetName); ok && isRad != state.Players[attackerIdx].IsRadiant {
						state.Players[attackerIdx].TowerDamage += damage
						// v4.6.0: timestamped for HG episode outcome windows.
						state.Players[attackerIdx].BuildingDamageTimes = append(
							state.Players[attackerIdx].BuildingDamageTimes, bdEvent{T: actualTime, Dmg: damage})
					}
				}
			}

			// v4.12.0: the whole game's hero hits on neutrals, by camp — the camp kind and tier for camp bans
			if strings.HasPrefix(attackerName, "npc_dota_hero_") && isNeutralCreepName(targetName) && !m.GetIsAttackerIllusion() {
				if idx := heroNameToPlayerIndex(attackerName, state); idx >= 0 && idx < 10 {
					if ci := nearestCampIdx(state, state.RealPos[idx][0], state.RealPos[idx][1], 4); ci >= 0 {
						for len(state.SpawnHits) < len(state.CampSpawners) {
							state.SpawnHits = append(state.SpawnHits, nil)
						}
						if state.SpawnHits[ci] == nil {
							state.SpawnHits[ci] = map[string]int{}
						}
						state.SpawnHits[ci][strings.TrimPrefix(targetName, "npc_dota_neutral_")]++
					}
				}
			}

			// v4.6.0: hero->neutral pokes — the pull aggro signal ("первая
			// тычка") and the camp-tier vote source. Real heroes only.
			if actualTime >= -30 && actualTime <= 780 &&
				strings.HasPrefix(attackerName, "npc_dota_hero_") &&
				isNeutralCreepName(targetName) && !m.GetIsAttackerIllusion() {
				if idx := heroNameToPlayerIndex(attackerName, state); idx >= 0 && idx < 10 {
					state.HeroNeutHits = append(state.HeroNeutHits, neutHit{
						T:       actualTime,
						Player:  idx,
						X:       state.RealPos[idx][0],
						Y:       state.RealPos[idx][1],
						Species: strings.TrimPrefix(targetName, "npc_dota_neutral_"),
					})
				}
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_HEAL:
			attackerName := state.LookupName(m.GetAttackerName())
			targetName := state.LookupName(m.GetTargetName())
			value := int(m.GetValue())
			state.recordHeal(m, actualTime, attackerName, targetName, value) // v4.20.0
			// Credit a summon's logged heals to its owner. Passive regeneration can be absent (see scoreboard.go).
			attackerIdx := state.damageOwner(m, attackerName)
			targetIdx := heroNameToPlayerIndex(targetName, state)
			// hero_healing = healing applied to *allied* heroes excluding self,
			// to match OpenDota's definition. Skip self-heal, non-hero targets,
			// regen, and enemy heroes.
			if attackerIdx >= 0 && attackerIdx < 10 &&
				strings.Contains(targetName, "hero") &&
				attackerIdx != targetIdx &&
				targetIdx >= 0 && targetIdx < 10 &&
				state.Players[attackerIdx].IsRadiant == state.Players[targetIdx].IsRadiant {
				state.Players[attackerIdx].HeroHealing += value
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_ABILITY:
			attackerName := state.LookupName(m.GetAttackerName())
			abilityName := state.LookupName(m.GetInflictorName())
			attackerIdx := heroNameToPlayerIndex(attackerName, state)
			if attackerIdx >= 0 && attackerIdx < 10 && abilityName != "" && !state.illusionEcho(m, attackerIdx) {
				state.Players[attackerIdx].AbilityCasts[abilityName]++
				// v4.4.0: timestamped cast timeline. Toggles are excluded —
				// armlet/treads-style spam would drown the real casts.
				if !m.GetIsAbilityToggleOn() && !m.GetIsAbilityToggleOff() &&
					len(state.Players[attackerIdx].AbilityCastEvents) < 3000 {
					ev := AbilityCastEvent{
						Time:       actualTime,
						Ability:    abilityName,
						IsUltimate: m.GetIsUltimateAbility(),
						IsStolen:   m.GetInflictorIsStolenAbility() || state.stolenNow[attackerIdx][abilityName],
					}
					targetName := state.LookupName(m.GetTargetName())
					if strings.Contains(targetName, "hero") && !m.GetIsTargetIllusion() {
						if targetName == attackerName {
							ev.TargetSelf = true
						} else {
							ev.TargetHero = strings.TrimPrefix(targetName, "npc_dota_hero_")
						}
					}
					state.Players[attackerIdx].AbilityCastEvents = append(
						state.Players[attackerIdx].AbilityCastEvents, ev)
				}
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_MODIFIER_ADD:
			targetName := state.LookupName(m.GetTargetName())
			modifierName := state.LookupName(m.GetInflictorName())
			state.recordModifier(m, actualTime, true)

			// Track stun duration dealt (from modifier events, not damage)
			stunDur := float64(m.GetStunDuration())
			if stunDur > 0 && strings.Contains(targetName, "hero") {
				attackerName := state.LookupName(m.GetAttackerName())
				attackerIdx := heroNameToPlayerIndex(attackerName, state)
				if attackerIdx >= 0 && attackerIdx < 10 {
					state.Players[attackerIdx].StunDurationDealt += stunDur

					// v4.6.0: laning-window stun applications on ENEMY heroes
					// feed the stun-combo detector. Same modifier-event source
					// as stunDurationDealt — one source of truth for control.
					targetIdx := heroNameToPlayerIndex(targetName, state)
					if actualTime >= 0 && actualTime < 600 &&
						targetIdx >= 0 && targetIdx < 10 && targetIdx != attackerIdx &&
						state.Players[attackerIdx].IsRadiant != state.Players[targetIdx].IsRadiant {
						ability := state.LookupName(m.GetModifierAbility())
						if ability == "" || ability == "dota_unknown" || strings.HasPrefix(ability, "unknown_") {
							ability = modifierName
						}
						state.StunApps = append(state.StunApps, stunApp{
							T:             actualTime,
							Attacker:      attackerIdx,
							Target:        targetIdx,
							Dur:           stunDur,
							Ability:       ability,
							AttackerShort: strings.TrimPrefix(attackerName, "npc_dota_hero_"),
							TargetShort:   strings.TrimPrefix(targetName, "npc_dota_hero_"),
						})
					}
				}
			}

			// Track TP scroll / travel boots usage. Both apply
			// modifier_teleporting, so we have to disambiguate via the
			// modifier_ability field — otherwise hero ult teleports
			// (Nature's Prophet, Boots of Travel, Spirit Breaker charge,
			// etc.) get counted as TP scrolls and inflate the metric
			// dramatically (NP can show 50+ "TPs" in a 30-min game).
			if modifierName == "modifier_teleporting" && strings.Contains(targetName, "hero") {
				modAbility := state.LookupName(m.GetModifierAbility())
				isItemTP := modAbility == "item_tpscroll" ||
					strings.Contains(modAbility, "travel_boots")
				if isItemTP {
					targetIdx := heroNameToPlayerIndex(targetName, state)
					if targetIdx >= 0 && targetIdx < 10 {
						state.Players[targetIdx].TPCount++
					}
				}
			}
			
			// Track smoke usage. Counter оставляем для back-compat; параллельно
			// копим raw events для group detection в buildMatchOutput.
			if modifierName == "modifier_smoke_of_deceit" && strings.Contains(targetName, "hero") {
				targetIdx := heroNameToPlayerIndex(targetName, state)
				if targetIdx >= 0 && targetIdx < 10 {
					state.Players[targetIdx].SmokeCount++
					state.SmokeModifierAdds = append(state.SmokeModifierAdds, SmokeModifierAdd{
						Time:      actualTime,
						PlayerIdx: targetIdx,
					})
				}
			}

			// Track rune pickups from modifier buffs (since combat log type 21 doesn't fire)
			if runeType, isRune := runeModifierToType[modifierName]; isRune && strings.Contains(targetName, "hero") {
				targetIdx := heroNameToPlayerIndex(targetName, state)
				if targetIdx >= 0 && targetIdx < 10 {
					state.Players[targetIdx].Runes = append(state.Players[targetIdx].Runes, RuneEvent{
						Time:     actualTime,
						RuneType: runeType,
						Action:   1, // pickup
					})
				}
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_MODIFIER_REMOVE:
			// v4.7.0: the end of each hero's smoke. Expiry, proximity reveal
			// and death all fire the same REMOVE — kept raw, disambiguated by
			// the web layer.
			state.recordModifier(m, actualTime, false)
			targetName := state.LookupName(m.GetTargetName())
			modifierName := state.LookupName(m.GetInflictorName())
			if modifierName == "modifier_smoke_of_deceit" && strings.Contains(targetName, "hero") {
				targetIdx := heroNameToPlayerIndex(targetName, state)
				if targetIdx >= 0 && targetIdx < 10 {
					state.SmokeModifierRemoves = append(state.SmokeModifierRemoves, SmokeModifierAdd{
						Time:      actualTime,
						PlayerIdx: targetIdx,
					})
				}
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_GOLD:
			targetName := state.LookupName(m.GetTargetName())
			gold := int(int32(m.GetValue())) // Cast via int32 to handle negative gold (purchases, death penalty)
			goldReason := m.GetGoldReason()
			playerIdx := heroNameToPlayerIndex(targetName, state)
			if playerIdx >= 0 && playerIdx < 10 {
				state.Players[playerIdx].Gold += gold
			}
			// v4.13.0: the gold of a neutral kill (14) and of a ward kill (20); v4.21.0: of a lane creep kill (13) and of
			// Hand of Midas (23)
			if (goldReason == 13 || goldReason == 14 || goldReason == 20 || goldReason == 23) && playerIdx >= 0 && playerIdx < 10 && state.GameStartTime > 0 {
				g := goldTick{t: actualTime, player: playerIdx, gold: gold}
				switch goldReason {
				case 13:
					state.CreepGold = append(state.CreepGold, g)
				case 23:
					state.MidasGold = append(state.MidasGold, g)
				case 14:
					state.NeutGold = append(state.NeutGold, g)
				default:
					state.WardGold = append(state.WardGold, g)
				}
			}
			// Track bounty rune gold (gold_reason=17) for pickup confirmation
			if goldReason == 17 && playerIdx >= 0 && playerIdx < 10 {
				state.BountyGoldEvents = append(state.BountyGoldEvents, BountyGoldEvent{
					Time:      actualTime,
					PlayerIdx: playerIdx,
					Gold:      gold,
				})
			}
			// Track death gold penalty (gold_reason=1)
			// GOLD event fires BEFORE DEATH event in combat log, so we store pending penalties
			// and apply them when the DEATH event is created
			if goldReason == 1 && playerIdx >= 0 && playerIdx < 10 && gold < 0 {
				state.PendingGoldLost[playerIdx] = PendingGoldLoss{
					Time:     actualTime,
					GoldLost: -gold,
				}
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_XP:
			targetName := state.LookupName(m.GetTargetName())
			xp := int(m.GetValue())
			playerIdx := heroNameToPlayerIndex(targetName, state)
			if playerIdx >= 0 && playerIdx < 10 {
				state.Players[playerIdx].XP += xp
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_BUYBACK:
			// Value field contains player slot (0-9)
			playerIdx := int(m.GetValue())
			if playerIdx >= 0 && playerIdx < 10 {
				state.Buybacks = append(state.Buybacks, BuybackEvent{
					Time:     actualTime,
					PlayerID: playerIdx,
				})
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_PICKUP_RUNE:
			// Attacker = hero who picks up, Target = rune entity.
			// NOTE: this combat-log type doesn't fire in current Dota replays
			// (kept for backwards compat); actual pickup attribution happens
			// in the entity-destroyed handler (~line 1693).
			heroName := state.LookupName(m.GetAttackerName())
			runeType := int(m.GetRuneType())
			playerIdx := heroNameToPlayerIndex(heroName, state)
			if playerIdx >= 0 && playerIdx < 10 {
				state.Players[playerIdx].Runes = append(state.Players[playerIdx].Runes, RuneEvent{
					Time:     actualTime,
					RuneType: runeType,
					Action:   1, // pickup
				})
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_ITEM:
			// Track active item usage (BKB activations, PT toggles, etc.)
			heroName := state.LookupName(m.GetAttackerName())
			itemName := state.LookupName(m.GetInflictorName())
			playerIdx := heroNameToPlayerIndex(heroName, state)
			if playerIdx >= 0 && playerIdx < 10 && itemName != "" && !state.illusionEcho(m, playerIdx) {
				if state.Players[playerIdx].ItemUsage == nil {
					state.Players[playerIdx].ItemUsage = make(map[string]int)
				}
				state.Players[playerIdx].ItemUsage[itemName]++
				// v4.4.0: timestamped item-use timeline. Power Treads stat
				// switching fires ITEM events WITHOUT toggle flags (observed:
				// 87 "uses" per game) — excluded by name; armlet toggling is
				// kept deliberately (clutch micro signal).
				if !m.GetIsAbilityToggleOn() && !m.GetIsAbilityToggleOff() &&
					itemName != "item_power_treads" &&
					len(state.Players[playerIdx].ItemCastEvents) < 3000 {
					ev := ItemCastEvent{Time: actualTime, Item: itemName}
					targetName := state.LookupName(m.GetTargetName())
					if strings.Contains(targetName, "hero") && !m.GetIsTargetIllusion() {
						if targetName == heroName {
							ev.TargetSelf = true
						} else {
							ev.TargetHero = strings.TrimPrefix(targetName, "npc_dota_hero_")
						}
					}
					state.Players[playerIdx].ItemCastEvents = append(
						state.Players[playerIdx].ItemCastEvents, ev)
				}
			}

		case dota.DOTA_COMBATLOG_TYPES_DOTA_COMBATLOG_NEUTRAL_CAMP_STACK:
			// Track camp stacking events
			heroName := state.LookupName(m.GetAttackerName())
			stackCount := int(m.GetStackCount())
			playerIdx := heroNameToPlayerIndex(heroName, state)
			if playerIdx >= 0 && playerIdx < 10 {
				state.Players[playerIdx].CampStacks = append(state.Players[playerIdx].CampStacks, CampStack{
					Time:       actualTime,
					StackCount: stackCount,
				})
			}
		}

		return nil
	})

	// Entity callback
	p.OnEntity(func(e *manta.Entity, op manta.EntityOp) error {
		state.CurrentTick = p.NetTick

		// Ward lifecycle: фиксируем удаление (истечение/снос) ДО early-return,
		// т.к. чистый EntityOpDeleted ниже выходит сразу. (v4.3.0)
		if op&manta.EntityOpDeleted != 0 {
			cn := e.GetClassName()
			if cn == "CDOTA_NPC_Observer_Ward" || cn == "CDOTA_NPC_Observer_Ward_TrueSight" {
				finalizeWard(state, e.GetIndex(), state.ActualGameSeconds(state.GameTime()))
			}
			if cn == "CDOTA_BaseNPC_Creep_Lane" || cn == "CDOTA_BaseNPC_Creep_Siege" {
				delete(state.LaneCreeps, e.GetIndex())
			}
			if strings.HasPrefix(cn, "CDOTA_Unit_Hero_") {
				delete(state.Obj.illusions, entityHandle(e)) // v4.20.0
			}
			// v4.6.0: neutral creep removed ≈ died a few seconds ago (corpse
			// decay lags the combat-log death by ~7.5s, measured). Its
			// first-seen cell identifies the camp for pull detection.
			if cn == "CDOTA_BaseNPC_Creep_Neutral" {
				if cell, tracked := state.NeutralSpawnCells[e.GetIndex()]; tracked {
					delete(state.NeutralSpawnCells, e.GetIndex())
					if state.GameStartTime > 0 {
						if t := state.entityActual(); t >= 0 && t <= 780 {
							state.NeutDeletions = append(state.NeutDeletions, neutDeletion{T: t, X: cell[0], Y: cell[1]})
							if ci, okC := state.NeutCampIdx[e.GetIndex()]; okC && ci < len(state.CampDelTimes) {
								state.CampDelTimes[ci] = append(state.CampDelTimes[ci], t)
							}
						}
					}
					delete(state.NeutCampIdx, e.GetIndex())
				}
				// v4.12.0: the whole-game occupancy for camp bans
				if li, tracked := state.SpawnNeutCamp[e.GetIndex()]; tracked {
					if li >= 0 && state.SpawnLives[li].died == 0 {
						state.SpawnLives[li].died = state.entityActual() - neutralCorpseLag
					}
					delete(state.SpawnNeutCamp, e.GetIndex())
				}
			}
		}

		if op == manta.EntityOpDeleted {
			return nil
		}

		// v4.13.0: the 1 Hz position track — every game second from the horn, as the heroes stood at its first tick
		if state.GameStartTime > 0 {
			for t := state.entityActual(); float64(state.TrackNext) <= t; state.TrackNext++ {
				state.PositionTrack = append(state.PositionTrack, trackRow(state, state.TrackNext))
			}
			// v4.15.0: the lane waves, the same seconds, to 12:00; v4.20.0: then every other second to the end
			for t := state.entityActual(); float64(state.WaveNext) <= t; state.WaveNext = nextWaveSecond(state.WaveNext) {
				state.LaneWaveTrack = append(state.LaneWaveTrack, waveRow(state, state.WaveNext))
			}
		}

		// v4.12.0: camp bans — the players' units at each minute mark, and every neutral's camp and first sight
		if state.GameStartTime > 0 && len(state.CampSpawners) > 0 {
			if t := state.entityActual(); t >= float64((state.SpawnLastMin+1)*60) {
				state.SpawnLastMin = int(t / 60)
				state.SpawnSnaps = append(state.SpawnSnaps, snapUnits(state, p, float64(state.SpawnLastMin*60)))
			}
			if op&manta.EntityOpDeleted == 0 && e.GetClassName() == "CDOTA_BaseNPC_Creep_Neutral" {
				trackSpawnNeutral(state, p, e)
			}
		}

		className := e.GetClassName()
		actualGameTime := state.ActualGameSeconds(state.GameTime())
		gameMinute := int(actualGameTime / 60.0)

		// Extract hero ID from hero entities
		// v4.4.2: per-player stacked totals live on the team-data entities
		// (m_vecDataTeam.N.m_iCampsStacked); index N maps to team slot →
		// global player index 0-4 (Radiant) / 5-9 (Dire).
		if className == "CDOTA_DataRadiant" || className == "CDOTA_DataDire" {
			offset := 0
			if className == "CDOTA_DataDire" {
				offset = 5
			}
			for i := 0; i < 5; i++ {
				if v, ok := e.GetInt32(fmt.Sprintf("m_vecDataTeam.%04d.m_iCampsStacked", i)); ok {
					// v4.6.0: event-ize the authoritative counter — each
					// increment is one completed stack at ~x:00; the camp is
					// resolved later from the stacker's position history.
					if int(v) > state.PrevCampsStacked[offset+i] && state.GameStartTime > 0 {
						for k := state.PrevCampsStacked[offset+i]; k < int(v); k++ {
							state.StackIncrs = append(state.StackIncrs, stackIncr{
								T: state.entityActual(), Player: offset + i})
						}
					}
					if int(v) > state.PrevCampsStacked[offset+i] {
						state.PrevCampsStacked[offset+i] = int(v)
					}
					state.Players[offset+i].CampsStacked = int(v)
				}
				if v, ok := e.GetInt32(fmt.Sprintf("m_vecDataTeam.%04d.m_iCreepsStacked", i)); ok {
					state.Players[offset+i].CreepsStacked = int(v)
				}
			}
		}

		if strings.HasPrefix(className, "CDOTA_Unit_Hero_") {
			if replayPlayerID, ok := e.GetUint32("m_iPlayerID"); ok {
				playerIdx := replayPlayerToIndex(replayPlayerID)

				if playerIdx >= 0 && playerIdx < 10 {
					// v4.4.4: entity→игрок для реагро-детекта по ордерам
					state.HeroEntityToPlayer[e.GetIndex()] = playerIdx
					// v4.10.0: an illusion (m_hReplicatingOtherHeroModel set: the player's own Manta or Conjure
					// copies, or another hero's copy the player controls) is not the hero — its class, health,
					// position and items were taken as the player's: in 9014199146 Terrorblade copies under
					// Grimstroke's player id left him a carry's final inventory, and a death was placed where
					// an illusion stood.
					realHero := true
					if repl, okR := e.GetUint32("m_hReplicatingOtherHeroModel"); okR && repl != 16777215 {
						realHero = false
					}
					// v4.20.0: the player's illusions, for their source (objectives.go)
					if !realHero && op&manta.EntityOpDeleted == 0 {
						state.observeIllusion(e, playerIdx)
					}
					heroName := strings.TrimPrefix(className, "CDOTA_Unit_Hero_")
					heroID := heroNameStringToID(heroName)
					if heroID > 0 && state.Players[playerIdx].HeroID == 0 && realHero {
						state.Players[playerIdx].HeroID = heroID
					}
					
					// v4.4.0: last known max HP — denominator for near-death
					// events in the combat-log damage handler.
					if maxHP, ok := e.GetInt32("m_iMaxHealth"); ok && maxHP > 0 && realHero {
						state.Players[playerIdx].MaxHealth = int(maxHP)
					}

					// Track position for lane detection
					if cellX, ok := e.GetUint64("CBodyComponent.m_cellX"); ok && realHero {
						if cellY, ok2 := e.GetUint64("CBodyComponent.m_cellY"); ok2 {
							state.Players[playerIdx].LastPosX = float64(cellX)
							state.Players[playerIdx].LastPosY = float64(cellY)

							// Store positions from 1-10 minutes for lane detection (skip fountain time)
							gt := state.ActualGameSeconds(state.GameTime())
							if state.GameStartTime > 0 && gt > 60 && gt < 600 {
								state.Players[playerIdx].LanePositions = append(
									state.Players[playerIdx].LanePositions,
									struct{ X, Y float64 }{float64(cellX), float64(cellY)},
								)
							}

							// v4.6.0: real-hero position history (~1 sample/s)
							// for pull attribution and HG episodes. Illusions
							// carry m_hReplicatingOtherHeroModel = handle of
							// the real hero; the real hero has 16777215/absent
							// (verified empirically; since v4.10.0 LastPosX above
							// skips illusions too).
							// Timestamps are projected onto the combat-log
							// axis so they match death/kill event times.
							if repl, okR := e.GetUint32("m_hReplicatingOtherHeroModel"); !okR || repl == 16777215 {
								if cellX > 0 && cellY > 0 {
									state.RealPos[playerIdx] = [2]float64{float64(cellX), float64(cellY)}
								}
								cgt := gt + state.EntityAxisOffset
								// v4.8.1: the pregame is sampled too. A smoke clicked before the
								// horn had no activation point and no route without it — the
								// point comes from PosHistory, and PosHistory started at the
								// horn. Pregame stamps are parked (cgt ≈ −10⁶) and rebased with
								// everything else when the horn arrives; the consumers that must
								// not see them are all bounded by a time window.
								if (state.GameStartTime == 0 || cgt >= 0) && cellX > 0 && cellY > 0 {
									hs := state.PosHistory[playerIdx]
									if len(hs) == 0 || cgt-hs[len(hs)-1].T >= 0.9 {
										state.PosHistory[playerIdx] = append(hs,
											posSample{T: cgt, X: float64(cellX), Y: float64(cellY)})
									}
								}
								// v4.6.0: measured dead spans (m_lifeState:
								// 0 alive, 1 dying, 2 dead). Spans open on
								// ==2 for OpenDota life_state parity.
								if lsv, okL := e.GetUint64("m_lifeState"); okL && lsv != state.LifePrev[playerIdx] {
									t := state.entityActual()
									// v4.10.0: from the dying state on (1, then 2 = dead), as OpenDota's life_state_dead
									// counts — the death animation is time out of the game too
									if lsv >= 1 && !state.DeadIsOpen[playerIdx] && state.GameStartTime > 0 {
										state.DeadIsOpen[playerIdx] = true
										state.DeadOpenT[playerIdx] = t
									} else if lsv == 0 && state.DeadIsOpen[playerIdx] {
										state.DeadIsOpen[playerIdx] = false
										// v4.10.0: a hero dead at the game's end respawned in the post-game tail;
										// the span stops at the end (it ran on to the respawn: +60-90 s)
										if state.GameEndTime > 0 {
											if end := state.ActualGameSeconds(state.GameEndTime); t > end {
												t = end
											}
										}
										if t > state.DeadOpenT[playerIdx] {
											state.DeadSpans[playerIdx] = append(state.DeadSpans[playerIdx],
												deadSpan{T0: state.DeadOpenT[playerIdx], T1: t})
										}
									}
									state.LifePrev[playerIdx] = lsv
								}
								state.sampleWide(e, state.Players[playerIdx], state.entityActual())
							}
						}
					}
					
					// Track current items. Resolve handle → entity → className live;
					// the ItemEntities cache can return stale names after entity index
					// reuse (manta recycles indexes when entities are destroyed).
					resolveItem := func(slotKey string) string {
						handle, ok := e.GetUint32(slotKey)
						if !ok || handle == 0 || handle >= 16777215 {
							return ""
						}
						entityIdx := int32(handle & 0x3FFF)
						if itemEnt := state.Parser.FindEntity(entityIdx); itemEnt != nil {
							if name := state.itemEntityName(itemEnt); name != "" {
								return name
							}
							cn := itemEnt.GetClassName()
							if strings.HasPrefix(cn, "CDOTA_Item_") {
								return normalizeEntityItemName(strings.TrimPrefix(cn, "CDOTA_Item_"))
							}
						}
						return state.ItemEntities[entityIdx]
					}
					// v4.10.0: final items frozen at the game's end, like the net worth — the post-game tail swapped
					// and dropped items (an Aegis gone, a Phantom Lancer's Bloodthorn moved out of the slots)
					if realHero && !(state.GameEndTime > 0 && state.GameTime() > state.GameEndTime) {
						for i := 0; i < 6; i++ {
							state.Players[playerIdx].FinalItems[i] = resolveItem(fmt.Sprintf("m_hItems.%04d", i))
						}
						for i := 0; i < 3; i++ {
							name := resolveItem(fmt.Sprintf("m_hItems.%04d", 6+i))
							state.Players[playerIdx].Backpack[i] = itemNameToID[name]
						}
						state.Players[playerIdx].FinalNeutral = resolveItem("m_hItems.0016")
					}
					// v4.10.0: starting items. What the hero spawns with was bought in the strategy phase, which the
					// combat log does not record (no pre-horn purchase ever reached the output); like OpenDota, the
					// first inventory seen before the horn is taken as purchases at that moment — minus the ones the
					// combat log did catch.
					if ps := state.Players[playerIdx]; realHero && !ps.StartingItemsDone && state.GameStartTime == 0 {
						var names []string
						for i := 0; i < 9; i++ {
							if n := resolveItem(fmt.Sprintf("m_hItems.%04d", i)); n != "" && n != "item_ward_dispenser" {
								names = append(names, n)
							}
						}
						if len(names) > 0 {
							ps.StartingItemsDone, ps.StartingT = true, actualGameTime
							logged := map[string]int{}
							for _, b := range ps.ItemPurchases {
								logged[b.ItemName]++
							}
							for i, b := range state.PendingPurchases {
								if heroNameToPlayerIndex(b.Hero, state) == playerIdx {
									logged[b.Item]++
									state.PendingPurchases[i].Counted = true
								}
							}
							for _, n := range names {
								if logged[n] > 0 {
									logged[n]--
									continue
								}
								ps.ItemPurchases = append(ps.ItemPurchases, ItemPurchase{Time: actualGameTime, ItemName: n, ItemID: itemNameToID[n]})
								if ps.StartingLeft == nil {
									ps.StartingLeft = map[string]int{}
								}
								ps.StartingLeft[n]++
							}
						}
					}

					// Track TP scroll in dedicated slot 15 (Dota 2 7.23+)
					if !realHero {
						// an illusion's TP slot says nothing about the hero's
					} else if handle, ok := e.GetUint32("m_hItems.0015"); ok && handle > 0 && handle < 16777215 {
						entityIdx := int32(handle & 0x3FFF)
						hasTP := false
						if itemName, exists := state.ItemEntities[entityIdx]; exists {
							hasTP = strings.Contains(itemName, "teleport") || strings.Contains(itemName, "tpscroll") ||
								strings.Contains(itemName, "travel_boots")
						} else {
							itemEnt := state.Parser.FindEntity(entityIdx)
							if itemEnt != nil {
								cn := itemEnt.GetClassName()
								hasTP = strings.Contains(cn, "TpScroll") || strings.Contains(cn, "TeleportScroll") ||
									strings.Contains(cn, "TravelBoots")
							}
						}
						state.Players[playerIdx].CurrentHasTP = hasTP
					} else {
						state.Players[playerIdx].CurrentHasTP = false
					}
					// v4.16.0: the teleport timeline follows one hero entity, the first real one seen — Meepo's clones
					// and Arc Warden's Tempest Double carry TP slots of their own (9028084780: the double's 11
					// teleports are in tpCount, not in the hero's timeline)
					if ps := state.Players[playerIdx]; realHero {
						if ps.TPHeroEnt == 0 || state.Parser.FindEntity(ps.TPHeroEnt) == nil {
							ps.TPHeroEnt = e.GetIndex()
						}
						if ps.TPHeroEnt == e.GetIndex() {
							ps.TPSlotEnt = 0
							if handle, ok := e.GetUint32("m_hItems.0015"); ok && handle > 0 && handle < 16777215 {
								ps.TPSlotEnt = int32(handle & 0x3FFF)
							}
							ps.TPTravel = 0
							for _, n := range ps.FinalItems {
								if n == "item_travel_boots_2" {
									ps.TPTravel = 2
								} else if n == "item_travel_boots" && ps.TPTravel == 0 {
									ps.TPTravel = 1
								}
							}
							state.observeTP(ps)
							state.observeCooldowns(ps, e)
						}
					}

					// Track ability ownership for skill build (scan ability handles via m_vecAbilities).
					// v4.7.1: illusions owned by this player (Terrorblade's
					// Reflection, Dark Seer's Wall of Replica, Shadow Demon's
					// Disruption) carry copies of OTHER heroes' abilities and
					// talents — skip them; same illusion test as RealPos above.
					isIllusion := false
					if repl, okR := e.GetUint32("m_hReplicatingOtherHeroModel"); okR && repl != 16777215 {
						isIllusion = true
					}
					stolenNames := map[string]bool{}
					// levels already in the basic and ultimate slots when the hero is first seen (see below)
					var firstLevels []pendingRise
					firstSum := 0
					for ai := 0; ai < 24 && !isIllusion; ai++ {
						key := fmt.Sprintf("m_vecAbilities.%04d", ai)
						if handle, ok := e.GetUint32(key); ok && handle > 0 && handle < 16777215 {
							entityIdx := int32(handle & 0x3FFF)
							// Look up ability entity directly from parser
							abEnt := state.Parser.FindEntity(entityIdx)
							if abEnt == nil {
								continue
							}

							// Track talent choices (v4.1.0). Talents are
							// special_bonus_* abilities; their identity is not
							// in the entity class name, so resolve the real
							// ability name via the EntityNames string table.
							// Runs before the CDOTA_Ability_ class filter
							// below because talent entities may use a
							// different class.
							if entName := state.entityName(abEnt); strings.HasPrefix(entName, "special_bonus_") {
								talentLvl := 0
								if l, okL := abEnt.GetInt32("m_iLevel"); okL {
									talentLvl = int(l)
								}
								state.Players[playerIdx].TalentSlots[ai] = AbilityEntityInfo{Name: entName, Level: talentLvl}
								// v4.10.0: a talent taken is a skill point in Valve's ability_upgrades too
								state.SkillHidden[entityIdx] = false
								state.observeHeroAbility(playerIdx, entityIdx, entName, talentLvl, false, actualGameTime)
								continue
							}

							abClass := abEnt.GetClassName()
							if !strings.HasPrefix(abClass, "CDOTA_Ability_") {
								continue
							}
							abilityName := abilityEntityName(state, abEnt, abClass)

							abilityLevel := 0
							if lvl, ok2 := abEnt.GetInt32("m_iLevel"); ok2 {
								abilityLevel = int(lvl)
							}
							hidden, _ := abEnt.GetBool("m_bHidden")
							state.SkillHidden[entityIdx] = hidden
							if ai <= 5 {
								state.Players[playerIdx].SlotLevels[ai] = abilityLevel
							}
							if (ai <= 2 || ai == 5) && abilityLevel > 0 && !state.Players[playerIdx].SpentSeen {
								firstLevels = append(firstLevels, pendingRise{Name: abilityName, Level: abilityLevel, T: actualGameTime})
								firstSum += abilityLevel
							}

							// Rubick's stolen spells sit in his own slots, flagged m_bStolen.
							stolen, _ := abEnt.GetBool("m_bStolen")
							state.observeHeroAbility(playerIdx, entityIdx, abilityName, abilityLevel, stolen, actualGameTime)
							// v4.9.0: the combat log names a cast by the ability's entity name
							// (lina_laguna_blade), not by its class (lina_lagunablade).
							if stolen {
								if entName := state.entityName(abEnt); entName != "" {
									stolenNames[entName] = true
								}
							}
						}
					}
					if !isIllusion {
						state.stolenNow[playerIdx] = stolenNames
						// skill points spent so far: an ability level is an upgrade only against one of these
						tot, okT := e.GetInt32("m_iTotalAbilityPoints")
						cur, okC := e.GetInt32("m_iAbilityPoints")
						if okT && okC {
							spent := int(tot - cur)
							if at, okA := e.GetInt32("m_iTotalAghanimsAbilityPoints"); okA {
								if ac, okAC := e.GetInt32("m_iAghanimsAbilityPoints"); okAC {
									spent += int(at - ac)
								}
							}
							// a hero first seen with points already spent (Io and Bristleback took their first
							// skill the instant they spawned): the levels in the basic and ultimate slots are those
							// points when they add up — innate and sub-abilities sit in the other slots
							if ps := state.Players[playerIdx]; !ps.SpentSeen && spent > 0 && firstSum == spent {
								for _, f := range firstLevels {
									for lvl := 1; lvl <= f.Level; lvl++ {
										state.appendSkillUp(playerIdx, f.Name, lvl, f.T)
									}
								}
								ps.Spent, ps.SpentSeen = spent, true
							}
							state.skillSpent(playerIdx, spent, actualGameTime)
						}
					}
				}
			}
		}

		// v4.6.0: camp anchors — CDOTA_NeutralSpawner entities sit exactly at
		// camp boxes; their cells canonicalize pull camp coordinates.
		if className == "CDOTA_NeutralSpawner" && op&manta.EntityOpCreated != 0 {
			if cx, ok := e.GetUint64("CBodyComponent.m_cellX"); ok {
				if cy, ok2 := e.GetUint64("CBodyComponent.m_cellY"); ok2 {
					state.SpawnerCamp[e.GetIndex()] = len(state.CampSpawners)
					state.CampSpawners = append(state.CampSpawners, [2]float64{float64(cx), float64(cy)})
					state.CampSpawnerFine = append(state.CampSpawnerFine, cellFine(e, cx, cy))
				}
			}
		}

		// v4.6.0: live neutral creeps — first-seen cell only (idle neutrals
		// sit at their camp; ones first seen mid-fight are still within a few
		// cells of it and get snapped to the nearest spawner later). Stop
		// registering after the pull window to keep the hot path cheap.
		if className == "CDOTA_BaseNPC_Creep_Neutral" &&
			(state.GameStartTime == 0 || state.entityActual() <= 780) {
			if _, seen := state.NeutralSpawnCells[e.GetIndex()]; !seen {
				if cx, ok := e.GetUint64("CBodyComponent.m_cellX"); ok {
					if cy, ok2 := e.GetUint64("CBodyComponent.m_cellY"); ok2 {
						state.NeutralSpawnCells[e.GetIndex()] = [2]float64{float64(cx), float64(cy)}
						// v4.6.0: per-camp occupancy timeline for the
						// block-war "camp empty at minute tick" check.
						if ci := nearestCampIdx(state, float64(cx), float64(cy), 8); ci >= 0 {
							state.NeutCampIdx[e.GetIndex()] = ci
							for len(state.CampSeenTimes) < len(state.CampSpawners) {
								state.CampSeenTimes = append(state.CampSeenTimes, nil)
								state.CampDelTimes = append(state.CampDelTimes, nil)
							}
							if state.GameStartTime > 0 {
								state.CampSeenTimes[ci] = append(state.CampSeenTimes[ci], state.entityActual())
							}
						}
					}
				}
			}
		}

		// v4.15.0: the live lane creeps behind laneWaveTrack (v4.20.0: the whole game)
		if (className == "CDOTA_BaseNPC_Creep_Lane" || className == "CDOTA_BaseNPC_Creep_Siege") && state.GameStartTime > 0 {
			trackLaneCreep(state, e)
		}

		// v4.6.0: lane wave presence at camps — the pull-v2 engagement seed.
		// A pulled wave parks inside the camp; a passing wave never gets
		// within 9 cells of a spawner for long.
		if (className == "CDOTA_BaseNPC_Creep_Lane" || className == "CDOTA_BaseNPC_Creep_Siege") &&
			state.GameStartTime > 0 {
			if t := state.entityActual(); t >= 0 && t <= 780 {
				if cx, ok := e.GetUint64("CBodyComponent.m_cellX"); ok {
					if cy, ok2 := e.GetUint64("CBodyComponent.m_cellY"); ok2 {
						if ci := nearestCampIdx(state, float64(cx), float64(cy), 9); ci >= 0 {
							if team, ok3 := e.GetUint64("m_iTeamNum"); ok3 && (team == 2 || team == 3) {
								cr := state.CampWaveRuns[ci]
								if cr == nil {
									cr = &campRuns{}
									state.CampWaveRuns[ci] = cr
								}
								cr.mark(t, team == 2)
							}
						}
					}
				}
			}
		}

		// v4.20.0: every tower, barracks and ancient, and its HP over the game
		if isBuildingClass(className) {
			state.observeBuilding(e)
		}

		// v4.15.0: every tower's cell, captured once
		if className == "CDOTA_BaseNPC_Tower" {
			if name := state.entityName(e); name != "" {
				if _, have := state.TowerCells[name]; !have {
					if cx, ok := e.GetUint64("CBodyComponent.m_cellX"); ok && cx > 0 {
						if cy, ok2 := e.GetUint64("CBodyComponent.m_cellY"); ok2 && cy > 0 {
							state.TowerCells[name] = [2]float64{float64(cx), float64(cy)}
						}
					}
				}
			}
		}

		// v4.6.0: tier-3 tower cells → enemy-base plateau thresholds. Six
		// towers total; captured once each, before any of them can die.
		if className == "CDOTA_BaseNPC_Tower" && len(state.HgTowerCells) < 6 {
			{
				if name := state.entityName(e); strings.Contains(name, "tower3") {
					if _, have := state.HgTowerCells[name]; !have {
						if cx, ok := e.GetUint64("CBodyComponent.m_cellX"); ok {
							if cy, ok2 := e.GetUint64("CBodyComponent.m_cellY"); ok2 {
								state.HgTowerCells[name] = [2]float64{float64(cx), float64(cy)}
							}
						}
					}
				}
			}
		}

		// Track game rules
		if className == "CDOTAGamerulesProxy" {
			// claudedashboard diagnostic (CD_DEBUG_PREHORN=1): which clock
			// fields the gamerules entity actually exposes in this schema, so
			// a future version can tell whether the horn is knowable during
			// the pregame (m_flStateTransitionTime / m_flPreGameStartTime)
			// instead of parking stamps on the epoch.
			if debugPreHorn && !preHornRulesDump {
				preHornRulesDump = true
				keys := make([]string, 0, 16)
				for k, v := range e.Map() {
					if strings.Contains(k, "Time") || strings.Contains(k, "State") || strings.Contains(k, "PreGame") {
						keys = append(keys, fmt.Sprintf("%s=%v", k, v))
					}
				}
				sort.Strings(keys)
				fmt.Fprintf(os.Stderr, "[prehorn] gamerules clock fields: %s\n", strings.Join(keys, " "))
			}
			if gameWinner, ok := e.GetInt32("m_pGameRules.m_nGameWinner"); ok {
				state.RadiantWin = gameWinner == 2
			}
			if gameMode, ok := e.GetInt32("m_pGameRules.m_iGameMode"); ok {
				state.GameMode = int(gameMode)
			}
			// The lobby type (7 ranked matchmaking, 1 practice/league, 2 tournament, …) lives only on
			// the game rules entity: CDemoFileInfo has no such field, so lobbyType was always 0 before.
			if lobbyType, ok := entityInt(e.Get("m_pGameRules.m_lobbyType")); ok {
				state.LobbyType = lobbyType
			}
			// Track game start/end times for duration calculation
			if startTime, ok := e.GetFloat32("m_pGameRules.m_flGameStartTime"); ok {
				if st := float64(startTime); st > 0 {
					// v4.8.0: the horn just became knowable. Everything
					// recorded so far is pregame and parked on the epoch —
					// move it onto the game clock before anything else reads
					// it. Zero is ignored rather than assigned: the field is
					// 0 for the whole pregame, and re-entering pregame mode
					// after the horn would park live events.
					if state.GameStartTime == 0 {
						state.GameStartTime = st
						moved := state.rebasePreHorn(st)
						if debugPreHorn {
							fmt.Fprintf(os.Stderr, "[prehorn] horn known: m_flGameStartTime=%.2f tick=%d entityClock=%.2f rebased=%d stamps\n",
								st, p.NetTick, state.GameTime(), moved)
						}
					} else {
						state.GameStartTime = st
					}
				}
			}
			// HornTick is set from the combat-log callback (see below) on the
			// first event with actualTime >= 0. m_pGameRules.m_iGameState is
			// not reliably exposed via Entity Get() on the proxy in this
			// schema, so we use the combat-log signal instead — it fires
			// within one server tick of horn, which is plenty for second-
			// level wall-clock alignment.
			if endTime, ok := e.GetFloat32("m_pGameRules.m_flGameEndTime"); ok {
				if endTime > 0 {
					state.GameEndTime = float64(endTime)
				}
			}

			// Pause tracking. m_bGamePaused flips true on pause-in, false on
			// pause-out. We snapshot at the edges and compute duration from
			// the tick delta × tickInterval. WallStart is filled in buildMatch
			// (depends on StartTime from CDemoFileInfo, which fires at end
			// of demo). The parallel PauseStartTicks slice carries the start
			// tick of each entry in Pauses.
			if paused, ok := e.GetBool("m_pGameRules.m_bGamePaused"); ok {
				if paused && !state.PauseActive {
					state.PauseActive = true
					state.PauseStartTick = p.NetTick
					// v4.10.0: the pause began at Valve's own m_nPauseStartTick; the flag reached us up to 9 s
					// later (9013821098: tick 2610 vs 2873), and every pause came out that much short — the
					// entity clock then ran ahead of the combat log by the sum (wards, runes, minute samples).
					if st, okST := e.GetInt32("m_pGameRules.m_nPauseStartTick"); okST && st > 0 && uint32(st) <= p.NetTick {
						state.PauseStartTick = uint32(st)
					}
					// v4.8.0: identical to the old formula once the horn is
					// known; before it, the stamp parks on the epoch and is
					// rebased with everything else (a pregame pause used to
					// be filed at game-time 0 — match 8989163978 had a 14s
					// one 30s before the horn). v4.10.0: minus the pauses
					// before it, like GameTime().
					if state.TickInterval > 0 {
						state.PauseStartGameSec = state.ActualGameSeconds(float64(state.PauseStartTick-state.PausedTicksTotal) * float64(state.TickInterval))
					} else {
						state.PauseStartGameSec = 0
					}
					if team, ok2 := e.GetInt32("m_pGameRules.m_iPauseTeam"); ok2 {
						state.PauseStartedByTeam = int(team)
					} else {
						state.PauseStartedByTeam = 0
					}
				} else if !paused && state.PauseActive {
					state.PauseActive = false
					ticks := p.NetTick - state.PauseStartTick
					dur := float64(ticks) * float64(state.TickInterval)
					if dur < 0 {
						dur = 0
					}
					state.Pauses = append(state.Pauses, PauseEvent{
						GameTime:    state.PauseStartGameSec,
						DurationSec: dur,
						PausedBy:    state.PauseStartedByTeam,
					})
					state.PauseStartTicks = append(state.PauseStartTicks, state.PauseStartTick)
					state.PausedTicksTotal += ticks
					// Valve's running total is the truth when the replay carries it
					if tp, okTP := e.GetInt32("m_pGameRules.m_nTotalPausedTicks"); okTP && tp >= 0 {
						state.PausedTicksTotal = uint32(tp)
					}
				}
			}
		}

		// Track player resource
		if className == "CDOTA_PlayerResource" {
			for i := 0; i < 10; i++ {
				if kills, ok := e.GetInt32(fmt.Sprintf("m_vecPlayerTeamData.%04d.m_iKills", i)); ok {
					state.Players[i].Kills = int(kills)
				}
				if deaths, ok := e.GetInt32(fmt.Sprintf("m_vecPlayerTeamData.%04d.m_iDeaths", i)); ok {
					state.Players[i].Deaths = int(deaths)
				}
				if assists, ok := e.GetInt32(fmt.Sprintf("m_vecPlayerTeamData.%04d.m_iAssists", i)); ok {
					state.Players[i].Assists = int(assists)
					state.ValveAssistsSeen = true
					for ps := state.Players[i]; ps.ValveAssists < int(assists); ps.ValveAssists++ {
						ps.ValveAssistTimes = append(ps.ValveAssistTimes, state.entityActual())
					}
					state.Players[i].ValveAssists = int(assists)
				}
				if level, ok := e.GetInt32(fmt.Sprintf("m_vecPlayerTeamData.%04d.m_iLevel", i)); ok {
					// v4.15.0: the second of each new level (a jump of two levels at once stamps both)
					if ps := state.Players[i]; ps.Level > 0 && int(level) > ps.Level && state.GameStartTime > 0 {
						t := math.Round(state.entityActual()*10) / 10
						for l := ps.Level + 1; l <= int(level); l++ {
							ps.LevelTimes = append(ps.LevelTimes, LevelUp{Level: l, Time: t})
						}
					}
					state.Players[i].Level = int(level)
				}
				if steamID, ok := e.GetUint64(fmt.Sprintf("m_vecPlayerData.%04d.m_iPlayerSteamID", i)); ok {
					state.Players[i].SteamID = int64(steamID)
				}
				// Source 2 team enum: 2 = Radiant (DOTA_TEAM_GOODGUYS), 3 = Dire (DOTA_TEAM_BADGUYS).
				// player_id (m_vecPlayerData index) does NOT always match team membership —
				// must read this field per slot, not infer from `i < 5`.
				if team, ok := e.GetInt32(fmt.Sprintf("m_vecPlayerData.%04d.m_iPlayerTeam", i)); ok && team != 0 {
					state.Players[i].IsRadiant = team == 2
				}
				// m_nSelectedHeroID is int32 in older replays but uint32 (with
				// the value doubled) in newer ones — see decodeSelectedHeroID.
				if heroID, ok := decodeSelectedHeroID(e.Get(fmt.Sprintf("m_vecPlayerTeamData.%04d.m_nSelectedHeroID", i))); ok && heroID > 0 {
					state.Players[i].HeroID = heroID
				}
			}
		}

		// Track team data (per-minute updates)
		if className == "CDOTA_DataRadiant" || className == "CDOTA_DataDire" {
			for i := 0; i < 5; i++ {
				// Resolve team-slot → player_id via SteamID. Was hardcoded to baseIdx+i,
				// which silently swapped per-player networth/lh/denies/xp when player_id
				// ordering didn't align with team membership.
				steamID, ok := e.GetUint64(fmt.Sprintf("m_vecDataTeam.%04d.m_iPlayerSteamID", i))
				if !ok || steamID == 0 {
					continue
				}
				playerIdx := -1
				for j := 0; j < 10; j++ {
					if uint64(state.Players[j].SteamID) == steamID {
						playerIdx = j
						break
					}
				}
				if playerIdx < 0 {
					continue
				}
				ps := state.Players[playerIdx]
				gameOver := state.GameEndTime > 0 && state.GameTime() > state.GameEndTime

				// Record per-minute snapshot (only after GameStartTime is known
				// and before game-end). LastMinute starts at -1 so the first
				// snapshot fires at gameMinute=0 (horn), aligning ours[i] with
				// OpenDota's *_t[i] at minute i. v4.10.0: taken BEFORE this update is
				// read — the values as they stood at the minute boundary; the first
				// update past it came up to a few seconds late (a last hit at 1:03
				// counted at minute 1, unlike OpenDota's lh_t).
				if gameMinute > ps.LastMinute && state.GameStartTime > 0 && !gameOver {
					// the per-minute gold is the gold earned so far (Valve's m_iTotalEarnedGold, OpenDota's gold_t),
					// not the combat log's running sum of income and spending it was before v4.10.0
					ps.MinuteSnapshots = append(ps.MinuteSnapshots, MinuteSnapshot{
						Gold:   ps.TotalEarnedGold,
						XP:     ps.XP,
						LH:     ps.LastHits,
						Denies: ps.Denies,
						NW:     ps.NetWorth,
						Level:  ps.Level,
					})
					ps.LastMinute = gameMinute
					
					// Save 10-minute snapshot
					if gameMinute == 10 {
						ps.GoldAt10 = ps.TotalEarnedGold
						ps.XPAt10 = ps.XP
						ps.NWAt10 = ps.NetWorth
						ps.LevelAt10 = ps.Level
						ps.EntityXPAt10 = ps.XP // Will be entity XP if m_iTotalEarnedXP was found
					}
				}

				if lh, ok := e.GetInt32(fmt.Sprintf("m_vecDataTeam.%04d.m_iLastHitCount", i)); ok {
					ps.LastHits = int(lh)
				}
				if denies, ok := e.GetInt32(fmt.Sprintf("m_vecDataTeam.%04d.m_iDenyCount", i)); ok {
					ps.Denies = int(denies)
				}
				// frozen at the game's end like the earned gold below: the post-game tail added 1000-1400 to the
				// net worth of several players (8990977035, 8987265771), past Valve's final number
				if nw, ok := e.GetInt32(fmt.Sprintf("m_vecDataTeam.%04d.m_iNetWorth", i)); ok && !gameOver {
					ps.NetWorth = int(nw)
				}
				// Try to read entity-based XP (more accurate than combat log)
				if xp, ok := e.GetInt32(fmt.Sprintf("m_vecDataTeam.%04d.m_iTotalEarnedXP", i)); ok && xp > 0 {
					ps.XP = int(xp) // Override combat log XP with entity value
				}
				// v4.7.4: the source of Valve's gold_per_min. Frozen at the game's end:
				// the replay's post-game tail keeps adding income to some players
				// (+1000 gold for five of them in match 9023007039).
				if g, ok := e.GetInt32(fmt.Sprintf("m_vecDataTeam.%04d.m_iTotalEarnedGold", i)); ok && g > 0 && !gameOver {
					ps.TotalEarnedGold = int(g)
				}
				// v4.10.0: Valve's own stun total (the post-game "stuns"); the combat-log sum also counted stuns
				// on illusions, allies and self
				if st, ok := e.GetFloat32(fmt.Sprintf("m_vecDataTeam.%04d.m_fStuns", i)); ok && !gameOver {
					ps.ValveStuns, ps.HasValveStuns = float64(st), true
				}
				// v4.10.0: Valve's own hero and building damage — the scoreboard's numbers, exact where the
				// combat-log sum had to guess (Io's tether: 125 315 vs 89 260)
				if hd, ok := e.GetFloat32(fmt.Sprintf("m_vecDataTeam.%04d.m_flHeroDamage", i)); ok && !gameOver {
					ps.ValveHeroDamage, ps.HasValveDamage = int(math.Round(float64(hd))), true
					if td, ok2 := e.GetFloat32(fmt.Sprintf("m_vecDataTeam.%04d.m_flTowerDamage", i)); ok2 {
						ps.ValveTowerDamage = int(math.Round(float64(td)))
					}
				}
			}

			// Sample all 10 hero positions at each minute boundary (for zone analysis)
			if gameMinute > state.LastSampledMinute && gameMinute > 0 && state.GameStartTime > 0 {
				sample := PositionSample{
					Minute:  gameMinute,
					Players: make([]PositionSamplePlayer, 0, 10),
				}
				for pi := 0; pi < 10; pi++ {
					pp := state.Players[pi]
					if pp.LastPosX != 0 || pp.LastPosY != 0 {
						sample.Players = append(sample.Players, PositionSamplePlayer{
							Idx: pi, X: pp.LastPosX, Y: pp.LastPosY,
						})
					}
				}
				state.PositionSamples = append(state.PositionSamples, sample)
				state.LastSampledMinute = gameMinute
			}
		}

		// Track wards
		if className == "CDOTA_NPC_Observer_Ward" || className == "CDOTA_NPC_Observer_Ward_TrueSight" {
			if op&manta.EntityOpCreated != 0 {
				wardType := 0
				if className == "CDOTA_NPC_Observer_Ward_TrueSight" {
					wardType = 1
				}
				wardTime := state.ActualGameSeconds(state.GameTime())

				playerIdx := -1
				if replayPlayerID, ok := e.GetUint32("m_nPlayerOwnerID"); ok {
					playerIdx = replayPlayerToIndex(replayPlayerID)
				}

				wardEvent := WardEvent{
					Time:     wardTime,
					Type:     wardType,
					PlayerID: playerIdx,
				}
				// v4.6.0: ward cells (the struct fields existed since v1 but
				// were never populated) — needed for the camp-block war.
				if cx, ok := e.GetUint64("CBodyComponent.m_cellX"); ok {
					if cy, ok2 := e.GetUint64("CBodyComponent.m_cellY"); ok2 {
						wardEvent.PositionX = float64(cx)
						wardEvent.PositionY = float64(cy)
					}
				}

				state.WardEvents = append(state.WardEvents, wardEvent)

				if playerIdx >= 0 && playerIdx < 10 {
					state.Players[playerIdx].Wards = append(state.Players[playerIdx].Wards, wardEvent)
					// Регистрируем для расчёта длительности на удалении (v4.3.0).
					state.ActiveWards[e.GetIndex()] = &activeWard{
						playerIdx: playerIdx,
						sliceIdx:  len(state.Players[playerIdx].Wards) - 1,
						start:     wardTime,
					}
				}
			}
		}

		// Track rune spawns and store entity info for pickup attribution
		if className == "CDOTA_Item_Rune" && op&manta.EntityOpCreated != 0 {
			runeTime := state.ActualGameSeconds(state.GameTime())
			runeType := 0
			if rt, ok := e.GetInt32("m_iRuneType"); ok {
				runeType = int(rt)
			}
			var runePosX, runePosY float64
			if cx, ok := e.GetUint64("CBodyComponent.m_cellX"); ok {
				runePosX = float64(cx)
			}
			if cy, ok := e.GetUint64("CBodyComponent.m_cellY"); ok {
				runePosY = float64(cy)
			}
			state.RuneSpawns = append(state.RuneSpawns, RuneEvent{
				Time:     runeTime,
				RuneType: runeType,
				Action:   0, // spawned
			})
			// Store for pickup attribution on destroy
			state.PendingRunes[e.GetIndex()] = &RuneEntityInfo{
				RuneType:  runeType,
				PosX:      runePosX,
				PosY:      runePosY,
				SpawnTime: runeTime,
			}
		}

		// Rune entity destroyed = picked up or expired. Power runes (DD,
		// Haste, Invis, Regen, Arcane, Shield) trigger modifier_rune_*
		// buffs and are already tracked above. Non-power runes (bounty,
		// water, illusion, type-8) don't apply persistent modifiers, so
		// we attribute them to the nearest hero at destroy time.
		if className == "CDOTA_Item_Rune" && op&manta.EntityOpDeleted != 0 {
			runeTime := state.ActualGameSeconds(state.GameTime())
			idx := e.GetIndex()
			if runeInfo, exists := state.PendingRunes[idx]; exists {
				nearestPlayer := findNearestHero(state, runeInfo.PosX, runeInfo.PosY)
				if nearestPlayer >= 0 {
					attribute := false
					switch runeInfo.RuneType {
					case 5: // bounty: confirm via gold_reason=17 within 5s
						attribute = hasBountyGoldNear(state, runeTime, nearestPlayer)
					case 2, 7, 8: // illusion, water, type-8: proximity-based
						dist := heroDistToPoint(state, nearestPlayer, runeInfo.PosX, runeInfo.PosY)
						attribute = dist < 40
					}
					if attribute {
						state.Players[nearestPlayer].Runes = append(state.Players[nearestPlayer].Runes, RuneEvent{
							Time:     runeTime,
							RuneType: runeInfo.RuneType,
							Action:   1, // pickup
						})
					}
				}
				delete(state.PendingRunes, idx)
			}
		}

		// Aegis-based Roshan detection removed — using combat log death handler instead

		// Track item entities for final items lookup (normalize to standard item_ names)
		if strings.HasPrefix(className, "CDOTA_Item_") && !strings.Contains(className, "Rune") {
			idx := e.GetIndex()
			if name := state.itemEntityName(e); name != "" {
				state.ItemEntities[idx] = name
			} else {
				state.ItemEntities[idx] = normalizeEntityItemName(strings.TrimPrefix(className, "CDOTA_Item_"))
			}
			// v4.16.0: a charge spent or a cooldown started shows on the scroll before the hero's next update
			if className == "CDOTA_Item_TeleportScroll" {
				for _, ps := range state.Players {
					if ps != nil && ps.TPSlotEnt == idx {
						state.observeTP(ps)
					}
				}
			}
		}

		// Track ability entities for skill build detection
		// v4.10.0: talents too, whatever their class — their level shows here before the hero's next update
		if strings.HasPrefix(className, "CDOTA_Ability_") || strings.HasPrefix(className, "CDOTA_Item_Ability_") ||
			strings.HasPrefix(state.entityName(e), "special_bonus_") {
			idx := e.GetIndex()
			abilityName := abilityEntityName(state, e, className)
			if hidden, okH := e.GetBool("m_bHidden"); okH {
				state.SkillHidden[idx] = hidden
			}

			abilityLevel := 0
			if lvl, ok := e.GetInt32("m_iLevel"); ok {
				abilityLevel = int(lvl)
			}

			info, exists := state.AbilityEntities[idx]
			if !exists {
				state.AbilityEntities[idx] = &AbilityEntityInfo{Name: abilityName, Level: abilityLevel}
			} else {
				// Check for level change
				if abilityLevel > info.Level && abilityLevel > 0 {
					// v4.7.1: the owner is whoever's real hero holds THIS
					// entity, not the first player who has a same-named ability.
					state.observeAbilityLevel(idx, abilityName, abilityLevel, actualGameTime)
				}
				info.Level = abilityLevel
				info.Name = abilityName
			}
		}

		return nil
	})

	log.Println("Starting parse...")
	if err := p.Start(); err != nil {
		log.Fatalf("Parse error: %v", err)
	}

	// Calculate duration from game start/end times (excludes pregame)
	duration := 0.0
	if state.GameEndTime > 0 && state.GameStartTime > 0 {
		duration = state.GameEndTime - state.GameStartTime
		log.Printf("Game duration from entity times: %.0fs (start=%.0f end=%.0f)", duration, state.GameStartTime, state.GameEndTime)
	}
	if duration <= 0 {
		duration = state.GameTime() // fallback to tick-based
		log.Printf("Using tick-based duration: %.0fs", duration)
	}

	// Make series[final_minute] reflect game-end values. Our regular minute
	// snapshot fires at the *first* tick after each minute boundary — so the
	// snapshot at minute N captures values at ~N:00, not the activity that
	// happened during minute N. OpenDota's *_t[N] is the cumulative value at
	// the *end* of minute N. Either replace the existing last snapshot with
	// current values, or append one if we never reached the final minute.
	finalMinute := int(duration / 60)
	finalSnap := func(ps *PlayerState) MinuteSnapshot {
		return MinuteSnapshot{Gold: ps.TotalEarnedGold, XP: ps.XP, LH: ps.LastHits, Denies: ps.Denies, NW: ps.NetWorth, Level: ps.Level}
	}
	for i := 0; i < 10; i++ {
		ps := state.Players[i]
		if len(ps.MinuteSnapshots) > finalMinute {
			ps.MinuteSnapshots[finalMinute] = finalSnap(ps)
			ps.MinuteSnapshots = ps.MinuteSnapshots[:finalMinute+1]
		} else {
			ps.MinuteSnapshots = append(ps.MinuteSnapshots, finalSnap(ps))
		}
	}

	for i := 0; i < 10; i++ {
		state.matchSkills(i, math.Inf(1)) // the last level rises of the replay
	}
	state.flushPendingPurchases()
	if state.HasChatRunes {
		for i := 0; i < 10; i++ {
			state.Players[i].Runes = append([]RuneEvent{}, state.ChatRunes[i]...)
		}
	}
	match := buildMatchOutput(state, duration)
	if len(os.Args) == 3 && os.Args[2] == "--scoreboard" {
		applyScoreboard(&match, os.Stdin)
	}

	jsonData, err := json.MarshalIndent(match, "", "  ")
	if err != nil {
		log.Fatalf("Failed to marshal JSON: %v", err)
	}

	fmt.Println(string(jsonData))
	log.Printf("Parse complete. Duration: %.0f seconds, Match ID: %d", duration, state.MatchID)
}

// ============= HELPERS =============

// respawnTime returns approximate respawn time in seconds for a given hero level.
// Based on Dota 2 respawn time table (patch 7.37+). Does not account for talents/Bloodstone.
func respawnTime(level int) int {
	if level <= 0 {
		return 6
	}
	if level >= 30 {
		return 100
	}
	// Index 0 unused, levels 1-30
	table := []int{0, 6, 8, 10, 14, 16, 26, 28, 30, 32, 34, 36, 46, 48, 50, 52, 54, 56, 66, 70, 74, 78, 82, 86, 90, 100, 100, 100, 100, 100, 100}
	return table[level]
}

func heroNameToPlayerIndex(combatLogName string, state *ParserState) int {
	name := strings.TrimPrefix(combatLogName, "npc_dota_hero_")
	heroID := heroNameStringToID(name)
	// Not a hero (creep, courier, tower…): heroID 0 would match an empty
	// slot of a <10-player lobby.
	if heroID == 0 {
		return -1
	}

	for i := 0; i < 10; i++ {
		if state.Players[i].HeroID == heroID {
			return i
		}
	}
	return -1
}

// heroNpcNameToID maps npc_dota_hero_* suffixes (combat log) and normalized
// CDOTA_Unit_Hero_* class suffixes to hero IDs.
var heroNpcNameToID = map[string]int{
		// Combat log format
		"antimage": 1, "axe": 2, "bane": 3, "bloodseeker": 4, "crystal_maiden": 5,
		"drow_ranger": 6, "earthshaker": 7, "juggernaut": 8, "mirana": 9, "morphling": 10,
		"nevermore": 11, "phantom_lancer": 12, "puck": 13, "pudge": 14, "razor": 15,
		"sand_king": 16, "storm_spirit": 17, "sven": 18, "tiny": 19, "vengefulspirit": 20,
		"windrunner": 21, "zuus": 22, "kunkka": 23, "lina": 25, "lion": 26,
		"shadow_shaman": 27, "slardar": 28, "tidehunter": 29, "witch_doctor": 30,
		"lich": 31, "riki": 32, "enigma": 33, "tinker": 34, "sniper": 35,
		"necrolyte": 36, "warlock": 37, "beastmaster": 38, "queenofpain": 39, "venomancer": 40,
		"faceless_void": 41, "skeleton_king": 42, "death_prophet": 43, "phantom_assassin": 44,
		"pugna": 45, "templar_assassin": 46, "viper": 47, "luna": 48, "dragon_knight": 49,
		"dazzle": 50, "rattletrap": 51, "leshrac": 52, "furion": 53, "life_stealer": 54,
		"dark_seer": 55, "clinkz": 56, "omniknight": 57, "enchantress": 58, "huskar": 59,
		"night_stalker": 60, "broodmother": 61, "bounty_hunter": 62, "weaver": 63, "jakiro": 64,
		"batrider": 65, "chen": 66, "spectre": 67, "ancient_apparition": 68, "doom_bringer": 69,
		"ursa": 70, "spirit_breaker": 71, "gyrocopter": 72, "alchemist": 73, "invoker": 74,
		"silencer": 75, "obsidian_destroyer": 76, "lycan": 77, "brewmaster": 78, "shadow_demon": 79,
		"lone_druid": 80, "chaos_knight": 81, "meepo": 82, "treant": 83, "ogre_magi": 84,
		"undying": 85, "rubick": 86, "disruptor": 87, "nyx_assassin": 88, "naga_siren": 89,
		"keeper_of_the_light": 90, "wisp": 91, "visage": 92, "slark": 93, "medusa": 94,
		"troll_warlord": 95, "centaur": 96, "magnataur": 97, "shredder": 98,
		"bristleback": 99, "tusk": 100, "skywrath_mage": 101, "abaddon": 102, "elder_titan": 103,
		"legion_commander": 104, "techies": 105, "ember_spirit": 106, "earth_spirit": 107,
		"abyssal_underlord": 108, "terrorblade": 109, "phoenix": 110, "oracle": 111, "winter_wyvern": 112,
		"arc_warden": 113, "monkey_king": 114, "dark_willow": 119, "pangolier": 120,
		"grimstroke": 121, "hoodwink": 123, "void_spirit": 126, "snapfire": 128, "mars": 129,
		"dawnbreaker": 135, "marci": 136, "primal_beast": 137, "muerta": 138, "ringmaster": 131,
		"kez": 145, "bex": 150, "largo": 155,

		// Class name format (normalized)
		"shadowshaman": 27, "spiritbreaker": 71, "obsidiandestroyer": 76,
		"phantomlancer": 12, "phantomassassin": 44, "dragonknight": 49,
		"sandking": 16, "stormspirit": 17, "drowranger": 6, "crystalmaiden": 5,
		"shadowfiend": 11, "witchdoctor": 30, "deathprophet": 43, "lifestealer": 54,
		"darkseer": 55, "nightstalker": 60, "bountyhunter": 62, "ancientapparition": 68,
		"doombringer": 69, "chaosknight": 81, "trollwarlord": 95, "centaurwarrunner": 96,
		"skywrathmage": 101, "eldertitan": 103, "legioncommander": 104,
		"emberspirit": 106, "earthspirit": 107, "keeperofthelight": 90,
		"voidspirit": 126, "monkeyking": 114, "darkwillow": 119, "primalbeast": 137,
		"winterwyvern": 112, "arcwarden": 113, "abyssalunderlord": 108,
		"treantprotector": 83, "templarassassin": 46, "naturesprophet": 53,
		"outworlddestroyer": 76, "outworlddevourer": 76, "wraithking": 42, "io": 91,
		"ogremagi": 84,
}

// heroNpcNameToIDNoSep indexes the same IDs by name with separators removed,
// derived from the canonical map so entity class suffixes like "FacelessVoid"
// resolve without hand-maintained aliases (the alias list above had holes —
// e.g. Faceless Void resolved to 0 in match 8824123966).
var heroNpcNameToIDNoSep = func() map[string]int {
	m := make(map[string]int, len(heroNpcNameToID))
	for k, v := range heroNpcNameToID {
		m[strings.ReplaceAll(k, "_", "")] = v
	}
	return m
}()

func heroNameStringToID(name string) int {
	name = strings.ToLower(name)
	// Try with underscores first (matches combat log names like "shadow_demon")
	if id, ok := heroNpcNameToID[name]; ok {
		return id
	}
	// Try without underscores/spaces (matches entity class names like "ShadowDemon")
	name = strings.ReplaceAll(name, "_", "")
	name = strings.ReplaceAll(name, " ", "")

	if id, ok := heroNpcNameToID[name]; ok {
		return id
	}
	// Derived no-separator index covers multi-word names without explicit aliases
	if id, ok := heroNpcNameToIDNoSep[name]; ok {
		return id
	}

	return 0
}

// laneZoneOf classifies ONE position sample into a zone. Source 2 cell
// coords: X grows east, Y grows north. Radiant base is at the SW corner
// (~64,64), Dire base at the NE corner (~192,192).
//
// Lane geometry (during laning phase, players stand near these areas):
//   - bottom lane (south edge):  low Y,  X ~80–140  → radiant safe / dire off
//   - top lane (west edge):      low X,  Y ~80–140  → radiant off / dire safe
//   - mid:                       on diagonal X≈Y around 110–150
func laneZoneOf(x, y float64) string {
	// Mid takes priority because its corridor partly overlaps
	// jungle/transition zones.
	if math.Abs(x-y) < 30 && x >= 100 && x <= 170 {
		return "mid"
	}
	if y < 110 && x >= 60 && x <= 200 {
		return "bottom"
	}
	if x < 110 && y >= 60 && y <= 200 {
		return "top"
	}
	if x > 110 && x < 180 && y > 110 && y < 180 {
		return "jungle"
	}
	return "roam"
}

// detectLane classifies a hero's lane during the 1–10 minute laning phase by
// the MEAN position over the window (skip the first 20% — fountain walk),
// classified by zone. The mean is a good smoother for everyone who actually
// has a lane; per-sample plurality votes (full and early window) were tried
// and made mids/rotators WORSE (camp-standard agreement 253→244 and 253→239),
// so role derivation keeps consuming exactly this.
func detectLane(positions []struct{ X, Y float64 }, isRadiant bool) string {
	if len(positions) < 100 {
		return "unknown"
	}
	start := len(positions) / 5
	var sumX, sumY float64
	n := 0
	for i := start; i < len(positions); i++ {
		sumX += positions[i].X
		sumY += positions[i].Y
		n++
	}
	if n == 0 {
		return "unknown"
	}
	return laneZoneToLane(laneZoneOf(sumX/float64(n), sumY/float64(n)), isRadiant)
}

func laneZoneToLane(zone string, isRadiant bool) string {
	switch zone {
	case "bottom":
		if isRadiant {
			return "safe"
		}
		return "off"
	case "top":
		if isRadiant {
			return "off"
		}
		return "safe"
	default:
		return zone
	}
}

// detectErasedLane is the REPORTING second opinion for a player whose mean
// said jungle/roam ("no lane"). A zoned LANER's average drifts out of the
// corridor even though he stood the lane. Live case, match 8921261987
// (reported by the player who stood it): a Pangolier held the off lane 1v2
// for minutes 1–5, got dove out, minutes 6–10 went to camps and rotations —
// the mean landed at (179,112), inside the central jungle box, the report
// called him «лес/роум» and his lane grade zeroed out.
//
// Vote per-sample zones over the EARLY window (20%–60% ≈ minutes 2–6, before
// rotations pollute everyone): a lane zone holding ≥2/3 of those samples is a
// lane that was STOOD, not grazed (a roaming support grazing the off lane
// clears 50% but not 2/3 — validated on the camp corpus). Returns "" when no
// lane qualifies.
//
// This feeds laneStats.lane — the coach's prose, the laning report and the
// lane grade — and, since v4.7.5, role assignment. Core vs support no longer
// depends on the lane at all (last hits and wards decide it), so a roaming
// four who genuinely stood a lane stays a support; the lane only names her
// slot (off → 4, safe → 5), the same way the web does from laneStats.lane.
func detectErasedLane(positions []struct{ X, Y float64 }, isRadiant bool) string {
	if len(positions) < 100 {
		return ""
	}
	start := len(positions) / 5
	end := len(positions) * 3 / 5
	votes := map[string]int{}
	early := 0
	for i := start; i < end; i++ {
		votes[laneZoneOf(positions[i].X, positions[i].Y)]++
		early++
	}
	if early == 0 {
		return ""
	}
	for _, z := range []string{"mid", "bottom", "top"} {
		if votes[z]*3 >= early*2 {
			return laneZoneToLane(z, isRadiant)
		}
	}
	return ""
}

// detectLanes classifies every player's lane in three passes: pass 1 by
// geometry (detectLane), pass 2 reconciles via lane partners (if my partner
// is on a "stronger" lane I'm probably with them — supports who roam through
// mid get pulled back to their core's lane), pass 3 builds the reporting
// lanes. roamed marks a player whose lane is the one he started in before
// roaming the map. Positions 1-5 are assigned from reportLanes afterwards.
func detectLanes(state *ParserState) (lanes map[int]string, partners map[int]int, reportLanes map[int]string, roamed map[int]bool) {
	lanes = make(map[int]string, 10)
	roamed = make(map[int]bool, 10)
	for i := 0; i < 10; i++ {
		lanes[i] = detectLane(state.Players[i].LanePositions, state.Players[i].IsRadiant)
	}
	partners = make(map[int]int, 10)
	for i := 0; i < 10; i++ {
		partners[i] = detectLanePartner(state, i)
	}
	// Lane reconcile: prefer partner's lane if it's safe/off (more reliable
	// than mid for support detection — supports often pass through mid).
	for i := 0; i < 10; i++ {
		p := partners[i]
		if p < 0 {
			continue
		}
		other := lanes[p]
		if other != "safe" && other != "off" {
			continue
		}
		// A teammate who keeps ganking a mid is not his lane partner: when the
		// player's own minutes 2–6 confirm his lane, the partner doesn't move him.
		// Match 9038946200: a roaming Spirit Breaker spent 38% of minutes 1–10
		// next to Storm Spirit and turned the mid Storm into an off-laner.
		if own := detectErasedLane(state.Players[i].LanePositions, state.Players[i].IsRadiant); own != "" && own == lanes[i] {
			continue
		}
		lanes[i] = other
	}
	// Reporting lanes: restore lanes the mean erased for zoned laners
	// (detectErasedLane), so the coach doesn't tell a zoned laner he «played
	// jungle». Since v4.7.5 roles derive from these exported lanes too.
	reportLanes = make(map[int]string, 10)
	for i := 0; i < 10; i++ {
		reportLanes[i] = lanes[i]
		if lanes[i] == "jungle" || lanes[i] == "roam" {
			if up := detectErasedLane(state.Players[i].LanePositions, state.Players[i].IsRadiant); up != "" {
				reportLanes[i] = up
			}
		}
		// A "mid" the player's own minutes 2–6 don't confirm is a mean, not a
		// lane: the side lane those minutes stood wins (match 9013821098: Zeus
		// 86% in the safe lane, then rotated mid), and with no lane stood he
		// gets the lane he started in, marked roamed (match 9038946200: Techies
		// stood the off lane alone for two minutes, then roamed the map).
		if lanes[i] == "mid" {
			pos := state.Players[i].LanePositions
			switch up := detectErasedLane(pos, state.Players[i].IsRadiant); up {
			case "mid":
			case "":
				if start := detectStartLane(pos, state.Players[i].IsRadiant); start != "" {
					reportLanes[i] = start
					roamed[i] = true
				}
			default:
				reportLanes[i] = up
			}
		}
	}
	return lanes, partners, reportLanes, roamed
}

// detectStartLane names the lane a player started in: the side or mid lane
// holding the most of his first 20% of samples (≈ minutes 1–3, before the
// window detectLane trusts), at least a third of them. Returns "" otherwise.
func detectStartLane(positions []struct{ X, Y float64 }, isRadiant bool) string {
	if len(positions) < 100 {
		return ""
	}
	end := len(positions) / 5
	votes := map[string]int{}
	for i := 0; i < end; i++ {
		votes[laneZoneOf(positions[i].X, positions[i].Y)]++
	}
	best, bestN := "", 0
	for _, z := range []string{"mid", "bottom", "top"} {
		if votes[z] > bestN {
			best, bestN = z, votes[z]
		}
	}
	if best == "" || best == "mid" || bestN*3 < end {
		return ""
	}
	return laneZoneToLane(best, isRadiant)
}

// detectLanePartner finds the hero (player index 0..9) on the same team
// that this hero spent most of the laning phase next to. Uses the
// minute-snapshot position samples shared between players. Returns -1 if
// no clear partner.
//
// "next to" = within 30 cells. We count overlapping positions per minute
// snapshot; the partner is the teammate with the highest match count.
func detectLanePartner(state *ParserState, playerIdx int) int {
	if playerIdx < 0 || playerIdx >= 10 {
		return -1
	}
	me := state.Players[playerIdx]
	if len(me.LanePositions) < 30 {
		return -1
	}
	bestPartner := -1
	bestScore := 0
	for j := 0; j < 10; j++ {
		if j == playerIdx {
			continue
		}
		other := state.Players[j]
		if other.IsRadiant != me.IsRadiant {
			continue
		}
		if len(other.LanePositions) < 30 {
			continue
		}
		// Position arrays have one entry per server tick during 1-10 min.
		// Lengths may differ slightly; use the shorter.
		n := len(me.LanePositions)
		if len(other.LanePositions) < n {
			n = len(other.LanePositions)
		}
		score := 0
		for k := 0; k < n; k++ {
			dx := me.LanePositions[k].X - other.LanePositions[k].X
			dy := me.LanePositions[k].Y - other.LanePositions[k].Y
			if dx*dx+dy*dy < 30*30 { // within 30 cells (squared comparison)
				score++
			}
		}
		// Require at least 30% overlap to consider as partners.
		if score > bestScore && score > n/3 {
			bestScore = score
			bestPartner = j
		}
	}
	return bestPartner
}

// wardItems mark the buyer as the team's vision support.
var wardItems = map[string]bool{
	"item_ward_observer":  true,
	"item_ward_sentry":    true,
	"item_ward_dispenser": true,
}

// assignPositions classifies each player to a Dota position 1-5 — and ALWAYS
// emits a clean permutation of 1..5 per team.
//
// v4.7.5 — the same rule as the web coach (ResoAI-web src/lib/engine/rating.ts
// deriveTeamRoles), so the parser and the web agree on the same replay.
//
// Regression (match 9029043679, reported): the previous version let a lane's
// NET WORTH at mid-game pick its core, and a support's kill gold beat a slow
// carry's farm — a safe-lane Io carry (167 last hits, 2 wards) came out pos 4
// and the Zeus beside him (97 last hits, 15 wards) pos 1; a lone safe-lane
// Lion with 18 wards became Dire's carry and a 25k Monkey King tagged
// "jungle" the leftover pos 4.
//
// Algorithm:
//  1. Core score = last hits at 10 minutes and over the match, each as a share
//     of the team's best, averaged, minus 0.4 × min(1, wards / minute) — wards
//     placed or bought, whichever is larger. Kill gold no longer counts.
//  2. The three best are cores — except that a lone mid-laner who did less
//     than a quarter of the team's warding is always a core.
//  3. Lanes name the slots: mid core → 2, safe core → 1, off core → 3;
//     leftover cores take the free core slots, the farmer first.
//  4. Supports: the one who stood the safe lane is 5, the off-lane one 4; when
//     lanes don't tell them apart, the one who farmed more is 4.
//
// lanes must be the EXPORTED lanes (laneStats.lane) — the web re-derives from
// those, so anything else lets the two disagree.
//
// Returns map[playerIdx]position.
func assignPositions(state *ParserState, lanes map[int]string, duration float64) map[int]int {
	minutes := float64(int(duration)) / 60
	if minutes < 10 {
		minutes = 10
	}
	lh10 := func(ps *PlayerState) float64 {
		// MinuteSnapshots[9] is lastHitsPerMinute[9] in the JSON.
		if len(ps.MinuteSnapshots) >= 10 {
			return float64(ps.MinuteSnapshots[9].LH)
		}
		return 0
	}
	wards := func(ps *PlayerState) float64 {
		bought := 0
		for _, it := range ps.ItemPurchases {
			if wardItems[it.ItemName] {
				bought++
			}
		}
		if len(ps.Wards) > bought {
			return float64(len(ps.Wards))
		}
		return float64(bought)
	}

	pos := make(map[int]int, 10)
	for _, side := range []bool{true, false} {
		var team []int
		for i := 0; i < 10; i++ {
			// Empty slots (HeroID 0 — a 1v1 or a lobby with gaps) are no one's
			// teammate; they fall back to the caller's default.
			if state.Players[i].IsRadiant == side && state.Players[i].HeroID > 0 {
				team = append(team, i)
			}
		}
		if len(team) != 5 {
			// Not a 5-player side: rank by last hits, never past slot 5.
			sort.SliceStable(team, func(a, b int) bool {
				return state.Players[team[a]].LastHits > state.Players[team[b]].LastHits
			})
			for k, i := range team {
				p := k + 1
				if p > 5 {
					p = 5
				}
				pos[i] = p
			}
			continue
		}

		maxLh10, maxLh := 1.0, 1.0
		teamWards := 0.0
		for _, i := range team {
			ps := state.Players[i]
			if v := lh10(ps); v > maxLh10 {
				maxLh10 = v
			}
			if v := float64(ps.LastHits); v > maxLh {
				maxLh = v
			}
			teamWards += wards(ps)
		}
		score := make(map[int]float64, 5)
		for _, i := range team {
			ps := state.Players[i]
			penalty := wards(ps) / minutes
			if penalty > 1 {
				penalty = 1
			}
			score[i] = (lh10(ps)/maxLh10+float64(ps.LastHits)/maxLh)/2 - 0.4*penalty
		}
		farmerFirst := func(list []int) {
			sort.SliceStable(list, func(a, b int) bool {
				sa, sb := score[list[a]], score[list[b]]
				if sa != sb {
					return sa > sb
				}
				return state.Players[list[a]].NetWorth > state.Players[list[b]].NetWorth
			})
		}

		soloMid := -1
		var mids []int
		for _, i := range team {
			if lanes[i] == "mid" {
				mids = append(mids, i)
			}
		}
		if len(mids) == 1 && (teamWards < 5 || wards(state.Players[mids[0]]) < 0.25*teamWards) {
			soloMid = mids[0]
		}
		var ranked []int
		for _, i := range team {
			if i != soloMid {
				ranked = append(ranked, i)
			}
		}
		farmerFirst(ranked)
		var cores []int
		if soloMid >= 0 {
			cores = append([]int{soloMid}, ranked[:2]...)
		} else {
			cores = append([]int(nil), ranked[:3]...)
		}
		isCore := make(map[int]bool, 3)
		for _, i := range cores {
			isCore[i] = true
		}
		var supports []int
		for _, i := range team {
			if !isCore[i] {
				supports = append(supports, i)
			}
		}
		farmerFirst(supports)
		farmerFirst(cores)

		assigned := make(map[int]int, 5)
		used := make(map[int]bool, 5)
		for _, ls := range []struct {
			lane string
			slot int
		}{{"mid", 2}, {"safe", 1}, {"off", 3}} {
			for _, i := range cores {
				if _, taken := assigned[i]; !taken && lanes[i] == ls.lane {
					assigned[i] = ls.slot
					used[ls.slot] = true
					break
				}
			}
		}
		var free []int
		for s := 1; s <= 3; s++ {
			if !used[s] {
				free = append(free, s)
			}
		}
		k := 0
		for _, i := range cores {
			if _, taken := assigned[i]; !taken {
				assigned[i] = free[k]
				k++
			}
		}

		richer, poorer := supports[0], supports[1]
		var inSafe, inOff []int
		for _, i := range supports {
			switch lanes[i] {
			case "safe":
				inSafe = append(inSafe, i)
			case "off":
				inOff = append(inOff, i)
			}
		}
		five := poorer
		if len(inSafe) == 1 {
			five = inSafe[0]
		} else if len(inOff) == 1 {
			if inOff[0] == richer {
				five = poorer
			} else {
				five = richer
			}
		}
		assigned[five] = 5
		if five == richer {
			assigned[poorer] = 4
		} else {
			assigned[richer] = 4
		}

		for i, p := range assigned {
			pos[i] = p
		}
	}
	return pos
}

// xpmAtTen returns XP per minute at 10 minutes using the best available source:
// 1. Entity XP (m_iTotalEarnedXP) if available
// 2. Combat log accumulated XP
// 3. Level-based XP estimation as fallback
func xpmAtTen(ps *PlayerState) int {
	// Prefer entity XP if captured at minute 10
	if ps.EntityXPAt10 > 0 {
		return ps.EntityXPAt10 / 10
	}
	// Combat log XP (may undercount)
	if ps.XPAt10 > 0 {
		return ps.XPAt10 / 10
	}
	// Level-based fallback
	if ps.LevelAt10 > 0 && ps.LevelAt10 < len(xpForLevel) {
		return xpForLevel[ps.LevelAt10] / 10
	}
	return 0
}

// genericAbilities is a set of abilities shared by all heroes that should not appear in skill build
var genericAbilities = map[string]bool{
	"capture":                       true,
	"twin_gate_portal_warp":         true,
	"abyssalunderlord_portal_warp":  true,
	"lamp_use":                      true,
	"plus_highfive":                 true,
	"plus_guildbanner":              true,
	"generic_hidden":                true,
	"neutral_upgrade":               true,
	"special_bonus_base":            true,
}

// observeHeroAbility handles one ability slot of a player's hero entity.
// Stolen spells are never skill points. The first sighting of an entity is
// its baseline: a new entity (morphed or devoured ability, re-created slot)
// appearing at level N is not N skill points. Only a later level rise of
// the same entity is recorded.
func (s *ParserState) observeHeroAbility(player int, idx int32, name string, level int, stolen bool, t float64) {
	if stolen {
		delete(s.SkillAbilities, idx)
		return
	}
	sa, ok := s.SkillAbilities[idx]
	if !ok || sa.Player != player || sa.Name != name {
		s.SkillAbilities[idx] = &skillAbility{Player: player, Name: name, Level: level}
		return
	}
	if level > sa.Level {
		sa.Level = level
		s.recordSkillUp(player, name, level, t, s.SkillHidden[idx])
	}
}

// observeAbilityLevel handles a level change seen on the ability entity
// itself (it can arrive before the hero entity's next update). It is
// credited only when a real hero's scan already claimed this entity.
func (s *ParserState) observeAbilityLevel(idx int32, name string, level int, t float64) {
	sa, ok := s.SkillAbilities[idx]
	if !ok || sa.Name != name || level <= sa.Level {
		return
	}
	sa.Level = level
	s.recordSkillUp(sa.Player, name, level, t, s.SkillHidden[idx])
}

// recordSkillUp takes one ability (or talent) level rise. Where the hero's spent skill points are known
// (v4.10.0) the rise waits for a point spent within skillMatchWindow — matchSkills; otherwise (older replays
// without the counters) it is recorded at once, as before.
func (s *ParserState) recordSkillUp(player int, name string, level int, t float64, hidden bool) {
	ps := s.Players[player]
	if level <= ps.PrevAbilityLvls[name] {
		return
	}
	if ps.SpentSeen {
		// talents cost no skill point (7.41: a separate pick at 10/15/20/25) yet Valve lists them; the attribute
		// bonus costs one like an ability
		if strings.HasPrefix(name, "special_bonus_") && name != "special_bonus_attributes" {
			s.appendSkillUp(player, name, level, t)
			return
		}
		ps.PendingRises = append(ps.PendingRises, pendingRise{Name: name, Level: level, T: t, Hidden: hidden})
		s.matchSkills(player, t)
		return
	}
	s.appendSkillUp(player, name, level, t)
}

type pendingRise struct {
	Name   string
	Level  int
	T      float64
	Hidden bool
}

// skillMatchWindow: a level rise and its spent point arrive on two entities (ability, hero) — a talent's rise
// was seen up to a few seconds after its point; skillSettle: rises of one tick are matched together, so a visible
// ability can win over its hidden twin.
const (
	skillMatchWindow = 3.0
	skillSettle      = 0.1
)

// skillSpent takes the hero's spent skill points; each new one waits for its level rise.
func (s *ParserState) skillSpent(player, spent int, t float64) {
	ps := s.Players[player]
	for n := ps.Spent; n < spent; n++ {
		ps.SkillCredits = append(ps.SkillCredits, t)
	}
	if spent > ps.Spent {
		ps.Spent = spent
	}
	ps.SpentSeen = true
	s.matchSkills(player, t)
}

// matchSkills turns level rises into skill-build entries, one per spent point, as Valve's ability_upgrades
// count them: of the rises near a spent point the visible one wins (Snowball over Launch Snowball, Tether over
// Tether Break, Spirits over Spirits In/Out), then the nearest in time; a rise no point paid for — an Aghanim's
// grant, Invoke, a linked sub-ability — is dropped. now = +Inf flushes at the end of the replay.
func (s *ParserState) matchSkills(player int, now float64) {
	ps := s.Players[player]
	keptCredits := ps.SkillCredits[:0]
	for _, c := range ps.SkillCredits {
		best := -1
		for i, r := range ps.PendingRises {
			if now-r.T < skillSettle || math.Abs(r.T-c) > skillMatchWindow {
				continue
			}
			if best < 0 {
				best = i
				continue
			}
			b := ps.PendingRises[best]
			if (b.Hidden && !r.Hidden) || (b.Hidden == r.Hidden && math.Abs(r.T-c) < math.Abs(b.T-c)) {
				best = i
			}
		}
		if best >= 0 {
			r := ps.PendingRises[best]
			ps.PendingRises = append(ps.PendingRises[:best], ps.PendingRises[best+1:]...)
			if r.Name == "special_bonus_attributes" && abilitiesMaxed(ps) {
				ps.PrevAbilityLvls[r.Name] = r.Level // forced: nowhere else to put the point, Valve does not list it
			} else {
				s.appendSkillUp(player, r.Name, r.Level, r.T)
			}
			continue
		}
		if now-c <= skillMatchWindow {
			keptCredits = append(keptCredits, c) // its rise may still come
		}
	}
	ps.SkillCredits = keptCredits
	kept := ps.PendingRises[:0]
	for _, r := range ps.PendingRises {
		if now-r.T <= skillMatchWindow {
			kept = append(kept, r)
		}
	}
	ps.PendingRises = kept
}

// abilitiesMaxed: no basic ability and not the ultimate can take a point at the hero's level — basics at their
// maximum (4; 7 for a hero whose basics go past 4, Invoker's orbs), the ultimate at 1/2/3 by levels 6/12/18. A
// point then goes to the attribute bonus by force, and Valve's ability_upgrades leave it out (Naga Siren's
// eight from level 15 on, 9013916315), while an attribute bonus chosen over an open ability is listed (Magnus
// with Shockwave at 1).
func abilitiesMaxed(ps *PlayerState) bool {
	basicMax := 4
	for _, l := range ps.SlotLevels[:3] {
		if l > 4 {
			basicMax = 7
		}
	}
	for _, l := range ps.SlotLevels[:3] {
		if l < basicMax {
			return false
		}
	}
	ult := ps.Level / 6
	if ult > 3 {
		ult = 3
	}
	return ps.SlotLevels[5] >= ult
}

func (s *ParserState) appendSkillUp(player int, name string, level int, t float64) {
	ps := s.Players[player]
	if level <= ps.PrevAbilityLvls[name] {
		return
	}
	ps.SkillBuild = append(ps.SkillBuild, SkillLevelUp{
		Time:        t,
		AbilityName: name,
		Level:       level,
		HeroLevel:   ps.Level,
	})
	ps.PrevAbilityLvls[name] = level
}

// filterSkillBuild removes generic/shared abilities and sorts by time
func filterSkillBuild(raw []SkillLevelUp) []SkillLevelUp {
	result := make([]SkillLevelUp, 0, len(raw))
	// Deduplicate: same ability+level = keep only first occurrence
	seen := make(map[string]bool)
	for _, s := range raw {
		if genericAbilities[s.AbilityName] {
			continue
		}
		key := fmt.Sprintf("%s_%d", s.AbilityName, s.Level)
		if seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, s)
	}
	// Sort by time
	sort.Slice(result, func(i, j int) bool {
		return result[i].Time < result[j].Time
	})
	return result
}

// talentExcludedNames are special_bonus_* abilities that are not real
// talent-tree choices (shared stat/placeholder abilities present on heroes).
var talentExcludedNames = map[string]bool{
	"special_bonus_attributes": true,
	"special_bonus_base":       true,
}

// buildTalents converts observed talent slots (ability slot index → info)
// into the list of chosen talents (ability level >= 1). Hero ability lists
// carry the 8 talents in tier order (two per tier: 10/10/15/15/20/20/25/25),
// so when exactly 8 talent slots are present the tier is derived from the
// pair position. Otherwise Level is left 0 (omitted in JSON) and chosen
// talents are listed in slot order.
func buildTalents(slots map[int]AbilityEntityInfo) []Talent {
	keys := make([]int, 0, len(slots))
	for k := range slots {
		if talentExcludedNames[slots[k].Name] {
			continue
		}
		keys = append(keys, k)
	}
	sort.Ints(keys)

	tiers := []int{10, 10, 15, 15, 20, 20, 25, 25}
	deriveTier := len(keys) == len(tiers)

	talents := make([]Talent, 0, 4)
	for pos, k := range keys {
		info := slots[k]
		if info.Level < 1 {
			continue
		}
		t := Talent{Name: info.Name}
		if deriveTier {
			t.Level = tiers[pos]
		}
		talents = append(talents, t)
	}
	return talents
}

// runeModifierToType maps modifier names to rune type IDs
var runeModifierToType = map[string]int{
	"modifier_rune_doubledamage": 0,
	"modifier_rune_haste":        1,
	"modifier_rune_illusion":     2,
	"modifier_rune_invis":        3,
	"modifier_rune_regen":        4,
	"modifier_rune_arcane":       6,
	"modifier_rune_shield":       9,
}

// buildRuneSummary computes rune pickup summary from rune events (action=1 only)
func buildRuneSummary(runes []RuneEvent) RuneSummary {
	var s RuneSummary
	for _, r := range runes {
		if r.Action != 1 { // only pickups
			continue
		}
		s.Total++
		switch r.RuneType {
		case 0: // DD
			s.DoubleDamage++
			s.PowerRunes++
		case 1: // Haste
			s.Haste++
			s.PowerRunes++
		case 2: // Illusion
			s.Illusion++
			s.PowerRunes++
		case 3: // Invis
			s.Invis++
			s.PowerRunes++
		case 4: // Regen
			s.Regen++
			s.PowerRunes++
		case 5: // Bounty
			s.BountyRunes++
		case 6: // Arcane
			s.Arcane++
			s.PowerRunes++
		case 7: // Water
			s.WaterRunes++
		case 8: // Type 8 — identity unverified in current patch; see RuneSummary doc
			s.Rune8++
		case 9: // Shield
			s.Shield++
			s.PowerRunes++
		}
	}
	return s
}

// detectTeamfights groups hero deaths within a 20-second window into teamfights.
// Requires minimum 3 deaths to qualify as a teamfight.
func detectTeamfights(state *ParserState) []Teamfight {
	type deathInfo struct {
		Time      float64
		PlayerIdx int
		IsRadiant bool
		Killer    int
	}

	// Collect all hero deaths into a single timeline
	var allDeaths []deathInfo
	for i := 0; i < 10; i++ {
		for _, d := range state.Players[i].DeathEvents {
			allDeaths = append(allDeaths, deathInfo{
				Time:      d.Time,
				PlayerIdx: i,
				IsRadiant: state.Players[i].IsRadiant,
				Killer:    d.Killer,
			})
		}
	}

	// Sort by time
	sort.Slice(allDeaths, func(a, b int) bool {
		return allDeaths[a].Time < allDeaths[b].Time
	})

	const window = 20.0  // seconds between deaths to group as same fight
	const minDeaths = 3  // minimum deaths to qualify as teamfight

	var teamfights []Teamfight
	i := 0
	for i < len(allDeaths) {
		cluster := []deathInfo{allDeaths[i]}
		j := i + 1
		for j < len(allDeaths) && allDeaths[j].Time-cluster[len(cluster)-1].Time <= window {
			cluster = append(cluster, allDeaths[j])
			j++
		}

		if len(cluster) >= minDeaths {
			radDeaths, direDeaths := 0, 0
			var deaths []TeamfightDeath
			for _, d := range cluster {
				if d.IsRadiant {
					radDeaths++
				} else {
					direDeaths++
				}
				deaths = append(deaths, TeamfightDeath{
					Time:      d.Time,
					PlayerID:  d.PlayerIdx,
					IsRadiant: d.IsRadiant,
					Killer:    d.Killer,
				})
			}

			winner := "even"
			if radDeaths < direDeaths {
				winner = "radiant"
			} else if direDeaths < radDeaths {
				winner = "dire"
			}

			teamfights = append(teamfights, Teamfight{
				StartTime:     cluster[0].Time,
				EndTime:       cluster[len(cluster)-1].Time,
				Duration:      cluster[len(cluster)-1].Time - cluster[0].Time,
				RadiantDeaths: radDeaths,
				DireDeaths:    direDeaths,
				Winner:        winner,
				Deaths:        deaths,
			})
		}
		i = j
	}
	return teamfights
}

// finalGPM is Valve's gold_per_min (v4.7.4): total earned gold at the game's end
// over the minutes since the horn — equal to OpenDota's on every player of four
// real matches (22–70 min). A replay without the team-data field falls back to
// the net-worth proxy, which undercounts long games: gold lost on deaths, spent on
// buybacks and consumables and sold items is not in net worth (−29% at 70 min).
func finalGPM(totalEarnedGold, netWorth int, duration float64) int {
	gold := totalEarnedGold
	if gold <= 0 {
		gold = netWorth
	}
	return int(float64(gold) / (duration / 60.0))
}

func buildMatchOutput(state *ParserState, duration float64) Match {
	// v4.8.0 safety net: a demo whose m_flGameStartTime never arrives (cut
	// short, corrupt, or a lobby that never started) leaves pregame stamps
	// parked on the epoch. There is no game clock to put them on, so they go
	// back to the raw server clock — exactly what every parser before 4.8.0
	// emitted for them.
	if state.GameStartTime <= 0 {
		state.rebasePreHorn(0)
	}
	assistEventsFromScoreboard(state)

	players := make([]Player, 10)

	// v4.4.4: незакрытые attack-ордера (урон так и не долетел) = реагро
	for _, pd := range state.PendingAggro {
		if pd.t > 0 && pd.t < 600 {
			state.Players[pd.player].TrueReaggroCount++
		}
	}
	_, partners, reportLanes, roamed := detectLanes(state)
	// The web re-derives roles from the same laneStats.lane, so the two can't
	// disagree.
	positions := assignPositions(state, reportLanes, duration)

	// v4.6.0: pulls, laning stun combos, enemy-highground episodes, stacks,
	// camp-block war, measured dead time.
	pulls := detectPulls(state)
	stunComboCounts, stunOverlapWasted, stunComboEvents := detectStunCombos(state)
	hgEntries := detectHgEntries(state)
	tiers := campTiers(state)
	stackEvents := detectStacks(state, tiers)
	stackOutcomes(state, &stackEvents) // v4.13.0
	dewardBounties(state)              // v4.13.0
	campBlocks := detectCampBlocks(state)
	spawnBlocks := detectSpawnBlocks(state, tiers)

	// Close dead spans still open at game end (died into the end screen).
	for i := 0; i < 10; i++ {
		if state.DeadIsOpen[i] && duration > state.DeadOpenT[i] {
			state.DeadSpans[i] = append(state.DeadSpans[i], deadSpan{T0: state.DeadOpenT[i], T1: duration})
			state.DeadIsOpen[i] = false
		}
	}

	// Lane creeps lost to neutrals per physical lane per side (0-12 min):
	// every creepDied pull-death is assigned to the lane of the camp of the
	// nearest pull episode in time; stray deaths without an episode default
	// to the lane classification being unavailable and are skipped.
	type laneKey struct {
		radiant bool
		lane    string
	}
	laneLost := map[laneKey]int{}
	for _, d := range state.PullDeaths {
		if !d.CreepDied || d.T > 720 {
			continue
		}
		bestLane, bestDT := "", 45.0
		for pi := 0; pi < 10; pi++ {
			for _, ev := range pulls[pi] {
				if dt := math.Abs(ev.Time - d.T); dt < bestDT {
					bestDT, bestLane = dt, laneOfCamp(ev.CampX, ev.CampY)
				}
			}
		}
		if bestLane != "" {
			laneLost[laneKey{radiant: d.Radiant, lane: bestLane}]++
		}
	}

	for i := 0; i < 10; i++ {
		ps := state.Players[i]

		gpm := 0
		xpm := 0
		if duration > 0 {
			gpm = finalGPM(ps.TotalEarnedGold, ps.NetWorth, duration)
			xpm = int(float64(ps.XP) / (duration / 60.0))
		}

		// Build per-minute arrays
		var goldPM, xpPM, lhPM, denyPM, nwPM, levelPM []int
		for _, snap := range ps.MinuteSnapshots {
			goldPM = append(goldPM, snap.Gold)
			xpPM = append(xpPM, snap.XP)
			lhPM = append(lhPM, snap.LH)
			denyPM = append(denyPM, snap.Denies)
			nwPM = append(nwPM, snap.NW)
			levelPM = append(levelPM, snap.Level)
		}

		// v4.4.0 timelines pass through as-is (already time-ordered)
		abilityCastEvents := ps.AbilityCastEvents
		itemCastEvents := ps.ItemCastEvents
		nearDeathEvents := ps.NearDeathEvents

		// Build ability cast report
		var abilityCasts []AbilityCast
		for name, count := range ps.AbilityCasts {
			abilityCasts = append(abilityCasts, AbilityCast{
				AbilityName: name,
				Count:       count,
			})
		}
		// Map iteration is random: most casts first, ties by name, so the
		// same demo always yields the same array.
		sort.Slice(abilityCasts, func(a, b int) bool {
			if abilityCasts[a].Count != abilityCasts[b].Count {
				return abilityCasts[a].Count > abilityCasts[b].Count
			}
			return abilityCasts[a].AbilityName < abilityCasts[b].AbilityName
		})

		// Build damage report
		var damageReport []DamageTarget
		for _, dmg := range ps.DamageByTarget {
			damageReport = append(damageReport, *dmg)
		}
		// Target slot order — map iteration is random.
		sort.Slice(damageReport, func(a, b int) bool { return damageReport[a].Target < damageReport[b].Target })

		// Build item usage report (map → sorted slice)
		var itemUsed []ItemUsed
		for name, count := range ps.ItemUsage {
			itemUsed = append(itemUsed, ItemUsed{
				ItemName: name,
				ItemID:   itemNameToID[name],
				Count:    count,
			})
		}
		// Ties by name — equal counts came out in random map order.
		sort.Slice(itemUsed, func(a, b int) bool {
			if itemUsed[a].Count != itemUsed[b].Count {
				return itemUsed[a].Count > itemUsed[b].Count
			}
			return itemUsed[a].ItemName < itemUsed[b].ItemName
		})

		// Build damage received report
		var damageReceivedReport *DamageReceivedReport
		if ps.DamageReceivedPhysical > 0 || ps.DamageReceivedMagical > 0 || ps.DamageReceivedPure > 0 {
			damageReceivedReport = &DamageReceivedReport{
				PhysicalDamage: ps.DamageReceivedPhysical,
				MagicalDamage:  ps.DamageReceivedMagical,
				PureDamage:     ps.DamageReceivedPure,
			}
		}

		// Lane (from pass-1 detection above)
		lane := reportLanes[i]
		laneInt := 0
		switch lane {
		case "safe":
			laneInt = 1
		case "mid":
			laneInt = 2
		case "off":
			laneInt = 3
		case "jungle":
			laneInt = 4
		}

		// Position 1-5 from pass-2 assignment.
		position := positions[i]
		if position == 0 {
			position = 4 // fallback
		}
		// Role: 0 = core (positions 1, 2, 3), 1 = support (positions 4, 5).
		role := 0
		if position >= 4 {
			role = 1
		}

		stats := &PlayerStats{
			GoldPerMinute:       goldPM,
			ExperiencePerMinute: xpPM,
			LastHitsPerMinute:   lhPM,
			DeniesPerMinute:     denyPM,
			NetworthPerMinute:   nwPM,
			Level:               levelPM,
			KillEvents:           ps.KillEvents,
			DeathEvents:          ps.DeathEvents,
			AssistEvents:         ps.AssistEvents,
			ItemPurchases:        ps.ItemPurchases,
			Wards:                ps.Wards,
			Runes:                ps.Runes,
			AbilityCastEvents:    abilityCastEvents,
			ItemCastEvents:       itemCastEvents,
			NearDeathEvents:      nearDeathEvents,
			AbilityCastReport:    abilityCasts,
			HeroDamageReport:     damageReport,
			DamageReceivedReport: damageReceivedReport,
			StunDurationDealt:    stunsOut(ps),
			SkillBuild:           filterSkillBuild(ps.SkillBuild),
			LevelTimes:           ps.LevelTimes,
			ItemUsed:             itemUsed,
			CampStacks:           ps.CampStacks,
			CampsStacked:         ps.CampsStacked,
			CreepsStacked:        ps.CreepsStacked,
			LaneStats: LaneStats{
				Lane:          lane,
				LanePartner:   partners[i],
				Roamed:        roamed[i],
				ReaggroCount:    ps.TrueReaggroCount,
				LaneHarassCount: ps.LaneHarassCount,
				DeathsPreTen:  ps.LaneDeaths,
				LaneDamageTakenPre5: ps.LaneDamageTakenPre5,
				KillsPreTen:   ps.LaneKills,
				AssistsPreTen: ps.LaneAssists,
				NetWorthAtTen: ps.NWAt10,
				LevelAtTen:    ps.LevelAt10,
				GPMAtTen:      ps.NWAt10 / 10,
				XPMAtTen:      xpmAtTen(ps),
				PullsCount:           len(pulls[i]),
				PullEvents:           pulls[i],
				StunComboCount:       stunComboCounts[i],
				StunOverlapWastedSec: stunOverlapWasted[i],
				StunComboEvents:      stunComboEvents[i],
				LaneCreepsLostToNeutrals: laneLost[laneKey{
					radiant: ps.IsRadiant, lane: physicalLane(lane, ps.IsRadiant)}],
			},
			VisionStats: VisionExposure{
				SmokeUsageCount: ps.SmokeCount,
				WardsDewarded:   ps.WardsDewarded,
			},
			RuneStats: buildRuneSummary(ps.Runes),
			TPCount:   ps.TPCount,
			TPTimeline: ps.TPTimeline,
			Cooldowns:  ps.Cooldowns,
			HgEntries:      hgEntries[i],
			HgEntriesCount: len(hgEntries[i]),
			StackEvents:    stackEvents[i],
			DewardEvents:   ps.Dewards,
			Vitals:         ps.Wide.vitals(int(duration)),
			ItemGains:      ps.Wide.ItemGains,
			Inventory:      ps.Wide.Inventory,
			NeutralTimeline: ps.Wide.Neutral,
			CreepKills: CreepKillPhases{
				LaneCreepsPre10:    ps.LaneCreepsPre10,
				LaneCreeps10to25:   ps.LaneCreeps10to25,
				LaneCreeps25Plus:   ps.LaneCreeps25Plus,
				JungleCreepsPre10:  ps.JungleCreepsPre10,
				JungleCreeps10to25: ps.JungleCreeps10to25,
				JungleCreeps25Plus: ps.JungleCreeps25Plus,
				TotalLaneCreeps:    ps.LaneCreepKills,
				TotalJungleCreeps:  ps.JungleCreepKills,
			},
		}
		for _, hg := range hgEntries[i] {
			if hg.Died {
				stats.HgDeaths++
			}
		}
		// v4.6.0: measured dead time — per-death spans and the total.
		stats.TotalDeadTimeSec = applyDeadSpans(state.DeadSpans[i], stats.DeathEvents)

		players[i] = Player{
			SteamAccountID:      ps.SteamID,
			HeroID:              ps.HeroID,
			HeroName:            getHeroName(ps.HeroID),
			IsRadiant:           ps.IsRadiant,
			IsVictory:           (ps.IsRadiant && state.RadiantWin) || (!ps.IsRadiant && !state.RadiantWin),
			Kills:               ps.Kills,
			Deaths:              ps.Deaths,
			Assists:             ps.Assists,
			Networth:            ps.NetWorth,
			GoldPerMinute:       gpm,
			ExperiencePerMinute: xpm,
			NumLastHits:         ps.LastHits,
			NumDenies:           ps.Denies,
			Level:               ps.Level,
			HeroDamage:          valveOr(ps.HasValveDamage, ps.ValveHeroDamage, ps.HeroDamage),
			TowerDamage:         valveOr(ps.HasValveDamage, ps.ValveTowerDamage, ps.TowerDamage),
			HeroHealing:         ps.HeroHealing,
			Lane:                laneInt,
			Role:                role,
			Position:            position,
			Item0ID:             itemNameToID[ps.FinalItems[0]],
			Item1ID:             itemNameToID[ps.FinalItems[1]],
			Item2ID:             itemNameToID[ps.FinalItems[2]],
			Item3ID:             itemNameToID[ps.FinalItems[3]],
			Item4ID:             itemNameToID[ps.FinalItems[4]],
			Item5ID:             itemNameToID[ps.FinalItems[5]],
			Backpack0:           ps.Backpack[0],
			Backpack1:           ps.Backpack[1],
			Backpack2:           ps.Backpack[2],
			Neutral0ID:          itemNameToID[ps.FinalNeutral],
			Item0Name:           ps.FinalItems[0],
			Item1Name:           ps.FinalItems[1],
			Item2Name:           ps.FinalItems[2],
			Item3Name:           ps.FinalItems[3],
			Item4Name:           ps.FinalItems[4],
			Item5Name:           ps.FinalItems[5],
			NeutralName:         ps.FinalNeutral,
			Talents:             buildTalents(ps.TalentSlots),
			Stats:               stats,
		}
	}

	// Sort item purchases by time
	for i := range players {
		if players[i].Stats != nil {
			sort.Slice(players[i].Stats.ItemPurchases, func(a, b int) bool {
				return players[i].Stats.ItemPurchases[a].Time < players[i].Stats.ItemPurchases[b].Time
			})
		}
	}

	// Calculate networth leads (use real team membership, not player_id index)
	var nwLeads, xpLeads []int
	maxMinutes := int(duration / 60)
	for m := 0; m < maxMinutes; m++ {
		var radNW, direNW, radXP, direXP int
		for i := 0; i < 10; i++ {
			if m < len(players[i].Stats.NetworthPerMinute) {
				if players[i].IsRadiant {
					radNW += players[i].Stats.NetworthPerMinute[m]
					radXP += players[i].Stats.ExperiencePerMinute[m]
				} else {
					direNW += players[i].Stats.NetworthPerMinute[m]
					direXP += players[i].Stats.ExperiencePerMinute[m]
				}
			}
		}
		nwLeads = append(nwLeads, radNW-direNW)
		xpLeads = append(xpLeads, radXP-direXP)
	}

	// Horn wall-clock: replay-start wall-clock + (hornTick × tickInterval).
	// Only emit if we captured both endpoints; otherwise 0 and the field is
	// omitempty-elided so consumers can detect "unknown" cleanly.
	var hornDateTime int64
	if state.StartTime > 0 && state.HornTick > 0 && state.TickInterval > 0 {
		hornDateTime = state.StartTime + int64(float64(state.HornTick)*float64(state.TickInterval))
	}

	// Fill WallStart of each pause from its start tick (parallel slice).
	if state.StartTime > 0 && state.TickInterval > 0 {
		for i := range state.Pauses {
			if i < len(state.PauseStartTicks) {
				state.Pauses[i].WallStart = state.StartTime + int64(float64(state.PauseStartTicks[i])*float64(state.TickInterval))
			}
		}
	}

	buildings, buildingHP := buildingsOut(state.Obj.buildings, state.Obj.hpRows, int(duration))
	return Match{
		ID:                     state.MatchID,
		GameMode:               state.GameMode,
		LobbyType:              state.LobbyType,
		DidRadiantWin:          state.RadiantWin,
		DurationSeconds:        int(duration),
		StartDateTime:          state.StartTime,
		HornDateTime:           hornDateTime,
		Pauses:                 state.Pauses,
		RadiantNetworthLeads:   nwLeads,
		RadiantExperienceLeads: xpLeads,
		RoshanKills:            state.RoshanKills,
		AegisEvents:            state.AegisEvents,
		TormentorKills:         state.TormentorKills,
		Buybacks:               state.Buybacks,
		RuneSpawns:             state.RuneSpawns,
		BuildingKills:          state.BuildingKills,
		Teamfights:             detectTeamfights(state),
		PositionSamples:        state.PositionSamples,
		PositionTrack:          trackUntil(state.PositionTrack, int(duration)),
		CreepKillTrack:         creepKillTrack(state),
		LaneWaveTrack:          waveUntil(state.LaneWaveTrack, int(duration)),
		Towers:                 towerCells(state.TowerCells),
		SmokeEvents:            detectSmokeEvents(state),
		CampBlocks:             campBlocks,
		SpawnBlocks:            spawnBlocks,
		DamageSeconds:          damageSeconds(state.DamageHits),
		ObjectiveDamageSeconds: objectiveSeconds(state.ObjectiveHits),
		ControlEvents:          state.ModEvents,
		Buildings:              buildings,
		BuildingHealth:         buildingHP,
		HealSeconds:            healSeconds(state.Obj.Heals),
		IllusionDamageSeconds:  illusionSeconds(state.Obj.IllusHits),
		IllusionKills:          state.Obj.IllusKills,
		GlyphEvents:            state.Obj.Glyphs,
		Players:                players,
		ParsedFromReplay:       true,
		ParserVersion:          parserVersion,
	}
}

// detectSmokeEvents группирует raw modifier_smoke_of_deceit events в командные
// смоки: ≥4 героев одной стороны в окне 1.5s. Для каждой группы — outcome за
// 60s: kills/deaths участников, towers упавшие на стороне противника от
// участников, runes подобранные участниками.
func detectSmokeEvents(state *ParserState) []SmokeEvent {
	if len(state.SmokeModifierAdds) == 0 {
		return nil
	}
	// Сортируем по времени.
	raw := make([]SmokeModifierAdd, len(state.SmokeModifierAdds))
	copy(raw, state.SmokeModifierAdds)
	sort.Slice(raw, func(i, j int) bool { return raw[i].Time < raw[j].Time })

	// Какая сторона у игрока (radiant)? IsRadiant в Player итоговом — но он не
	// готов на момент detectSmokeEvents. PlayerState хранит TeamNumber (2=rad,3=dire)?
	// Проще: state.Players[idx] *PlayerState — у него уже есть IsRadiant установлен.
	playerIsRadiant := func(idx int) bool {
		if idx < 0 || idx >= 10 || state.Players[idx] == nil {
			return false
		}
		return state.Players[idx].IsRadiant
	}

	// v4.3.1: rolling-gap кластеризация по стороне. Смок-применения у команды
	// приходят ступенчато (игроки жмут смок не идеально синхронно), поэтому
	// мерджим add в открытый кластер той же стороны, если он в пределах gap от
	// ПОСЛЕДНЕГО add (а не от старта). Раздельные смоки (>gap друг от друга)
	// дают разные кластеры. Порог участников снижен до 2 — дуо/трио-смоки это
	// тоже координированный смок-мув. Старый порог (≥4 в окне 1.5с от старта)
	// ловил только полнокомандные синхронные смоки и кратно занижал счёт.
	const gapWindowSec = 4.0
	const outcomeWindowSec = 60.0
	const minParticipants = 2

	type cluster struct {
		startTime    float64
		isRadiant    bool
		participants map[int]struct{}
	}
	var clusters []cluster
	open := [2]int{-1, -1}        // индекс открытого кластера: [0]=radiant, [1]=dire
	lastTime := [2]float64{0, 0}  // время последнего add в открытом кластере
	for _, ev := range raw {
		s := 1
		if playerIsRadiant(ev.PlayerIdx) {
			s = 0
		}
		if open[s] >= 0 && ev.Time-lastTime[s] <= gapWindowSec {
			clusters[open[s]].participants[ev.PlayerIdx] = struct{}{}
		} else {
			clusters = append(clusters, cluster{
				startTime:    ev.Time,
				isRadiant:    s == 0,
				participants: map[int]struct{}{ev.PlayerIdx: {}},
			})
			open[s] = len(clusters) - 1
		}
		lastTime[s] = ev.Time
	}

	// v4.7.0: sorted removes — per participant the first REMOVE after the
	// cluster start ends their smoke. Capped at +90s so a lost event can't
	// leak across the game; a re-smoke inside the window refreshes the
	// modifier and merges the removes — accepted, noted in SmokeRoute docs.
	removes := make([]SmokeModifierAdd, len(state.SmokeModifierRemoves))
	copy(removes, state.SmokeModifierRemoves)
	sort.Slice(removes, func(i, j int) bool { return removes[i].Time < removes[j].Time })

	// Эмитим только кластеры с ≥minParticipants. Для каждого считаем outcome.
	var out []SmokeEvent
	for _, c := range clusters {
		if len(c.participants) < minParticipants {
			continue
		}
		parts := make([]int, 0, len(c.participants))
		for idx := range c.participants {
			parts = append(parts, idx)
		}
		sort.Ints(parts)
		partSet := c.participants

		windowEnd := c.startTime + outcomeWindowSec
		kills, deaths, towers, runes := 0, 0, 0, 0

		// Kills BY смокеров: смотрим Stats.KillEvents игроков-участников.
		for idx := range partSet {
			if state.Players[idx] == nil {
				continue
			}
			for _, k := range state.Players[idx].KillEvents {
				if k.Time >= c.startTime && k.Time <= windowEnd {
					kills++
				}
			}
			for _, d := range state.Players[idx].DeathEvents {
				if d.Time >= c.startTime && d.Time <= windowEnd {
					deaths++
				}
			}
			for _, r := range state.Players[idx].Runes {
				if r.Action == 1 && r.Time >= c.startTime && r.Time <= windowEnd {
					runes++
				}
			}
		}

		// Towers: BuildingKills где IsRadiant противника, killer в участниках, время в окне.
		for _, b := range state.BuildingKills {
			if b.Time < c.startTime || b.Time > windowEnd {
				continue
			}
			// Только вражеские здания (противоположная сторона).
			if b.IsRadiant == c.isRadiant {
				continue
			}
			if _, ok := partSet[b.KillerPlayer]; !ok {
				continue
			}
			towers++
		}

		ev := SmokeEvent{
			GameTime:     c.startTime,
			Participants: parts,
			IsRadiant:    c.isRadiant,
			Outcome: SmokeOutcome{
				KillsWithin60s:  kills,
				DeathsWithin60s: deaths,
				TowersWithin60s: towers,
				RunesWithin60s:  runes,
			},
		}

		// v4.7.0: activation point + per-participant routes.
		const routePreRollSec = 15.0 // approach direction before the click
		const routeCapSec = 50.0     // path cap when no REMOVE was found (smoke ≈45s)
		const removeCapSec = 90.0    // REMOVE search window
		const routeStepSec = 1.8     // thin PosHistory (~1/s) to keep JSON sane
		var sumX, sumY float64
		var nPos int
		anyEnd := false
		for _, idx := range parts {
			r := SmokeRoute{Idx: idx}
			// v4.8.1: found, not "> 0" — a smoke pressed before the horn ends at a negative
			// game time, and 0 is the horn itself, a perfectly ordinary moment.
			hasEnd := false
			for _, rm := range removes {
				if rm.PlayerIdx == idx && rm.Time > c.startTime && rm.Time <= c.startTime+removeCapSec {
					r.EndTime = rm.Time
					hasEnd = true
					break
				}
			}
			pathEnd := c.startTime + routeCapSec
			if hasEnd {
				pathEnd = r.EndTime
			}
			lastT := math.Inf(-1)
			for _, ps := range state.PosHistory[idx] {
				if ps.T < c.startTime-routePreRollSec || ps.T > pathEnd {
					continue
				}
				if ps.T-lastT < routeStepSec {
					continue
				}
				lastT = ps.T
				r.Path = append(r.Path, PathPoint{T: ps.T, X: ps.X, Y: ps.Y})
			}
			if hasEnd {
				if ex, ey, ok := posAtFresh(state.PosHistory[idx], r.EndTime, 5.0); ok {
					r.EndX = ex
					r.EndY = ey
				}
			}
			if ax, ay, ok := posAtFresh(state.PosHistory[idx], c.startTime, 5.0); ok {
				sumX += ax
				sumY += ay
				nPos++
			}
			if hasEnd && (!anyEnd || r.EndTime > ev.EndTime) {
				ev.EndTime = r.EndTime
				anyEnd = true
			}
			ev.Routes = append(ev.Routes, r)
		}
		if nPos > 0 {
			ev.X = math.Round(sumX/float64(nPos)*10) / 10
			ev.Y = math.Round(sumY/float64(nPos)*10) / 10
		}

		out = append(out, ev)
	}
	return out
}

// ============= v4.6.0: PULLS / STUN COMBOS / HIGHGROUND =============

// detectPulls (v2) finds pull episodes from wave-at-camp presence: a lane
// wave parked inside a camp (creep entity within 9 cells of the spawner for
// ≥6s) is an engagement. Attribution follows the player's own convention —
// "the pull is counted from the first poke into the neutrals": the earliest
// hero->neutral hit at that camp in [contact-20s, contact-window end] wins;
// a body pull without hits falls back to the nearest same-window hero by
// position history (≤20 cells). A puller from the OPPOSITE side of the
// engaged wave is an aggressive stack-pull onto the enemy wave
// (ontoEnemyWave). Engagements need neutral evidence (a deletion at the camp
// or a creep<->neutral death nearby in time) so a wave idling near an EMPTY
// blocked camp never counts. Legacy death-cluster seeding (v1) survives as a
// fallback for engagements the wave tracker missed. Validated frame-by-frame
// against 8922693443 (Io 2:55/4:23/5:22+5:37 double, Mirana 2× small,
// Dark Willow 2× big, Undying 0).
func detectPulls(state *ParserState) [10][]PullEvent {
	var out [10][]PullEvent
	if len(state.CampSpawners) == 0 {
		return out
	}

	deaths := make([]pullDeathRec, len(state.PullDeaths))
	copy(deaths, state.PullDeaths)
	sort.Slice(deaths, func(i, j int) bool { return deaths[i].T < deaths[j].T })

	// Every poke belongs to exactly ONE camp — its nearest within 8 cells.
	// A radius test per episode double-counted hits between adjacent camps
	// (8-10 cells apart around the safe lanes) and smeared attributions.
	hitCamp := make([]int, len(state.HeroNeutHits))
	for i, h := range state.HeroNeutHits {
		hitCamp[i] = nearestCampIdx(state, h.X, h.Y, 8)
	}
	hitsAtCamp := func(ci int, t0, t1 float64) []neutHit {
		var hs []neutHit
		for i, h := range state.HeroNeutHits {
			if hitCamp[i] == ci && h.T >= t0 && h.T <= t1 {
				hs = append(hs, h)
			}
		}
		return hs
	}
	nearestByHistory := func(cx, cy, t0, t1 float64) (int, float64) {
		bestIdx, bestD := -1, math.MaxFloat64
		for i := 0; i < 10; i++ {
			for _, s := range state.PosHistory[i] {
				if s.T < t0 || s.T > t1 {
					continue
				}
				if d := math.Hypot(s.X-cx, s.Y-cy); d < bestD {
					bestD, bestIdx = d, i
				}
			}
		}
		return bestIdx, bestD
	}
	// Neutral evidence must be POSITIONAL (a deletion at this very camp):
	// combat-log deaths carry no location, and lanes run within 2-6 cells of
	// some camps — time-only evidence turned every passing wave into a pull.
	campHasEvidence := func(cx, cy, t0, t1 float64) bool {
		for _, nd := range state.NeutDeletions {
			if nd.T >= t0-5 && nd.T <= t1+45 {
				if dx, dy := nd.X-cx, nd.Y-cy; dx*dx+dy*dy <= 12*12 {
					return true
				}
			}
		}
		return false
	}
	pullDeathsIn := func(radiantWave bool, t0, t1 float64) int {
		n := 0
		for _, d := range deaths {
			if d.Radiant == radiantWave && d.T >= t0-5 && d.T <= t1+20 {
				n++
			}
		}
		return n
	}
	creepsDiedIn := func(radiantWave bool, t0, t1 float64) int {
		n := 0
		for _, d := range deaths {
			if d.CreepDied && d.Radiant == radiantWave && d.T >= t0-5 && d.T <= t1+20 {
				n++
			}
		}
		return n
	}

	type pullEpisode struct {
		player     int
		ev         PullEvent
		t0, t1     float64
		campIdx    int
		engagedRad bool // the wave whose creeps ev.CreepsDied counts
	}
	var episodes []pullEpisode

	// Sorted camp order — map iteration is random, and two episodes with
	// the same poke (a camp's Radiant and Dire runs) then reached the merge
	// below in a different order on each run of the same demo.
	campIdxs := make([]int, 0, len(state.CampWaveRuns))
	for ci := range state.CampWaveRuns {
		campIdxs = append(campIdxs, ci)
	}
	sort.Ints(campIdxs)
	for _, ci := range campIdxs {
		runsBySide := state.CampWaveRuns[ci]
		if ci >= len(state.CampSpawners) {
			continue
		}
		cx, cy := state.CampSpawners[ci][0], state.CampSpawners[ci][1]
		for _, side := range []bool{true, false} {
			runs := runsBySide.Dire
			if side {
				runs = runsBySide.Rad
			}
			for _, r := range runs {
				// A wave WALKING past a lane-adjacent camp pings the radius
				// for ~6-9s; an engaged wave parks. ≥10s dwell, ≥12s when no
				// creep<->neutral deaths back the episode up.
				dwell := r.T1 - r.T0
				anyDeaths := pullDeathsIn(true, r.T0, r.T1)+pullDeathsIn(false, r.T0, r.T1) > 0
				if r.T0 > 720 || dwell < 10 || (!anyDeaths && dwell < 12) {
					continue
				}
				if !campHasEvidence(cx, cy, r.T0, r.T1) {
					continue
				}
				hs := hitsAtCamp(ci, r.T0-20, r.T1)
				who, tStart := -1, r.T0
				if len(hs) > 0 {
					sort.Slice(hs, func(a, b int) bool { return hs[a].T < hs[b].T })
					who, tStart = hs[0].Player, hs[0].T
				} else if w, d := nearestByHistory(cx, cy, r.T0-20, r.T1); w >= 0 && d <= 20 {
					who = w
				}
				// No pull exists before the first wave can physically reach
				// a camp (~1:10) — earlier pokes are spawn-block aggro.
				if who < 0 || tStart < 70 || tStart > 720 || state.Players[who] == nil {
					continue
				}
				// Pull direction: if the puller's OWN wave parked at this
				// camp it is a normal pull, no matter what else died around
				// (simultaneous pulls on other lanes pollute time-only death
				// counts); a strong enemy-death surplus overrides. With no
				// own-side run the engaged wave is the enemy's.
				ownSide := state.Players[who].IsRadiant
				ownRuns := runsBySide.Dire
				if ownSide {
					ownRuns = runsBySide.Rad
				}
				ownRunDwell := 0.0
				for _, or_ := range ownRuns {
					lo, hi := math.Max(or_.T0, r.T0-5), math.Min(or_.T1, r.T1+5)
					if hi-lo > ownRunDwell {
						ownRunDwell = hi - lo
					}
				}
				ownEv := pullDeathsIn(ownSide, r.T0, r.T1)
				enemyEv := pullDeathsIn(!ownSide, r.T0, r.T1)
				onto := false
				if ownRunDwell >= 8 {
					onto = enemyEv-ownEv >= 2
				} else if side != ownSide {
					onto = true
				} else {
					onto = enemyEv > ownEv
				}
				engagedSide := ownSide
				if onto {
					engagedSide = !ownSide
				}
				episodes = append(episodes, pullEpisode{
					player: who,
					ev: PullEvent{
						Time:          tStart,
						CampX:         cx,
						CampY:         cy,
						CreepsDied:    creepsDiedIn(engagedSide, r.T0, r.T1),
						OntoEnemyWave: onto,
					},
					t0: r.T0, t1: r.T1, campIdx: ci, engagedRad: engagedSide,
				})
			}
		}
	}

	// One engagement at one camp = ONE pull: overlapping/adjacent windows
	// (≤12s apart) collapse regardless of who else poked — the earliest
	// poke keeps the attribution (episodes are pre-sorted by poke time).
	// Ties (one poke seeds a camp's Radiant AND Dire run) break by camp,
	// then wave-run window, then player — an explicit total order, so the
	// merge never depends on the unstable sort.
	sort.SliceStable(episodes, func(a, b int) bool {
		ea, eb := episodes[a], episodes[b]
		if ea.ev.Time != eb.ev.Time {
			return ea.ev.Time < eb.ev.Time
		}
		if ea.campIdx != eb.campIdx {
			return ea.campIdx < eb.campIdx
		}
		if ea.t0 != eb.t0 {
			return ea.t0 < eb.t0
		}
		if ea.t1 != eb.t1 {
			return ea.t1 < eb.t1
		}
		return ea.player < eb.player
	})
	var merged []pullEpisode
	for _, ep := range episodes {
		dup := false
		for k := range merged {
			m := &merged[k]
			// The poke must land inside the earlier engagement too: a wave
			// that idled at the camp before a NEW poke (camp cleared and
			// respawned in between) only bridged the windows, and the later
			// pull vanished into the earlier one (9006039853, SB 600.7).
			if m.campIdx == ep.campIdx && ep.t0 <= m.t1+12 && m.t0 <= ep.t1+12 && ep.ev.Time <= m.t1+12 {
				if ep.t1 > m.t1 {
					m.t1 = ep.t1
				}
				if ep.ev.CreepsDied > m.ev.CreepsDied {
					m.ev.CreepsDied = ep.ev.CreepsDied
					// Same poke seen through the camp's other wave run: the
					// direction names the wave the count is taken from — a
					// wave walking past with no losses must not decide it
					// (9016805053, Doom 498.2). Merges of different pokes
					// keep the first poke's direction.
					if ep.player == m.player && ep.ev.Time == m.ev.Time {
						m.engagedRad = ep.engagedRad
						m.ev.OntoEnemyWave = state.Players[m.player].IsRadiant != ep.engagedRad
					}
				}
				dup = true
				break
			}
		}
		if !dup {
			merged = append(merged, ep)
		}
	}

	// v1 fallback: death clusters not covered by any wave-run episode (the
	// wave tracker can miss engagements right at its radius edge).
	type cluster struct {
		t0, t1     float64
		radiant    bool
		creepsDied int
		deaths     []float64
	}
	var clusters []cluster
	open := map[bool]int{true: -1, false: -1}
	for _, d := range deaths {
		if ci := open[d.Radiant]; ci >= 0 && d.T-clusters[ci].t1 <= 15 {
			c := &clusters[ci]
			c.t1 = d.T
			c.deaths = append(c.deaths, d.T)
			if d.CreepDied {
				c.creepsDied++
			}
		} else {
			c := cluster{t0: d.T, t1: d.T, radiant: d.Radiant, deaths: []float64{d.T}}
			if d.CreepDied {
				c.creepsDied = 1
			}
			clusters = append(clusters, c)
			open[d.Radiant] = len(clusters) - 1
		}
	}
	for _, c := range clusters {
		if c.t0 > 720 {
			continue
		}
		covered := false
		for _, m := range merged {
			if c.t0 <= m.t1+20 && m.t0 <= c.t1+20 {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		// Camp via deletion votes (v1 mechanism), then first-poke/nearest.
		var campX, campY float64
		haveCamp := false
		bestVotes := 0
		type campVote struct {
			x, y float64
			n    int
		}
		var votes []campVote
		for _, nd := range state.NeutDeletions {
			matchedD := false
			for _, dt := range c.deaths {
				if nd.T >= dt-1 && nd.T <= dt+10 {
					matchedD = true
					break
				}
			}
			if !matchedD {
				continue
			}
			placed := false
			for i := range votes {
				if math.Hypot(votes[i].x-nd.X, votes[i].y-nd.Y) <= 12 {
					votes[i].n++
					placed = true
					break
				}
			}
			if !placed {
				votes = append(votes, campVote{x: nd.X, y: nd.Y, n: 1})
			}
		}
		for _, v := range votes {
			if v.n > bestVotes {
				bestVotes, campX, campY, haveCamp = v.n, v.x, v.y, true
			}
		}
		if !haveCamp {
			continue
		}
		if ci := nearestCampIdx(state, campX, campY, 15); ci >= 0 {
			campX, campY = state.CampSpawners[ci][0], state.CampSpawners[ci][1]
		}
		fbCi := nearestCampIdx(state, campX, campY, 8)
		var hs []neutHit
		if fbCi >= 0 {
			hs = hitsAtCamp(fbCi, c.t0-25, c.t1+5)
		}
		who, tStart := -1, c.t0
		if len(hs) > 0 {
			sort.Slice(hs, func(a, b int) bool { return hs[a].T < hs[b].T })
			who, tStart = hs[0].Player, hs[0].T
		} else if w, d := nearestByHistory(campX, campY, c.t0-20, c.t1+5); w >= 0 && d <= 20 {
			who = w
		}
		if who < 0 {
			continue
		}
		merged = append(merged, pullEpisode{
			player: who,
			ev: PullEvent{
				Time: tStart, CampX: campX, CampY: campY, CreepsDied: c.creepsDied,
				OntoEnemyWave: state.Players[who] != nil && state.Players[who].IsRadiant != c.radiant,
			},
			t0: c.t0, t1: c.t1, campIdx: -1,
		})
	}

	sort.SliceStable(merged, func(a, b int) bool { return merged[a].ev.Time < merged[b].ev.Time })
	for _, ep := range merged {
		out[ep.player] = append(out[ep.player], ep.ev)
	}
	return out
}

// campTiers votes each camp's tier from pack-LEADER species in
// hero->neutral hits at that camp (see campLeaderTier). Per-demo empirical —
// no hardcoded camp map.
func campTiers(state *ParserState) []string {
	votes := make([]map[string]int, len(state.CampSpawners))
	for _, h := range state.HeroNeutHits {
		tier, ok := campLeaderTier[h.Species]
		if !ok {
			continue
		}
		ci := nearestCampIdx(state, h.X, h.Y, 6)
		if ci < 0 {
			continue
		}
		// Skip hits sitting between two adjacent camps (8-10 cells apart
		// around the safe lanes) — a near-tie vote poisons the wrong camp.
		ambiguous := false
		for j, sp := range state.CampSpawners {
			if j == ci {
				continue
			}
			d2 := math.Hypot(sp[0]-h.X, sp[1]-h.Y)
			d1 := math.Hypot(state.CampSpawners[ci][0]-h.X, state.CampSpawners[ci][1]-h.Y)
			if d2-d1 < 2 {
				ambiguous = true
				break
			}
		}
		if ambiguous {
			continue
		}
		if votes[ci] == nil {
			votes[ci] = map[string]int{}
		}
		votes[ci][tier]++
	}
	tiers := make([]string, len(state.CampSpawners))
	for i, v := range votes {
		best, bestN, tied := "", 0, false
		for tier, n := range v {
			if n > bestN {
				best, bestN, tied = tier, n, false
			} else if n == bestN {
				tied = true
			}
		}
		// A tie leaves the tier unknown rather than whichever tier the
		// random map iteration handed out first.
		if tied {
			best = ""
		}
		tiers[i] = best
	}
	return tiers
}

// detectStacks turns m_iCampsStacked increments into located stack events:
// the camp is the one nearest to the stacker shortly before the increment
// (the counter fires at ~x:00 while the stacker is still running out of the
// camp). Increments with no camp within 25 cells stay count-only (they are
// already in campsStacked).
func detectStacks(state *ParserState, tiers []string) [10][]StackEvent {
	var out [10][]StackEvent
	// v4.13.0: a stack goes to the nearest camp that shows a stack at that mark (stackedNear), one stack per camp and
	// mark. The nearest camp alone put the second camp of a pull that stacks two side by side (the counter rising by
	// two at once) on the first one again, and some stacks on a camp that did not spawn at that mark at all.
	taken := map[float64][]int{}
	for _, si := range state.StackIncrs {
		bestCi, bestD := -1, math.MaxFloat64
		// Sample the stacker's position over the aggro-to-credit window.
		for dt := -9.0; dt <= -3.0; dt += 1.0 {
			if x, y, ok := posAtFresh(state.PosHistory[si.Player], si.T+dt, 3); ok {
				if ci := nearestCampIdx(state, x, y, 25); ci >= 0 {
					sp := state.CampSpawners[ci]
					if d := math.Hypot(sp[0]-x, sp[1]-y); d < bestD {
						bestD, bestCi = d, ci
					}
				}
			}
		}
		if bestCi < 0 {
			continue
		}
		mark := math.Round(si.T / 60)
		// none such leaves the nearest camp (the reading before 4.13.0)
		if ci := stackedNear(state, si, taken[mark]); ci >= 0 {
			bestCi = ci
		}
		taken[mark] = append(taken[mark], bestCi)
		ev := StackEvent{
			Time:  math.Round(si.T*10) / 10,
			CampX: state.CampSpawners[bestCi][0],
			CampY: state.CampSpawners[bestCi][1],
		}
		if bestCi < len(tiers) {
			ev.CampTier = tiers[bestCi]
		}
		out[si.Player] = append(out[si.Player], ev)
	}
	return out
}

// stackedNear is the camp nearest the stacker over the aggro-to-credit window (within 25 cells), not in skip, that
// shows a stack at the increment's mark (campStackedAt); -1 when none.
func stackedNear(state *ParserState, si stackIncr, skip []int) int {
	best, bestD := -1, 25.0
	for dt := -9.0; dt <= -3.0; dt += 1.0 {
		x, y, ok := posAtFresh(state.PosHistory[si.Player], si.T+dt, 3)
		if !ok {
			continue
		}
		for ci, sp := range state.CampSpawners {
			d := math.Hypot(sp[0]-x, sp[1]-y)
			if d > bestD || slices.Contains(skip, ci) || !campStackedAt(state, ci, si.T) {
				continue
			}
			best, bestD = ci, d
		}
	}
	return best
}

// campStackedAt: camp ci spawned at the mark t (a creep woke within [t-1, t+3]) while a creep it spawned before was
// alive — the old creeps were out of the box, pulled away.
func campStackedAt(state *ParserState, ci int, t float64) bool {
	woke, old := false, false
	for _, l := range state.SpawnLives {
		if l.camp != ci || l.woke == 0 || l.summoned {
			continue
		}
		switch {
		case l.woke >= t-1 && l.woke <= t+3:
			woke = true
		case l.woke < t-1:
			end := l.killed
			if end == 0 {
				end = l.died
			}
			if end == 0 || end > t {
				old = true
			}
		}
	}
	return woke && old
}

// trackRow is the ten heroes' cells at game second sec: -1,-1 for a hero dead (dying or dead) or not seen yet.
func trackRow(state *ParserState, sec int) PositionTrackRow {
	row := PositionTrackRow{T: sec, P: make([]int, 20)}
	for i := 0; i < 10; i++ {
		x, y := -1, -1
		if pos := state.RealPos[i]; state.LifePrev[i] == 0 && pos[0] > 0 && pos[1] > 0 {
			x, y = int(pos[0]), int(pos[1])
		}
		row.P[2*i], row.P[2*i+1] = x, y
	}
	return row
}

// v4.15.0: lane waves. laneWaveLast — the last game second of laneWaveTrack.
const laneWaveLast = 720

// laneCreep: a live lane creep — its side, the lane it spawned for (0 top, 1 mid, 2 bot) and its cell now.
type laneCreep struct {
	idx     int32
	radiant bool
	lane    int
	x, y    float64
}

// spawnLane: the lane of a creep at its spawn by the barracks. Both bases sit in corners, the side lanes leave them
// along the map's edges and mid along the diagonal, so x−y tells them apart there (top far below 0, bot far above).
func spawnLane(x, y float64) int {
	switch d := x - y; {
	case d < -12:
		return 0
	case d > 12:
		return 2
	}
	return 1
}

// trackLaneCreep keeps one lane creep's cell; a dying or dead creep (m_lifeState ≠ 0) leaves the wave at once,
// before its corpse is deleted.
func trackLaneCreep(s *ParserState, e *manta.Entity) {
	idx := e.GetIndex()
	if ls, ok := e.GetUint64("m_lifeState"); ok && ls != 0 {
		if s.LaneCreeps[idx] != nil {
			s.recordLaneDeath(e) // v4.21.0: the first update that shows a tracked creep dying
		}
		delete(s.LaneCreeps, idx)
		return
	}
	cx, ok := e.GetUint64("CBodyComponent.m_cellX")
	cy, ok2 := e.GetUint64("CBodyComponent.m_cellY")
	if !ok || !ok2 || cx == 0 || cy == 0 {
		return
	}
	c := s.LaneCreeps[idx]
	if c == nil {
		team, okT := e.GetUint64("m_iTeamNum")
		if !okT || (team != 2 && team != 3) {
			return
		}
		c = &laneCreep{idx: idx, radiant: team == 2, lane: spawnLane(float64(cx), float64(cy))}
		s.LaneCreeps[idx] = c
	}
	c.x, c.y = float64(cx), float64(cy)
}

// waveRow: each lane's front creep and live creeps per side at game second sec (LaneWaveRow). Ties go to the
// lower entity index, so the row does not depend on map order.
func waveRow(s *ParserState, sec int) LaneWaveRow {
	row := LaneWaveRow{T: sec, W: make([]int, 18)}
	var front [3][2]*laneCreep
	var n [3][2]int
	for _, c := range s.LaneCreeps {
		side := 1
		if c.radiant {
			side = 0
		}
		n[c.lane][side]++
		f := front[c.lane][side]
		ahead := f == nil
		if f != nil {
			a, b := c.x+c.y, f.x+f.y
			if !c.radiant {
				a, b = -a, -b
			}
			ahead = a > b || (a == b && c.idx < f.idx)
		}
		if ahead {
			front[c.lane][side] = c
		}
	}
	for l := 0; l < 3; l++ {
		for side := 0; side < 2; side++ {
			o := l*6 + side*3
			row.W[o], row.W[o+1], row.W[o+2] = -1, -1, n[l][side]
			if f := front[l][side]; f != nil {
				row.W[o], row.W[o+1] = int(f.x), int(f.y)
			}
		}
	}
	return row
}

// waveUntil keeps the wave rows up to the game's last second.
func waveUntil(rows []LaneWaveRow, last int) []LaneWaveRow {
	n := len(rows)
	for n > 0 && rows[n-1].T > last {
		n--
	}
	return rows[:n]
}

// towerCells: every tower seen, by name.
func towerCells(m map[string][2]float64) []TowerCell {
	out := make([]TowerCell, 0, len(m))
	for name, c := range m {
		out = append(out, TowerCell{Name: name, X: int(c[0]), Y: int(c[1])})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// trackUntil keeps the track's rows up to the game's last second (the replay runs on past the end).
func trackUntil(rows []PositionTrackRow, last int) []PositionTrackRow {
	n := len(rows)
	for n > 0 && rows[n-1].T > last {
		n--
	}
	return rows[:n]
}

// v4.13.0 internal records: a neutral's combat-log death (owner -1 when no player's unit landed it; hx, hy: the
// owner's hero cell then), the gold Valve paid one player in one tick, a ward-kill announcement.
type neutDeath struct {
	t       float64
	species string
	owner   int
	hx, hy  float64
}

type goldTick struct {
	t      float64
	player int
	gold   int
}

type wardChat struct {
	t                 float64
	sentry            bool
	killer, to, value int
	used              bool
}

// sameTick: two stamps of one server tick on the combat-log axis. entityDeathLag: a neutral's m_lifeState leaves alive
// 1-3 ticks after its combat-log death (0.03-0.10 s on 9020064111).
const (
	sameTick       = 0.05
	entityDeathLag = 0.3
)

// campKill is a camp creep's death as the combat log tells it: the owner of the unit that landed it (-1 no player's
// unit, -2 the creep was not seen dying or no death of that tick matched), the tick, the gold Valve paid for it, and
// (v4.21.0) the death's index in NeutDeaths (-1 none).
type campKill struct {
	owner int
	t     float64
	gold  int
	j     int
}

// campKills joins each camp creep's death (SpawnLives.killed) to the combat log's neutral death just before it: the
// same species first (when the replay names it), then the killer's hero nearest the creep's cell — two camps' creeps
// can die in one tick. A creep's gold is the neutral-kill gold Valve paid its killer in that tick, shared evenly by the
// neutrals he killed in it (the remainder to the first). Index = SpawnLives index.
func campKills(state *ParserState) []campKill {
	out := make([]campKill, len(state.SpawnLives))
	for li := range out {
		out[li].owner, out[li].j = -2, -1
	}
	// every (creep, death) pair close enough in time, the best pairs taken first: a death goes to the creep its
	// killer stood nearest, not to whichever creep of the tick came first
	type pair struct {
		li, j int
		score float64
	}
	var pairs []pair
	for li, l := range state.SpawnLives {
		if l.killed <= 0 || l.summoned {
			continue
		}
		sp := l.species
		if sp == "" && state.Parser != nil {
			if name, ok := state.Parser.LookupStringByIndex("UnitNames", l.nameIdx); ok {
				sp = strings.TrimPrefix(name, "npc_dota_neutral_")
			}
		}
		lo := sort.Search(len(state.NeutDeaths), func(j int) bool { return state.NeutDeaths[j].t >= l.killed-entityDeathLag })
		for j := lo; j < len(state.NeutDeaths) && state.NeutDeaths[j].t <= l.killed+sameTick; j++ {
			d := state.NeutDeaths[j]
			score := 50.0 // no cells to compare: after any death whose killer stood near
			if d.owner >= 0 && (d.hx > 0 || d.hy > 0) && (l.kx > 0 || l.ky > 0) {
				score = math.Hypot(d.hx-l.kx, d.hy-l.ky)
			}
			if sp != "" && d.species != sp {
				score += 1000
			}
			pairs = append(pairs, pair{li, j, score + 10*math.Abs(l.killed-d.t)})
		}
	}
	sort.SliceStable(pairs, func(a, b int) bool { return pairs[a].score < pairs[b].score })
	used := make([]bool, len(state.NeutDeaths))
	for _, pr := range pairs {
		if used[pr.j] || out[pr.li].owner != -2 {
			continue
		}
		used[pr.j] = true
		out[pr.li] = campKill{owner: state.NeutDeaths[pr.j].owner, t: state.NeutDeaths[pr.j].t, j: pr.j}
	}
	type key struct {
		player int
		t      float64
	}
	paid, deaths := map[key]int{}, map[key]int{}
	for _, g := range state.NeutGold {
		paid[key{g.player, g.t}] += g.gold
	}
	for _, d := range state.NeutDeaths {
		if d.owner >= 0 {
			deaths[key{d.owner, d.t}]++
		}
	}
	first := map[key]bool{}
	for li := range out {
		if out[li].owner < 0 {
			continue
		}
		k := key{out[li].owner, out[li].t}
		if n := deaths[k]; n > 0 {
			out[li].gold = paid[k] / n
			if !first[k] {
				first[k] = true
				out[li].gold += paid[k] % n
			}
		}
	}
	return out
}

// stackOutcomes fills in who cleared each stack. A stack holds the camp's creeps awake at its moment (spawned up to 3 s
// after it: the stacked wave wakes with the minute mark) and still alive then; a creep is held by the earliest stack of
// its camp, so a camp stacked twice before the clear splits its creeps (the second stack holds the wave it added) and no
// creep is counted twice. The clearer is the player whose units killed the most of them (more gold, then the earlier
// first kill, then the lower slot, breaks a tie); -1 when no player's unit killed any, or units of no player (lane creeps of a pull) killed
// more of them than he did.
func stackOutcomes(state *ParserState, events *[10][]StackEvent) {
	kills := campKills(state)
	type ref struct{ p, i int }
	byCamp := map[int][]ref{}
	for p := range events {
		for i := range events[p] {
			ev := &events[p][i]
			ev.ClearedBy = -1
			if ci := nearestCampIdx(state, ev.CampX, ev.CampY, 0.5); ci >= 0 {
				byCamp[ci] = append(byCamp[ci], ref{p, i})
			}
		}
	}
	held := make([]bool, len(state.SpawnLives))
	for ci, refs := range byCamp {
		sort.SliceStable(refs, func(a, b int) bool { return events[refs[a].p][refs[a].i].Time < events[refs[b].p][refs[b].i].Time })
		for _, r := range refs {
			ev := &events[r.p][r.i]
			type tally struct {
				n, gold int
				first   float64
			}
			by := map[int]*tally{}
			nobody := 0 // killed by no player's unit: lane creeps (a pull), neutrals, buildings
			for li, l := range state.SpawnLives {
				if l.camp != ci || held[li] || l.summoned || l.woke == 0 || l.woke > ev.Time+3 {
					continue
				}
				end := l.killed
				if end == 0 {
					end = l.died
				}
				if end != 0 && end <= ev.Time {
					continue
				}
				held[li] = true
				k := kills[li]
				if k.owner == -1 {
					nobody++
				}
				if k.owner < 0 {
					continue
				}
				tl := by[k.owner]
				if tl == nil {
					tl = &tally{first: k.t}
					by[k.owner] = tl
				}
				tl.n++
				tl.gold += k.gold
				if k.t < tl.first {
					tl.first = k.t
				}
			}
			best := -1
			for p, tl := range by {
				if best < 0 {
					best = p
					continue
				}
				b := by[best]
				if tl.n > b.n || (tl.n == b.n && (tl.gold > b.gold || (tl.gold == b.gold && (tl.first < b.first || (tl.first == b.first && p < best))))) {
					best = p
				}
			}
			if best >= 0 && by[best].n >= nobody {
				tl := by[best]
				ev.ClearedBy, ev.ClearedAt, ev.ClearedCreeps, ev.ClearedGold = best, math.Round(tl.first*10)/10, tl.n, tl.gold
			}
		}
	}
}

// dewardBounties gives each deward its bounty: Valve's announcement of that kill (same ward type, the same killer,
// within a second), else the ward-kill gold paid in that tick to a hero of the killer's team; GoldTo stays -1 when
// neither is found, and for a denied ward.
func dewardBounties(state *ParserState) {
	usedGold := make([]bool, len(state.WardGold))
	for p := 0; p < 10; p++ {
		ps := state.Players[p]
		if ps == nil {
			continue
		}
		for i := range ps.Dewards {
			ev := &ps.Dewards[i]
			if ev.Denied {
				continue // no bounty for a ward of his own team
			}
			sentry := ev.WardType == "sentry"
			best, bestDt := -1, 1.0
			for j := range state.WardChats {
				c := &state.WardChats[j]
				if c.used || c.sentry != sentry || c.killer != p {
					continue
				}
				if dt := math.Abs(c.t - ev.Time); dt <= bestDt {
					best, bestDt = j, dt
				}
			}
			if best >= 0 {
				c := &state.WardChats[best]
				c.used = true
				ev.Gold, ev.GoldTo = c.value, -1
				if c.to >= 0 && c.to < 10 {
					ev.GoldTo = c.to
				}
				continue
			}
			for j, g := range state.WardGold {
				if usedGold[j] || math.Abs(g.t-ev.Time) > sameTick || state.Players[g.player] == nil || state.Players[g.player].IsRadiant != ps.IsRadiant {
					continue
				}
				usedGold[j] = true
				ev.Gold, ev.GoldTo = g.gold, g.player
				break
			}
		}
	}
}

// detectCampBlocks builds the laning camp-block war (0:00-12:00): wards
// parked in a spawn box (≤9 cells from the spawner) block from placement to
// ward death; a hero standing in an EMPTY, un-warded box at a minute tick
// body-blocks that one spawn. Camp occupancy comes from neutral first-seen /
// deletion times per camp.
func detectCampBlocks(state *ParserState) []CampBlock {
	if len(state.CampSpawners) == 0 {
		return nil
	}
	var out []CampBlock

	type wardBlock struct {
		ci       int
		from, to float64 // to = +inf while alive
	}
	var wblocks []wardBlock
	for pi := 0; pi < 10; pi++ {
		ps := state.Players[pi]
		if ps == nil {
			continue
		}
		for _, w := range ps.Wards {
			if w.Time > 720 || (w.PositionX == 0 && w.PositionY == 0) {
				continue
			}
			ci := nearestCampIdx(state, w.PositionX, w.PositionY, 9)
			if ci < 0 {
				continue
			}
			from := w.Time
			if from < 0 {
				from = 0
			}
			to := math.Inf(1)
			if w.EndTime != 0 && w.EndTime >= w.Time {
				to = w.EndTime // inverted lifecycles (entity churn) stay open-ended
			}
			wt := "observer"
			if w.Type == 1 {
				wt = "sentry"
			}
			cb := CampBlock{
				CampX: state.CampSpawners[ci][0], CampY: state.CampSpawners[ci][1],
				Method: "ward", WardType: wt, Player: pi,
				From: math.Round(from*10) / 10,
			}
			if !math.IsInf(to, 1) && to <= 720 {
				cb.To = math.Round(to*10) / 10
			}
			wblocks = append(wblocks, wardBlock{ci: ci, from: from, to: to})
			out = append(out, cb)
		}
	}

	countBefore := func(times []float64, t float64) int {
		n := 0
		for _, x := range times {
			if x <= t {
				n++
			}
		}
		return n
	}
	for minute := 1; minute <= 12; minute++ {
		t := float64(minute * 60)
		for ci := range state.CampSpawners {
			// occupied?
			seen, deleted := 0, 0
			if ci < len(state.CampSeenTimes) {
				seen = countBefore(state.CampSeenTimes[ci], t)
				deleted = countBefore(state.CampDelTimes[ci], t)
			}
			if seen-deleted > 0 {
				continue // camp not empty — no spawn to block anyway
			}
			warded := false
			for _, wb := range wblocks {
				if wb.ci == ci && wb.from <= t && t <= wb.to {
					warded = true
					break
				}
			}
			if warded {
				continue // already counted as a ward block
			}
			sp := state.CampSpawners[ci]
			who, bestD := -1, 9.0
			for pi := 0; pi < 10; pi++ {
				if x, y, ok := posAtFresh(state.PosHistory[pi], t, 3); ok {
					if d := math.Hypot(sp[0]-x, sp[1]-y); d <= bestD {
						bestD, who = d, pi
					}
				}
			}
			if who >= 0 {
				out = append(out, CampBlock{
					CampX: sp[0], CampY: sp[1], Method: "body", Player: who,
					From: t, To: t,
				})
			}
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].From < out[b].From })
	return out
}

// v4.12.0 camp bans.
type spawnUnit struct {
	player int
	by     string // "hero" | "illusion" | "summon" | "courier"
	x, y   float64
	fx, fy float64 // v4.16.1: exact position (cellFine), for a tie on cells
	ent    int32   // v4.16.1: entity index, for a tie on the exact position too
}

// cellFine is e's exact position in cell units: CBodyComponent cells come in steps of 2 (256 world units) and m_vecX/Y
// is the offset inside, 0-256 units (measured on 9014199146: a hero crossing cells 180→178 goes vec 11→250). Without
// the offsets it is the cell itself.
func cellFine(e *manta.Entity, cx, cy uint64) [2]float64 {
	fine := [2]float64{float64(cx), float64(cy)}
	if vx, ok := e.GetFloat32("CBodyComponent.m_vecX"); ok {
		fine[0] += float64(vx) / 128
	}
	if vy, ok := e.GetFloat32("CBodyComponent.m_vecY"); ok {
		fine[1] += float64(vy) / 128
	}
	return fine
}

type spawnSnap struct {
	t        float64
	units    []spawnUnit
	neutrals []spawnUnit // the camps' own creeps alive at the mark: player = their camp
}

// unitOwner is the player whose unit e is: the hero that owns it (m_hOwnerNPC, a handle whose low 14 bits are the
// entity index), else a summon's owning player id; -1 for lane creeps, buildings and the like.
func unitOwner(state *ParserState, e *manta.Entity) int {
	if h, ok := e.GetUint32("m_hOwnerNPC"); ok && h != 16777215 {
		if pi, okP := state.HeroEntityToPlayer[int32(h&0x3FFF)]; okP {
			return pi
		}
	}
	if sm, ok := e.GetBool("m_bIsSummoned"); ok && sm {
		if pid, okP := e.GetUint32("m_nPlayerOwnerID"); okP && pid < 20 {
			return replayPlayerToIndex(pid)
		}
	}
	return -1
}

// snapUnits lists every living unit a player controls at the minute mark t: heroes, illusions (hero entities that
// replicate another hero, Monkey King's soldiers too), summons and couriers. Wards come from their lifecycle.
func snapUnits(state *ParserState, p *manta.Parser, t float64) spawnSnap {
	snap := spawnSnap{t: t}
	for _, u := range p.FilterEntity(func(x *manta.Entity) bool { return x != nil }) {
		team, ok := u.GetUint64("m_iTeamNum")
		if !ok || (team != 2 && team != 3 && team != 4) {
			continue
		}
		if ls, okL := u.GetUint64("m_lifeState"); okL && ls != 0 {
			continue
		}
		cx, ok1 := u.GetUint64("CBodyComponent.m_cellX")
		cy, ok2 := u.GetUint64("CBodyComponent.m_cellY")
		if !ok1 || !ok2 || cx == 0 || cy == 0 {
			continue
		}
		cn := u.GetClassName()
		if team == 4 {
			if li, okN := state.SpawnNeutCamp[u.GetIndex()]; okN && li >= 0 && cn == "CDOTA_BaseNPC_Creep_Neutral" {
				by := "active"
				if w, okW := u.GetBool("m_bIsWaitingToSpawn"); okW && w {
					by = "waiting"
				}
				snap.neutrals = append(snap.neutrals, spawnUnit{player: state.SpawnLives[li].camp, by: by, x: float64(cx), y: float64(cy)})
			}
			continue
		}
		owner, by := -1, "summon"
		switch {
		case strings.HasPrefix(cn, "CDOTA_Unit_Hero_"):
			pid, okP := u.GetUint32("m_iPlayerID")
			if !okP {
				continue
			}
			owner, by = replayPlayerToIndex(pid), "hero"
			if repl, okR := u.GetUint32("m_hReplicatingOtherHeroModel"); okR && repl != 16777215 {
				by = "illusion"
			}
		case strings.HasPrefix(cn, "CDOTA_NPC_Observer_Ward"):
			continue
		case strings.HasPrefix(cn, "CDOTA_BaseNPC_Creep_Lane") || strings.HasPrefix(cn, "CDOTA_BaseNPC_Creep_Siege"):
			// a lane creep pulled into a camp blocks it too — nobody's ban
			snap.neutrals = append(snap.neutrals, spawnUnit{player: -1, by: "creep", x: float64(cx), y: float64(cy)})
			continue
		case cn == "CDOTA_Unit_Courier":
			owner, by = unitOwner(state, u), "courier"
			if owner < 0 {
				if pid, okP := u.GetUint32("m_nPlayerOwnerID"); okP && pid < 20 {
					owner = replayPlayerToIndex(pid)
				}
			}
		default:
			owner = unitOwner(state, u)
		}
		if owner < 0 || owner > 9 {
			continue
		}
		fine := cellFine(u, cx, cy)
		snap.units = append(snap.units, spawnUnit{player: owner, by: by, x: float64(cx), y: float64(cy), fx: fine[0], fy: fine[1], ent: u.GetIndex()})
	}
	return snap
}

// spawnLife is one neutral creep of a camp: its species (UnitNames), first sight, death (0: alive at the end) and
// whether it still waits to spawn. The game creates a camp's next creeps ahead, parked at the spawner waiting to spawn
// (m_bIsWaitingToSpawn); at a minute mark they wake up — unless something stands in the camp's box.
type spawnLife struct {
	camp    int
	species string // "" until known: the UnitNames table can fill in after the creep appears
	nameIdx int32  // its UnitNames index, for a species resolved at the end
	seen    float64
	died    float64
	waiting bool
	// v4.13.0: when it spawned (stopped waiting, or first seen awake; 0 = never), the tick it died (m_lifeState left
	// alive; 0 = not seen dying) and its cell then — the stack outcomes join it to the combat log's death; summoned:
	// a unit a camp creep summoned (the dark troll warlord's skeletons), not one of the camp's creeps
	woke     float64
	killed   float64
	kx, ky   float64
	kf       [2]float64 // v4.21.0: its exact cell then (cellFine), for creepKillTrack
	summoned bool
}

// trackSpawnNeutral follows a neutral creep: its camp (m_hNeutralSpawner, else the nearest spawner at first sight)
// and species at first sight, the moment it stops waiting to spawn (the camp spawned), and its leaving the camp for
// good when it is dominated (it turns to a team).
func trackSpawnNeutral(state *ParserState, p *manta.Parser, e *manta.Entity) {
	idx := e.GetIndex()
	team, _ := e.GetUint64("m_iTeamNum")
	waiting, _ := e.GetBool("m_bIsWaitingToSpawn")
	li, seen := state.SpawnNeutCamp[idx]
	if !seen {
		if team != 4 {
			return
		}
		ci := -1
		if h, ok := e.GetUint32("m_hNeutralSpawner"); ok && h != 16777215 {
			if c, okC := state.SpawnerCamp[int32(h&0x3FFF)]; okC {
				ci = c
			}
		}
		if ci < 0 {
			cx, ok1 := e.GetUint64("CBodyComponent.m_cellX")
			cy, ok2 := e.GetUint64("CBodyComponent.m_cellY")
			if ok1 && ok2 {
				ci = nearestCampIdx(state, float64(cx), float64(cy), 8)
			}
		}
		if ci < 0 {
			state.SpawnNeutCamp[idx] = -1
			return
		}
		ni, _ := e.GetInt32("m_iUnitNameStringTableIndex")
		species := ""
		if name, okS := p.LookupStringByIndex("UnitNames", ni); okS {
			species = strings.TrimPrefix(name, "npc_dota_neutral_")
		}
		for len(state.SpawnWakes) < len(state.CampSpawners) {
			state.SpawnWakes = append(state.SpawnWakes, nil)
		}
		state.SpawnNeutCamp[idx] = len(state.SpawnLives)
		state.SpawnLives = append(state.SpawnLives, spawnLife{camp: ci, species: species, nameIdx: ni, seen: state.entityActual(), waiting: waiting})
		if sm, okSm := e.GetBool("m_bIsSummoned"); okSm && sm {
			state.SpawnLives[len(state.SpawnLives)-1].summoned = true
		}
		if !waiting {
			state.SpawnWakes[ci] = append(state.SpawnWakes[ci], state.entityActual())
			state.SpawnLives[len(state.SpawnLives)-1].woke = state.entityActual()
		}
		return
	}
	if li < 0 {
		return
	}
	l := &state.SpawnLives[li]
	// v4.13.0: the death tick, for the stack outcomes (died above stays the deletion-based end the camp bans use)
	if l.killed == 0 && !l.waiting {
		if ls, okL := e.GetUint64("m_lifeState"); okL && ls != 0 {
			l.killed = state.entityActual()
			if cx, ok1 := e.GetUint64("CBodyComponent.m_cellX"); ok1 {
				if cy, ok2 := e.GetUint64("CBodyComponent.m_cellY"); ok2 {
					l.kx, l.ky = float64(cx), float64(cy)
					l.kf = cellFine(e, cx, cy)
				}
			}
		}
	}
	if l.species == "" {
		// a creep waiting to spawn may get its name only when it wakes up
		if ni, okN := e.GetInt32("m_iUnitNameStringTableIndex"); okN {
			if name, okS := p.LookupStringByIndex("UnitNames", ni); okS {
				l.species, l.nameIdx = strings.TrimPrefix(name, "npc_dota_neutral_"), ni
			}
		}
	}
	if l.waiting && !waiting {
		l.waiting = false
		l.woke = state.entityActual()
		state.SpawnWakes[l.camp] = append(state.SpawnWakes[l.camp], state.entityActual())
	}
	if team == 2 || team == 3 {
		// dominated: no longer the camp's from now on
		if l.died == 0 {
			l.died = state.entityActual()
		}
		state.SpawnNeutCamp[idx] = -1
	}
}

// isRiverSpecies: the river's frog camps (tadpoles, froglets, frogs, ancient frogs) release their creeps one by one
// through the minute — not a minute-mark camp.
func isRiverSpecies(species string) bool {
	return strings.Contains(species, "frog") || strings.Contains(species, "tadpole")
}

// spawnSpeciesTier: species seen in camps of one tier only (7.41), voting beside campLeaderTier's leaders — a camp
// whose spawns brought no leader still gets its tier.
var spawnSpeciesTier = map[string]string{
	"fel_beast": "small", "kobold": "small", "kobold_tunneler": "small", "harpy_scout": "small", "forest_troll_berserker": "small",
	"giant_wolf": "medium", "ogre_mauler": "medium", "mud_golem_split": "medium",
	"dark_troll": "large", "polar_furbolg_champion": "large", "wildkin": "large",
	"ice_shaman": "ancient", "black_drake": "ancient", "small_thunder_lizard": "ancient", "prowler_acolyte": "ancient",
}

// neutralCorpseLag: a neutral's entity is deleted ~7.5 s after its combat-log death (corpse decay, measured in v4.6.0).
const neutralCorpseLag = 7.5

// detectSpawnBlocks finds the camp bans. At a minute mark a jungle camp whose next creeps wait at the spawner either
// spawns (they wake up with the mark) or not — something stood in its box. Not a ban when its own living creeps stood
// there (the camp was full); a ban when a player's unit (or ward) did — the nearest to the spawner gets it when it is
// within spawnReach and closer than any creep; Player -1 when not, or when a lane creep or another camp's creep stood
// in the box. River frog camps (creeps released one by one
// through the minute) are left out; a camp's tier is its leader species' (campLeaderTier), else the combat-log vote.
func detectSpawnBlocks(state *ParserState, tiers []string) []SpawnBlock {
	n := len(state.CampSpawners)
	if n == 0 || len(state.SpawnLives) == 0 {
		return nil
	}
	river, total := make([]int, n), make([]int, n)
	votes := make([]map[string]int, n)
	vote := func(ci int, species string, k int) {
		tier, ok := campLeaderTier[species]
		if !ok {
			tier, ok = spawnSpeciesTier[species]
		}
		if ok {
			if votes[ci] == nil {
				votes[ci] = map[string]int{}
			}
			votes[ci][tier] += k
		}
	}
	names := map[int32]string{}
	for _, l := range state.SpawnLives {
		species := l.species
		if species == "" && state.Parser != nil {
			if known, okN := names[l.nameIdx]; okN {
				species = known
			} else {
				if name, ok := state.Parser.LookupStringByIndex("UnitNames", l.nameIdx); ok {
					species = strings.TrimPrefix(name, "npc_dota_neutral_")
				}
				names[l.nameIdx] = species
			}
		}
		if species == "" {
			continue
		}
		total[l.camp]++
		if isRiverSpecies(species) {
			river[l.camp]++
		}
		vote(l.camp, species, 1)
	}
	// a replay whose creeps carry no species: the camp's kind and tier from what heroes hit there
	for ci := 0; ci < n && ci < len(state.SpawnHits); ci++ {
		if total[ci] > 0 {
			continue
		}
		for species, k := range state.SpawnHits[ci] {
			total[ci] += k
			if isRiverSpecies(species) {
				river[ci] += k
			}
			vote(ci, species, k)
		}
	}
	tierOf := func(ci int) string {
		best, bestN := "", 0
		for tier, k := range votes[ci] {
			if k > bestN || (k == bestN && tier < best) {
				best, bestN = tier, k
			}
		}
		if best == "" && ci < len(tiers) {
			best = tiers[ci]
		}
		return best
	}
	var out []SpawnBlock
	for _, snap := range state.SpawnSnaps {
		t := snap.t
		for ci, sp := range state.CampSpawners {
			if total[ci] > 0 && river[ci]*2 >= total[ci] {
				continue
			}
			pending := false
			dOwn, dOther := 99.0, 99.0
			for _, c := range snap.neutrals {
				d := math.Hypot(sp[0]-c.x, sp[1]-c.y)
				switch {
				case c.player == ci && c.by == "waiting":
					pending = true
				case c.player == ci:
					dOwn = math.Min(dOwn, d)
				case c.by != "waiting":
					dOther = math.Min(dOther, d) // a lane creep or another camp's creep
				}
			}
			if !pending {
				continue // no creeps waiting: nothing to spawn at this mark
			}
			woke := false
			if ci < len(state.SpawnWakes) {
				for _, wt := range state.SpawnWakes[ci] {
					if wt >= t-1 && wt <= t+3 {
						woke = true
						break
					}
				}
			}
			spFine := sp
			if ci < len(state.CampSpawnerFine) {
				spFine = state.CampSpawnerFine[ci]
			}
			who, by, best, bestFine, bestEnt := -1, "", 99.0, 99.0, int32(0)
			for _, u := range snap.units {
				// cells come in steps of 2, so two units often stand equally near, and snap.units come in the entity
				// map's random order: a tie goes to the unit nearer by its exact position, then to the lower entity
				// index (v4.16.1: 9014199146 flipped between runs, players 4 and 7 both 4.5 cells away). Not the lower
				// slot or the entity index alone: on the audit set each hands the cross-team ties to one team.
				d := math.Hypot(sp[0]-u.x, sp[1]-u.y)
				fine := math.Hypot(spFine[0]-u.fx, spFine[1]-u.fy)
				if d < best || (d == best && (fine < bestFine || (fine == bestFine && u.ent < bestEnt))) {
					who, by, best, bestFine, bestEnt = u.player, u.by, d, fine, u.ent
				}
			}
			for pi := 0; pi < 10; pi++ {
				ps := state.Players[pi]
				if ps == nil {
					continue
				}
				for _, w := range ps.Wards {
					if w.Time > t || (w.EndTime != 0 && w.EndTime >= w.Time && w.EndTime < t) || (w.PositionX == 0 && w.PositionY == 0) {
						continue
					}
					if d := math.Hypot(sp[0]-w.PositionX, sp[1]-w.PositionY); d < best {
						who, by, best = pi, "ward", d
					}
				}
			}
			if woke || dOwn <= spawnBox {
				continue
			}
			sb := SpawnBlock{Time: t, CampX: sp[0], CampY: sp[1], CampTier: tierOf(ci), Player: -1}
			if best <= spawnReach && dOther > spawnBox && best < dOwn && best < dOther {
				sb.Player, sb.By, sb.Dist = who, by, math.Round(best*10)/10
			}
			out = append(out, sb)
		}
	}
	return out
}

// spawnBox: the camp's own living creeps this close to its spawner (cells) hold its box — measured on 9040460429:
// within 2.8 cells the camp never spawned, from 4 cells it always did.
const spawnBox = 3.5

// spawnReach: a player's unit this close to the spawner (cells) of a camp that did not spawn — and closer than any
// creep — is the blocker. Boxes differ by camp: on 9040460429 a unit within 2.8 cells blocked 73-100 % of the marks,
// at 4-5.5 cells 4-20 %, from 6 cells never; on pubs heroes at 5.7-6.3 cells kept ancient and large camps empty. Only
// marks that did not spawn are counted, so the wider reach costs no false bans.
const spawnReach = 6.5

// applyDeadSpans stamps measured dead spans onto death events (a span that
// starts within [death-2, death+8] belongs to that death) and returns the
// summed measured dead time. Spans with no matching death event (illusion
// noise never opens one) still count toward the total — the total is the
// player's real time off the map.
func applyDeadSpans(spans []deadSpan, events []DeathEvent) float64 {
	total := 0.0
	for _, sp := range spans {
		total += sp.T1 - sp.T0
		for k := range events {
			d := &events[k]
			if d.DeadDurationSec == 0 && sp.T0 >= d.Time-2 && sp.T0 <= d.Time+8 {
				d.DeadDurationSec = math.Round((sp.T1-sp.T0)*10) / 10
				break
			}
		}
	}
	return math.Round(total*10) / 10
}

// laneOfCamp classifies a camp cell to the physical lane whose wave a pull
// there eats: bot (south jungles), top (west jungles) or mid (central).
func laneOfCamp(x, y float64) string {
	if x < 108 && y > 120 {
		return "top"
	}
	if y < 108 && x > 120 {
		return "bot"
	}
	return "mid"
}

// physicalLane maps a player's laneStats.lane label to the physical lane.
func physicalLane(lane string, isRadiant bool) string {
	switch lane {
	case "mid":
		return "mid"
	case "safe":
		if isRadiant {
			return "bot"
		}
		return "top"
	case "off":
		if isRadiant {
			return "top"
		}
		return "bot"
	}
	return ""
}

// detectStunCombos finds laning-phase control chains per enemy target: 2+
// stuns from ≥2 DIFFERENT allies where each next stun lands while control is
// still active (envelope end +0.5s grace). Seconds a stun spends under
// already-active control are burned control — stunOverlapWastedSec. A clean
// chain (next starts as the previous ends) wastes ~0. Every participant of a
// chain gets the combo counted and the full chain waste attributed.
func detectStunCombos(state *ParserState) (counts [10]int, wasted [10]float64, events [10][]StunComboEvent) {
	if len(state.StunApps) == 0 {
		return
	}
	byTarget := make(map[int][]stunApp)
	for _, a := range state.StunApps {
		byTarget[a.Target] = append(byTarget[a.Target], a)
	}
	// Sorted target order — map iteration is random and would reorder the
	// JSON events between runs on the same demo.
	targets := make([]int, 0, len(byTarget))
	for tgt := range byTarget {
		targets = append(targets, tgt)
	}
	sort.Ints(targets)
	for _, tgt := range targets {
		apps := byTarget[tgt]
		sort.Slice(apps, func(i, j int) bool { return apps[i].T < apps[j].T })
		var chain []stunApp
		var envEnd, chainWasted float64
		flush := func() {
			if len(chain) >= 2 {
				attackers := make(map[int]string, 2) // idx → short hero name
				for _, a := range chain {
					attackers[a.Attacker] = a.AttackerShort
				}
				if len(attackers) >= 2 {
					abilities := make([]string, 0, len(chain))
					for _, a := range chain {
						abilities = append(abilities, a.Ability)
					}
					for atk := range attackers {
						var partners []string
						seen := make(map[int]bool, 2)
						for _, a := range chain { // chain order keeps output deterministic
							if a.Attacker != atk && !seen[a.Attacker] {
								seen[a.Attacker] = true
								partners = append(partners, attackers[a.Attacker])
							}
						}
						counts[atk]++
						wasted[atk] += chainWasted
						events[atk] = append(events[atk], StunComboEvent{
							Time:       chain[0].T,
							TargetHero: chain[0].TargetShort,
							Abilities:  abilities,
							Partners:   partners,
						})
					}
				}
			}
			chain, envEnd, chainWasted = nil, 0, 0
		}
		for _, a := range apps {
			if len(chain) > 0 && a.T <= envEnd+0.5 {
				if ov := envEnd - a.T; ov > 0 {
					if a.T+a.Dur < envEnd {
						ov = a.Dur // fully inside the active-control envelope
					}
					chainWasted += ov
				}
			} else {
				flush()
			}
			chain = append(chain, a)
			if e := a.T + a.Dur; e > envEnd {
				envEnd = e
			}
		}
		flush()
	}
	for i := range wasted {
		wasted[i] = math.Round(wasted[i]*100) / 100
	}
	// Chronological event order regardless of target grouping.
	for i := range events {
		sort.Slice(events[i], func(a, b int) bool { return events[i][a].Time < events[i][b].Time })
	}
	return
}

// Plateau geometry (cell axes per detectLane: X east, Y north; Radiant base
// SW ~(64,64), Dire NE ~(192,192)). The base plateau edge tracks the tier-3
// towers, which stand ON it: bot/top t3s share an x+y diagonal, the mid t3
// sits on a nose ~8 cells further out — so the zone is a diagonal half-plane
// at bot/top depth plus the mid nose within |x-y| ≤ 18. Thresholds derive
// from live tower entities (map patches move buildings); fallbacks are cells
// measured on the ODB S3 corpus: goodguys t3 bot(96,80)/top(76,100) → 176,
// mid(90,94) → 184; badguys bot(176,150)/top(154,172) → 326, mid(160,156)
// → 316; ±2 cells past the tower line marks the ramp crest.
type hgZones struct {
	radEdge, radMid, direEdge, direMid float64
}

func deriveHgZones(t3 map[string][2]float64) hgZones {
	z := hgZones{radEdge: 178, radMid: 186, direEdge: 324, direMid: 314}
	sum := func(name string) (float64, bool) {
		c, ok := t3[name]
		if !ok {
			return 0, false
		}
		return c[0] + c[1], true
	}
	if b, okB := sum("dota_goodguys_tower3_bot"); okB {
		if t, okT := sum("dota_goodguys_tower3_top"); okT {
			z.radEdge = math.Max(b, t) + 2
		}
	}
	if m, ok := sum("dota_goodguys_tower3_mid"); ok {
		z.radMid = m + 2
	}
	if b, okB := sum("dota_badguys_tower3_bot"); okB {
		if t, okT := sum("dota_badguys_tower3_top"); okT {
			z.direEdge = math.Min(b, t) - 2
		}
	}
	if m, ok := sum("dota_badguys_tower3_mid"); ok {
		z.direMid = m - 2
	}
	return z
}

func (z hgZones) inBase(x, y float64, radiantBase bool) bool {
	if radiantBase {
		return x+y <= z.radEdge || (x+y <= z.radMid && math.Abs(x-y) <= 18)
	}
	return x+y >= z.direEdge || (x+y >= z.direMid && math.Abs(x-y) <= 18)
}

// posAt returns the latest position sample at or before t.
func posAt(hs []posSample, t float64) (float64, float64, bool) {
	lo := sort.Search(len(hs), func(k int) bool { return hs[k].T > t })
	if lo == 0 {
		return 0, 0, false
	}
	return hs[lo-1].X, hs[lo-1].Y, true
}

// posAtFresh is posAt with a staleness bound — history gaps (dead hero, no
// entity updates) must not smear a player over moments he wasn't seen at.
func posAtFresh(hs []posSample, t, maxAge float64) (float64, float64, bool) {
	lo := sort.Search(len(hs), func(k int) bool { return hs[k].T > t })
	if lo == 0 || t-hs[lo-1].T > maxAge {
		return 0, 0, false
	}
	return hs[lo-1].X, hs[lo-1].Y, true
}

// detectHgEntries builds enemy-base plateau episodes per player from the
// real-hero position history: consecutive in-zone samples form an interval,
// intervals ≤10s apart merge into one episode (unless the earlier one ended
// in death), a death inside an interval truncates it — the corpse position
// stays frozen in zone until the respawn jump, which would otherwise inflate
// durations. Outcome (kills, buildingDamage, died) covers [entry, exit+10].
func detectHgEntries(state *ParserState) [10][]HgEntry {
	zones := deriveHgZones(state.HgTowerCells)
	var out [10][]HgEntry
	for i := 0; i < 10; i++ {
		ps := state.Players[i]
		if ps == nil {
			continue
		}
		enemyBaseIsRadiant := !ps.IsRadiant
		type hgInterval struct {
			in, out, inX, inY float64
			died              bool
		}
		var raw []hgInterval
		inZone := false
		var tIn, inX, inY, lastT float64
		for _, s := range state.PosHistory[i] {
			z := zones.inBase(s.X, s.Y, enemyBaseIsRadiant)
			if z && !inZone {
				inZone, tIn, inX, inY = true, s.T, s.X, s.Y
			} else if !z && inZone {
				inZone = false
				raw = append(raw, hgInterval{in: tIn, out: lastT, inX: inX, inY: inY})
			}
			lastT = s.T
		}
		if inZone {
			raw = append(raw, hgInterval{in: tIn, out: lastT, inX: inX, inY: inY})
		}

		// A death inside the interval ends the episode there.
		for k := range raw {
			for _, d := range ps.DeathEvents {
				if d.Time > raw[k].in && d.Time < raw[k].out {
					raw[k].out = d.Time
					raw[k].died = true
					break
				}
			}
		}

		// Merge re-entries within 10s, never across a death.
		var merged []hgInterval
		for _, iv := range raw {
			if n := len(merged); n > 0 && !merged[n-1].died && iv.in-merged[n-1].out <= 10 {
				merged[n-1].out = iv.out
				merged[n-1].died = iv.died
			} else {
				merged = append(merged, iv)
			}
		}

		for _, iv := range merged {
			entry := HgEntry{
				Time:        iv.in,
				DurationSec: math.Round((iv.out-iv.in)*10) / 10,
				Died:        iv.died,
			}
			wEnd := iv.out + 10
			if !entry.Died {
				for _, d := range ps.DeathEvents {
					if d.Time >= iv.out && d.Time <= wEnd {
						entry.Died = true
						break
					}
				}
			}
			for _, k := range ps.KillEvents {
				if k.Time >= iv.in && k.Time <= wEnd {
					entry.Kills++
				}
			}
			for _, b := range ps.BuildingDamageTimes {
				if b.T >= iv.in && b.T <= wEnd {
					entry.BuildingDamage += b.Dmg
				}
			}
			// Allies in zone or within 30 cells of the entering hero at entry
			// (30-cell radius per the deathProximity precedent).
			for j := 0; j < 10; j++ {
				if j == i || state.Players[j] == nil || state.Players[j].IsRadiant != ps.IsRadiant {
					continue
				}
				if ax, ay, ok := posAt(state.PosHistory[j], iv.in); ok {
					if math.Hypot(ax-iv.inX, ay-iv.inY) <= 30 || zones.inBase(ax, ay, enemyBaseIsRadiant) {
						entry.AlliesNearby = append(entry.AlliesNearby, j)
					}
				}
			}
			out[i] = append(out[i], entry)
		}
	}
	return out
}

// stunsOut is Valve's stun total when the replay carries it, the combat-log sum otherwise (older replays).
func stunsOut(ps *PlayerState) float64 {
	if ps.HasValveStuns {
		return math.Round(ps.ValveStuns*100) / 100
	}
	return ps.StunDurationDealt
}

// valveOr is Valve's own counter when the replay carries it, the combat-log reconstruction otherwise.
func valveOr(has bool, valve, combat int) int {
	if has {
		return valve
	}
	return combat
}
