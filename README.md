# dota-replay-parser

Standalone Go binary that parses Dota 2 `.dem` replays into a single JSON
document — match metadata, per-player stats, item purchases, ward placements,
roshan/buyback events, teamfight aggregates, position samples.

Built on [`dotabuff/manta`](https://github.com/dotabuff/manta) v1.4.7, used
through a patched copy in `third_party/manta` (see its `PATCHES.md`).

Used by:
- [`gamerjournal-replay-uploader`](https://github.com/Resolut1onEDL/gamerjournal-replay-uploader) — Electron client that watches the local Dota 2 replay folder and uploads parsed JSON to GamerJournal.
- [`resoai-dota-coach`](https://github.com/Resolut1onEDL/resoai-dota-coach) — backfill / batch parsing for the coach knowledge base.

## Usage

```sh
parser path/to/match.dem > match.json
# Optional final scoreboard (OpenDota match JSON), supplied by the caller.
parser path/to/match.dem --scoreboard < match.opendota.json > match.json
```

Stdout is the JSON output. Stderr carries progress logs. Exit code 0 = success.

## Output schema (top level)

```
{
  "id":              <int64>     // match_id
  "gameMode":        <int>
  "lobbyType":       <int>
  "didRadiantWin":   <bool>
  "durationSeconds": <int>
  "startDateTime":   <unix sec>  // first packet of demo (pick/strategy phase)
  "hornDateTime":    <unix sec>  // game-clock 0 (creeps spawn)
  "pauses":          [ { gameTime, wallStart, durationSec, pausedBy } ]
  "players":         [ {...} x10 ]
  "teamfights":      [...]
  "roshanKills":     [...]
  ...
  "positionTrack":   [ { t, p } ]            // 4.13.0: 1 Hz hero positions, see below
  "creepKillTrack":  { camps, rows }         // 4.21.0: every creep a player killed, see below
  "damageSeconds":   [ { t, a, v, k, d } ]   // 4.9.0 wide export, see below
  "controlEvents":   [ { t, p, a, m, ab, stun, slow, on } ]
  "objectiveDamageSeconds": [ { t, a, o, d } ]  // players' damage to buildings, Roshan, Tormentors
  "buildings":       [ { name, x, y, maxHp } ]  // 4.20.0, see below
  "buildingHealth":  [ { t, b, hp } ]
  "healSeconds":     [ { t, src, dst, by, amount, ill } ]
  "illusionDamageSeconds": [ { t, a, v, d, src } ]
  "illusionKills":   [ { t, a, unit, deny, src } ]
  "glyphEvents":     [ { t, team } ]
  "parserVersion":   "<semver>"
}
```

### Wide export (4.9.0, `wide.go`)

Raw timelines next to the aggregated counters, so a new metric over another
window or another pair of heroes is a recompute on the stored JSON instead of
a reparse of a `.dem` Valve deletes after ~14 days. Additive; no existing
field changes meaning.

- `damageSeconds` — damage to a real hero per game second: `a` attacker slot
  (since 4.10.0 its owner's: the player's illusions, summons and dominated
  creeps count as the player) or −1 lane creep / −2 neutral / −3 building /
  −4 other, `v` victim slot, `k` damage type (1 physical, 2 magical, 4 pure),
  `d` sum, `u: 1` (4.10.1) when the hits landed on the victim's Spirit Bear.
  Hits on illusions and Sunder's HP swap are left out. Not named `combatSeconds`: the web
  fight detector reserves that name for a hero→hero-only stream.
- `controlEvents` — modifiers the combat log gives a stun or a slow duration,
  applied to (`on`) and removed from (`!on`) a real hero.
- `objectiveDamageSeconds` — a player's damage to one objective per game
  second: `a` slot (illusions and summons count as the owner, as in
  `towerDamage`), `o` an enemy building's unit name without `npc_dota_`
  (`badguys_tower1_mid`, `goodguys_range_rax_bot`, … — damage to the own side's
  buildings is left out, like `towerDamage`), `roshan` or `tormentor`, `d` sum.
  Summed per slot over buildings it equals the combat-log `towerDamage` (Valve's
  `m_flTowerDamage` may differ). For «who pushed a free lane» and «who hit
  Roshan», not only who landed the last hit.
- `players[].stats.vitals` — `{hp, hpMax, mana, manaMax}`, one value per game
  second from the horn (index = second).
- `players[].stats.itemGains` — `[{t, item, n}]`: an item arriving on the hero
  (a new item entity in the inventory, backpack or neutral slot, or more
  charges on one held). Healing Lotuses (`item_famango`) arrive only this way.

Size: ~3 MB JSON (~200 KB gzipped) for a 36-minute pub, about 4× 4.7.4.

Cast flags: `abilityCastEvents[].isStolen` comes from the ability entity's
`m_bStolen` (4.9.0) — Valve leaves the combat log's flag empty, so before
4.9.0 it was always false. `isUltimate` is still always false: no entity field
marks an ultimate, and the hero table it needs changes every patch — consumers
take it from Valve's hero datafeed (ResoAI-web `src/lib/ultimates-static.json`).

4.9.0 also carries what was developed in the web repo's vendored copy as
"4.8.0–4.8.1": every pregame stamp (purchases, wards, smokes, casts, damage)
is parked on an epoch and moved onto the game clock when
`m_flGameStartTime` arrives (it subsumes the skill-build-only 4.7.2 fix), and
hero positions are sampled before the horn too (smoke routes).

### 4.10.0 — counted as Valve counts (the audit, `cmd/audit`)

Fields compared with Valve's numbers and OpenDota's parse of 99 fresh matches;
what changed meaning (the report: `audit/reports/2026-10-07-after.md`):

- `heroDamage`, `towerDamage` — Valve's own counters (`m_flHeroDamage`,
  `m_flTowerDamage`); `heroDamageReport`, `damageSeconds`, creep kills, Roshan
  and building kills and healing credit a summon's, dominated creep's or
  illusion's part to its owner; damage to illusions is no hero damage.
- `stunDurationDealt` — Valve's `m_fStuns`. `networth`, final items frozen at
  the game's end; final items, max health and positions ignore illusions.
- `killEvents`/`deathEvents` — no illusion deaths; a kill is the unit owner's;
  an Aegis or Reincarnation death has `reincarnated: true` (no kill, no death on
  the scoreboard); the killer is not in his own `assistEvents`.
- `stats.goldPerMinute` — gold earned so far (`m_iTotalEarnedGold`, OpenDota's
  `gold_t`); per-minute samples are the values at mm:00.
- `stats.itemPurchases` — starting items (the inventory when the hero is first
  seen, as OpenDota does — the strategy phase is not in the combat log); no
  `item_ward_dispenser` combine entries.
- `stats.skillBuild` — one entry per spent skill point plus talents (7.41
  talents cost no point), as Valve's ability_upgrades; ability names as the
  combat log writes them (`luna_lucent_beam`, was `luna_lucentbeam`).
- `stats.runes` — the game's own pickup announcements (wisdom runes included;
  a bottled rune at its use).
- `stats.totalDeadTimeSec` — from the dying state, up to the game's end.
- `pauses` and every entity-side time — Valve's pause counters; the entity
  clock no longer runs ahead of the combat log in paused games.

### 4.10.1 — Meepo and the Spirit Bear (the weekly audit, 2026-10-09)

- `killEvents`/`deathEvents`/`assistEvents` — when one Meepo dies the others
  die at the same tick, each logged with Meepo as the attacker. A player now
  dies once per tick (the death kept is the first not credited to himself, with
  the gold it lost); a death credited to the dying player is no kill and has no
  assists (9032885465: Meepo's 25 death and 16 kill events → 10 and 1, as the
  scoreboard). Lane kill/death/assist counts follow.
- `damageSeconds` — a hit on Lone Druid's Spirit Bear is a hit on its owner,
  as Valve's hero damage counts it (its death is still no kill), marked `u: 1`
  so damage to the hero itself can leave it out. `heroDamageReport` stays the
  heroes' (OpenDota's damage_targets lists the bear apart); `heroDamage` is
  Valve's counter, its combat-log fallback now counts the bear too.

### 4.10.2 — assists as Valve's scoreboard counts them

- `assistEvents` — one per rise of Valve's assist counter (`m_iAssists`), so
  their number is the scoreboard's `assists` (the audit: 52.4% → 100% of 990
  players). The combat log's assist list holds only the heroes that damaged the
  victim; the scoreboard also credits a disable without damage (Hex, Orchid,
  X Marks the Spot) and more (8664300772: Shadow Shaman 23 → 29). An event's
  `target` is the enemy who died at that tick; `-1` when no single enemy death
  fits (0.46% of events: two enemies died and neither lists the player, or only
  an ally died that tick).
- `deathEvents[].assist` — the players Valve credited for that death (an
  Aegis death lists none). `laneStats.assistsPreTen` follows the events.

### 4.11.0 — Tormentor kills

- `tormentorKills` (match) — every Tormentor killed, `[{time, team, killer}]`, from
  Valve's own announcement (CHAT_MESSAGE_MINIBOSS_KILL), as the aegis pickups: the
  killing team (its value: 2 radiant, 3 dire) and the hero behind the last hit
  (`killer`, `-1` when none; no omitempty — slot 0 is real). Absent when no
  Tormentor died. Until now the parse had no trace of a Tormentor at all: the
  coaching students' objectives tab took it from OpenDota, which parses few pubs.
  Checked on the audit set (99 matches of 2026-10-07): all 49 Tormentor kills
  OpenDota lists, each within 3 s, with the same team and the same killer; no
  audit field matches worse than the baseline.

### 4.12.0 — camp bans

- `spawnBlocks` (match) — every jungle camp that did not spawn at a minute mark
  with a player's unit in its box, the whole game: `[{time, campX, campY,
  campTier, player, by, dist}]`. Read from the camps themselves: the game creates
  a camp's next creeps ahead, parked at the spawner waiting to spawn
  (`m_bIsWaitingToSpawn`), and wakes them at the mark unless something stands in
  the box. A mark that did not wake them, with none of the camp's own creeps in
  the box (3.5 cells), is a ban; it goes to the player whose unit stood nearest
  the spawner — his hero, an illusion (Monkey King's soldiers too), a summon
  (Nature's Prophet's treants, a dominated creep), a courier or a ward — within
  6.5 cells and closer than any creep; `player: -1` when nobody's unit explains
  it or a lane creep / another camp's creep stood in the box. River frog camps
  (released one by one through the minute) are left out. `campTier` comes from
  the camp's species (the `UnitNames` table; replays before ~2026-10-10 lack it,
  then from the species heroes hit there). `campBlocks` (the laning block war,
  first 12 minutes) is unchanged.
  Checked on 9040460429 (BLAST SLAM VIII, Watson's Nature's Prophet: 19 of the
  enemy's ancient and medium camps banned with treants between 13 and 27 min)
  and on four replays' 5,690 camp-marks: with the camp's own creep in the box it
  woke 0.2 % of the time, with nobody within 6.5 cells 98.2 %, with a player's
  unit within 2.8 cells 29.5 % — a ban counts only a mark that did not wake.
  Audit set (99 matches of 2026-10-07): every other field byte-identical to
  4.11.0 in all 99, no audit field worse than the baseline; 23 bans a game
  (median), 21 % of them `player: -1` (a mark that did not wake with no
  player's unit within reach), camp tier unknown for 0.3 %. Parse time +~14 %.

### 4.21.1 — final hero healing

The CLI accepts an optional scoreboard on stdin with `--scoreboard`. A
`/parse-valve` client can pass the same object in `scoreboard`. Only
`match_id` and the players' `hero_id`, `player_slot` and `hero_healing`
are needed. The parser makes no network requests. It matches the replay ID,
hero and side, and sets `heroHealingSource: "scoreboard"` for each verified
total, including zero. Without a verified total, `heroHealing` stays the
combat-log sum and the source field is absent, as in older versions.

In 9124017036 Juggernaut cast Healing Ward 24 times. The demo records aura
modifiers but no ward heals, and his team-data healing counter is zero.
The final scoreboard reports 27,717. Only the total changes. `healSeconds`
still contains just the individual events the replay actually recorded.

### 4.21.0 — creep kill track

For the farm route on the site — a player's own farming loop next to the best
one (ResoAI-web `specs/2026-12-11-own-farm-loop.md`). Additive (`creepkills.go`);
no old field changes. Games parsed before 4.21.0 have no `creepKillTrack`.

- `creepKillTrack` `{camps, rows}`: every enemy lane creep and neutral a
  player's unit killed. `camps` `[[x, y], …]` — the neutral camps' spawners
  in cells, the order `rows` index. `rows` `[[t, slot, kind, camp, x, y, gold,
  unit], …]` in time order:
  - `t` — the combat-log second of the kill (the same axis as `positionTrack`),
    to 0.1;
  - `slot` — the player, as `creepKills` credits him (illusions, summons and
    dominated units count as their owner);
  - `kind` — 0 an enemy lane creep (siege included), 1 a neutral;
  - `camp` — the neutral's camp by the spawner it came from; −1 for a lane
    creep, or a neutral of no known camp;
  - `x, y` — the creep's own cell where it died, to 0.1 (the combat log carries
    no place: it is the creep entity's last cell); `−1, −1` when its death was
    not seen on the entity;
  - `gold` — the bounty that kill paid (gold reasons 13 lane, 14 neutral), or
    for a creep Hand of Midas killed the Midas gold (reason 23). Several kills of
    one kind in one tick share that tick's gold evenly, the remainder to the
    first. Other bonuses (reasons 19, 22) are not counted;
  - `unit` — 0 the hero himself (his attack or his spell, wherever it lands —
    Powershot, a thrown Celestial Hammer), 1 his illusion, summon or dominated
    unit.
- Not rows: denies, and a neutral a player controlled when it died (the host of
  Lifestealer's Infest, a dominated creep).
- Limits: Meepo's clones and Arc Warden's Tempest Double are heroes in the
  combat log — their kills are `unit: 0` though far from the hero's
  `positionTrack` cell. Copies an enemy Dark Seer's Wall of Replica made of a
  hero are credited to that hero, as in `creepKills`, with gold 0 (the game pays
  nobody). A mud golem's shard gets the camp nearest to where it was first seen
  (within 8 cells), as stack outcomes do.
- Checked on five games — 9129824827 (the founder's Anti-Mage), 9116321057
  (a pro game), 9096960307 (Storm Spirit mid), 9097289551 (Mars offlane),
  9106614556 (Meepo) — against an independent dump of the replay's combat log
  and creep entities: all 10,740 rows find the same creep's death (the same
  player, within 0.034 s, the creep's cell within 0.071), and no kill is missing
  but one Infest host. Gold equals the dump's in every (player, tick) group but
  3, the flagbearer's bonus to an ally paid in the next tick. Per player and
  phase (0–10, 10–25, 25+ min) the lane rows are `creepKills`' lane creeps less
  the denies, the jungle rows its jungle creeps (one less where Lifestealer
  infested a neutral). The founder's Anti-Mage: 470 rows, 38 of them his Manta
  illusions' (`unit: 1`); every row of his more than 12 cells from his own
  `positionTrack` cell is `unit: 1`. Output +3.5–5.6 % (gzip +5.2–7.4 %,
  16–29 KB a game); parse time unchanged.
- `TestCreepKillTrack` builds the joins on a synthetic state;
  `TestCreepKillTrackReplay` (`CKT_REPLAY`) passes on the five games above.
- Audit set (99 matches of 2026-10-07): no field worse than the baseline; every
  match byte-identical to 4.20.1 outside `creepKillTrack` and `parserVersion`.
  448–6,653 rows a game (median 1,439); output +4.7 % in all, gzip +3.6–9.5 %
  a game (median +6.1 %, 16.9 KB; the longest game 71 KB).

### 4.20.1 — Bex & Bogg (hero 150)

Valve added Bex & Bogg (`npc_dota_hero_bex`, id 150) on 2026-12-10. The parser
knew neither its id nor its combat-log name: the player came out as `Hero_150`,
and every combat-log line of the hero was dropped — no kills, deaths, casts or
damage for it, and its kills left `killer: -1` in teamfights. Both hero tables
(`heroNames`, `heroNpcNameToID`) now carry it; no other change.
Checked on match 9132218631 (Bex mid against Puck): Bex's `killEvents` 0 → 9 and
`deathEvents` 0 → 10, as on the scoreboard; casts 0 → 127, purchases 7 → 29;
teamfight kills with no killer 4 → 0; Puck's `laneDamageTakenPre5` 76 → 2596.
Audit set (99 matches of 2026-10-07): no field worse than the baseline; 10 of
them parsed by 4.20.0 and 4.20.1 give the same output apart from
`parserVersion`. Re-parse the games with Bex played since 2026-12-10.

### 4.20.0 — buildings' HP, waves to the end, healing, illusions, neutral items, glyphs

For the «Объекты» research of roles 2–5 and the founder's fight and item
questions (ResoAI-web `specs/2026-12-01-parser-objectives.md`). All new fields
are additive (`objectives.go`); the only old field that changes is
`laneWaveTrack`, which now runs to the end.

- `buildings` `[{name, x, y, maxHp}]`: every tower, barracks and ancient once;
  `name` is `buildingKills`' unit name without `npc_dota_` (a side's two tier-4
  towers share `goodguys_tower4`, the cell tells them apart). 7.41 replays carry
  no unit-name index on buildings: the name comes from the entity name
  (`good_rax_melee_mid` → `goodguys_melee_rax_mid`).
- `buildingHealth` `[{t, b, hp}]`: a building's HP at the end of game second
  `t`, written only when it changed, at most one row per building and second;
  `b` indexes `buildings`. Before its first row a building stands at `maxHp`; a
  destroyed one ends on 0, within a second of its `buildingKills` entry.
- `laneWaveTrack`: one row a second to 12:00 as before, **then one row every
  2 s** (722, 724, …): after 12:00 odd seconds have no row. Same 18 numbers.
- `healSeconds` `[{t, src, dst, by, amount, ill?}]`: HP a healer restored to a
  hero with a named ability or item within a second; `ill: 1` = on the hero's
  illusions. The sum over allied `dst ≠ src` is the combat-log fallback for `heroHealing`. Heals the
  log names nothing for (`dota_unknown`, all self-heals, 62–86 % of the healing
  logged on heroes) are left out, so a hero's full self-healing is not here.
- `illusionDamageSeconds` `[{t, a, v, d, src?}]` and `illusionKills`
  `[{t, a, unit, deny?, src?}]`: illusions' hero damage and creep last hits apart
  from their hero. `src` is the item or ability of the modifier made in the same
  tick and for as long as the copy's `modifier_illusion` (`item_manta`,
  `dark_seer_wall_of_replica`, `grimstroke_dark_portrait`), `rune` for an
  illusion rune's copy; empty when the replay names none (Phantom Lancer's own
  copies) or copies of several sources were alive. 7.42 reuses an illusion
  entity (a rune's copy, later a Manta copy): each `modifier_illusion` starts a
  new life. `illusionKills` carries no gold — the combat log does not tie a gold
  entry to the creep.
- `players[].stats.neutralTimeline` `[{t, item, enh}]`: the neutral item (slot
  16) and its enhancement (slot 17, e.g. `item_enhancement_greedy`) on every
  change; the last row's item is `neutralName`.
- `glyphEvents` `[{t, team}]`: glyph presses (Valve's announcement).
- Not shipped: when a hero is visible to the enemy. `m_iTaggedAsVisibleByTeam`
  is not networked in 7.42 replays (absent from the hero serializer).
- Re-parse: `fly.toml` runs it on 4 machines (half 4.19.0's write rate) with a
  720-minute runtime, so the vault finishes in one pass.
- Audit set (99 matches): no field worse than the baseline; every match
  byte-identical to 4.19.0 outside the new fields, and 4.19.0's
  `laneWaveTrack` is the first 721 rows of 4.20.0's. Output +5.6–10.6 % (gzip
  +6–10 %) on five games; parse time +2 %. `TestObjectivesReplay`
  (`OBJ_REPLAY`) passes on 9107641265, 9107983470, 9109105100, 9023339084 and
  9016945136.

### 4.19.0 — cooldown timeline

- `players[].stats.cooldowns` `[{t, name, end}]`: every time an ability or item
  cooldown starts (`t`, game seconds), its name and when it ends (`end`). Lets
  a metric tell what a player had ready going into a fight (ResoAI-web
  «Драки»). Checked on 9013821098: 1,165 of 1,200 casts (97 %) have a cooldown
  start within 1 s (`TestCooldownsReplay`, `CD_REPLAY`).

### 4.18.0 — players' damage to objectives per second

- `objectiveDamageSeconds` `[{t, a, o, d}]`: each player's damage to each enemy
  building, Roshan and Tormentor per game second (illusions and summons count
  as the owner; the own side's buildings are left out, as in `towerDamage`).
  Lets a metric tell who pushed a free lane or hit Roshan, not only who landed
  the last hit (ResoAI-web `docs/role-index-2026-11/objectives/`).
- Audit set (99 matches): every other field byte-identical to 4.17.0 (6
  matches parsed by both builds), no audit field worse than the baseline; the
  sum over buildings equals `towerDamage` for 99.8 % of 489 players with 500+;
  the building's last hitter hit it in the 6 s before in 98.1 % of 1,019 kills;
  Roshan's last hitter has Roshan damage in 96 of 96. ~450 rows a game.

### 4.16.1 — a camp ban names the same player every run

- `spawnBlocks[].player` / `by`: positions come in cells that step by 2, so two
  units often stand equally near the spawner, and the tie went to the one the
  entity map listed first — a random order: one replay parsed twice could name
  different blockers (9014199146: at 1:00 Shadow Demon or Dazzle, both 4.5
  cells; at 41:00 Grimstroke or a Naga Siren illusion, 2.8). A tie on cells now
  goes to the unit nearer by its exact position (the cell plus
  `CBodyComponent.m_vecX/Y`, the offset inside it), then to the lower entity
  index; `dist` stays in cells. Not the lower slot or the entity index: on the
  audit set the slot gives the Radiant every cross-team tie, the entity index
  gives the Dire 17 of 18; the exact position splits them 9 / 12.
- Audit set (99 matches): 22 of 2,636 bans in 18 matches name another unit
  than that 4.16.0 run (14 a hero → another hero, 4 a hero → an illusion or a
  summon, 4 the other way), same time, camp and distance; every other field
  byte-identical, no audit field worse than the baseline. 9014199146 parsed
  8 times: 8 identical outputs.

### 4.16.0 — the teleport timeline

- `players[].stats.tpTimeline` — `[{t, charges, cdEnd, travel}]`, a row each time
  the hero's teleport changes: the Town Portal Scroll charges in the TP slot, the
  game second its cooldown ends (omitted when none runs), Boots of Travel in the
  main slots (`travel: 1|2`, omitted without). The first row is at the horn; the
  last state lasts to the game's end. Times on the combat-log axis, like
  `deathEvents`. Read off the real hero's scroll entity (`m_iCurrentCharges`;
  `m_fCooldown` is the time left, not the end), so every cooldown reduction is
  the engine's own. Boots of Travel keep the scroll in the slot and never spend
  it — their teleport is the scroll's, on a 40 s cooldown. After the last scroll
  is spent `cdEnd` keeps the end read at that use. Seconds with no teleport
  ready that the cooldown does not excuse: alive, `charges == 0`, `t ≥ cdEnd`.
- Checked on four audit replays (9014199146, 9015251447, 9013916315,
  9032887997): cooldown starts = the TP casts in `itemCastEvents` for 40 of 40
  players, = `tpCount` for 39 (a Boots of Travel 2 holder's `tpCount` is 2
  higher: two `modifier_teleporting` with no cast; Arc Warden's `tpCount` also
  holds his Tempest Double's teleports, the timeline is the hero's own —
  9028084780: 22 and 11; Meepo's clones change nothing — 9032885465: 9 = 9);
  324 teleports — 80 s ×256,
  60 s ×4, 40 s with Boots of Travel ×62, 30 s ×2. Of 295 scrolls arriving,
  105 are purchases and 185 come free at a death: the game gives one at almost
  every death (none with Boots of Travel or on an Aegis), and the combat log
  has no purchase for it — OpenDota's `purchase_log` lists the same 105. That
  is why `itemPurchases` + the starting scroll fall short of `tpCount`.
- Every other field byte-identical to 4.15.4 on those four (one
  `spawnBlocks[].player` tie flips between runs of 4.15.4 itself); output +0.4–0.6 %.

### 4.15.4 — a refused re-parse machine no longer stalls the run (no change to the parse)

- The parse output is byte-identical to 4.15.0. 4.15.3 asked for 16 workers and
  the Machines API refused the 15th: the org's machine limit (20, six of them
  always taken). Its shards had no machine, so the run could not finish or
  dispatch the page refresh. Now each worker marks its shard taken
  (`_vault/runs/<ver>/claims-<attempt>/shard-<k>`); a worker done with its own
  shard takes the replays of shards nobody took, one item claim each, so the
  started workers split them. The planner reports refused machines
  (`unstarted`, `refused`) instead of failing the call. `REPARSE_MACHINES=12`.

### 4.15.3 — the vault re-parses itself after a release (no change to the parse)

- The parse output is byte-identical to 4.15.0. `fly.toml`: `REPARSE_AUTO=1`,
  so `scripts/release-sync.sh` starts the re-parse of the whole vault after the
  deploy, and `REPARSE_MACHINES=16` (the 4.15.2 trial: 1885 games in 53 min on
  8 workers, 0 failed, 0 Valve requests). This release is the first re-parse
  with no manual command.

### 4.15.2 — re-parse machines start in their role (no change to the parse)

- The parse output is byte-identical to 4.15.0. The temporary re-parse machines
  and the daily maintenance machine get their role in the start command
  (`/app/server --role=worker|maintain`, Machines API `init.cmd`), with
  `REPLAY_ROLE` in their env as a second source: Fly does not pass a machine's
  config env names that start with `VAULT_`, so the 4.15.1 machines never got
  `VAULT_ROLE` and started as idle web servers. The daily machine is updated in
  place when its start command differs.

### 4.15.1 — the replay vault (no change to the parse)

- The parse output is byte-identical to 4.15.0; only the parse service changed.
  `cmd/server` keeps every replay it fetches from Valve in a Tigris bucket (Fly
  Storage) under `replays/<match_id>.dem` — the exact bytes Valve served — with
  its kind (student, pro, ladder, coach, audit, camp), patch and accounts, and
  reads a stored replay instead of asking Valve again. Without the bucket's env
  (`BUCKET_NAME`, `AWS_*`) the server behaves as before.
- `/parse-valve` takes optional hints in `X-Vault-Kind`, `X-Vault-Patch`,
  `X-Vault-Account`, `X-Vault-Source` (or the same fields in the body); no kind
  means a coach analysis. The parser child now runs with a scrubbed environment.
- `POST /vault/backfill` stores a batch of replays from Valve without parsing,
  `POST /vault/reparse` re-parses the whole vault with the running version on
  temporary Fly machines (`./server --role=worker`, no Valve client) and delivers
  each parse to the web app, then dispatches one page refresh;
  `GET /vault/status` counts what is stored. A daily scheduled machine
  (`./server --role=maintain`) resumes an unfinished run and prunes replays older
  than the previous patch (dry run unless `RETENTION_APPLY=1`).
- `cmd/vaultctl` (local): `upload --manifest`, `status`, `purge-student`, `probe`.
- Design: `specs/replay-vault/design-v3.md` in the ResoAI-web repo.

### 4.15.0 — lane waves, towers, level-up seconds

- `laneWaveTrack` — every game second from the horn to 12:00: for top, mid and
  bot (the lane a creep spawned for) each side's front creep cell (radiant: the
  largest x+y, dire: the smallest) and its live creeps, 18 numbers a row, -1,-1
  for a side with no creep. Where the two fronts touch, the waves meet: in
  9048497893 the top lane met in front of the Dire T1 at 0:30–1:10 and at the
  Radiant T1 from 2:00 to 3:20 (the coach on the call: "lost the lane on the
  second minute"). Waves touch (≤ 8 cells) ~70 % of each lane's first 10 minutes.
- `towers` — every tower's cell by entity name (`dota_goodguys_tower1_bot`;
  `buildingKills` names the same tower `npc_dota_goodguys_tower1_bot`).
- `players[].stats.levelTimes` — the second each level from 2 was reached
  (m_iLevel), ~1 s before the skill point in `skillBuild`.
- Every other field byte-identical to 4.14.0 on 9048497893; parse time the
  same, output +3.5 %.

### 4.14.0 — lanes: a mid with a ganking partner, a roamer's starting lane

- A lane partner no longer moves a player whose own minutes 2–6 stood his lane
  (≥ 2/3 of the samples): match 9038946200, a Spirit Breaker who kept ganking
  mid was 38 % of minutes 1–10 next to Storm Spirit and made the mid Storm an
  off-laner.
- A mean "mid" those minutes don't confirm is no longer mid: the side lane they
  stood wins (match 9013821098, Zeus 86 % in the safe lane, then rotations),
  and with no lane stood the player gets the lane he started in (the first
  fifth of his samples, ≈ minutes 1–3) and `laneStats.roamed: true` (omitted
  when false) — the Techies of 9038946200 stood the off lane alone for two
  minutes, then roamed the map.
- Audit set (99 matches of 2026-10-07): `player.lane_role` vs OpenDota 928 →
  947 of 980; 22 players right where they were wrong, 3 the other way — all
  three stood a side lane for 4–5 minutes and roamed, OpenDota's mean says
  mid. Every other field byte-identical to 4.13.0. `roamed` on 7 players of
  990; positions 1–5 changed for 10 (Juggernaut 317 last hits 3 → 1, Medusa
  3 → 1, Monkey King 3 → 2 …).

### 4.13.0 — support exports: 1 Hz positions, stack outcomes, deward bounties

- `positionTrack` (match) — the ten heroes' positions once per game second, the
  whole game: `[{t, p}]`, `t` the game second (0 = horn, the combat-log axis of
  every event time), each second from 0 to `durationSeconds`; `p` =
  `[x0,y0,x1,y1,…,x9,y9]` in the cells of `positionSamples` (the real hero's
  `CBodyComponent.m_cellX/Y`, integers), `-1,-1` while the hero is dead (from the
  dying state on, as `totalDeadTimeSec`) or not seen yet. A row is the heroes as
  they stood at the first tick of its second. `positionSamples` (one row a
  minute) are unchanged; they are read up to a second later, keep a dead hero's
  last cell, and run on past the end.
- `players[].stats.stackEvents[]` — who cleared each stack: `clearedBy` (slot;
  no omitempty), `clearedAt` (his first kill of its creeps), `clearedCreeps`,
  `clearedGold` (the last three absent when `clearedBy` is `-1`). A stack's
  creeps are its camp's creeps (the camp from `m_hNeutralSpawner`, tracked since
  4.12.0) awake at the stack and alive then; a creep belongs to the earliest stack
  of its camp, so a camp stacked at 5:00 and 8:00 and cleared at 9:53 gives the
  5:00 stack the camp and its first stacked wave and the 8:00 stack the wave it
  added — no creep counts twice. Each creep's death (its `m_lifeState`, 1–3 ticks
  after the combat log) is joined to the combat log's neutral death, the killer's
  hero nearest the creep when two camps lose creeps in one tick; the killer is
  the owner of the unit that landed it (illusions, treants, skeletons count as
  their owner, as creep kills have since 4.10.0) and the gold is the neutral-kill
  gold Valve paid him in that tick (GOLD, reason 14), shared by the neutrals he
  killed in it. A creep a camp creep summoned (the dark troll warlord's
  skeletons) is not the camp's. The clearer killed the most of them (gold, the
  earlier first kill, the lower slot break a tie); `-1` when no player's unit
  killed any, or lane creeps of a pull killed more of them than he did.
  `clearedAt − time` can be long: a stacked camp nobody farms keeps its creeps.
- `stackEvents[]` camp (fix) — a stack goes to the nearest camp within reach
  (25 cells, as before) that shows a stack at that mark: a wave spawned with the
  minute while creeps it spawned earlier were alive, out of the box; one stack
  per camp and mark. Before, a counter rising by two at once — two camps side by
  side stacked in one pull, a medium and the ancients — put both stacks on the
  nearest camp, and some stacks landed on a nearer camp that did not spawn then.
- `players[].stats.dewardEvents` — `[{time, wardType, gold, goldTo, denied}]`,
  one per `visionStats.wardsDewarded` (the same combat-log ward deaths, so the
  counts are equal). `gold`: the bounty in Valve's announcement of that kill
  (`CHAT_MESSAGE_OBSERVER_WARD_KILLED` / `_SENTRY_WARD_KILLED`: playerid_1 the
  killer, playerid_2 the hero paid, value the gold; without one, the ward-kill
  GOLD, reason 20, of that tick). This patch pays for observers only (100 gold
  plus ~4 a minute of the game); a sentry is 0. `goldTo`: the slot paid — a
  quarter of the time not the killer: Valve seems to pay whoever revealed the
  ward (on the audit set the payee had a live sentry within 10 cells of the
  killer in 84 % of paid kills; dust and gems are not tracked), so a support's
  sentries earn him bounties for wards his team kills — sum the team's events
  whose `goldTo` is him. `-1` when nobody was paid (Valve named no one, or no
  announcement). `denied: true` — a ward of his own team (the combat log's
  attacker and target teams match): `wardsDewarded` counts these too; no bounty.
- Checked on sieg klas (1550818411, a position-4 Immortal), four games:
  Lion (won, 29:54), Rubick (lost, 45:27), Tusk (lost, 32:17), Skywrath Mage
  (won, 46:27). The track agrees with `positionSamples` at mm:00 to the cell in
  1,207 of 1,306 pairs, the rest a cell or two (a blink or a teleport inside the
  second); a hero is `-1` three seconds after every death but four, all
  buybacks. His 21 stacks: 17 cleared by his cores (2,879 gold; Lion's 6 of 6 by
  Sven, 0:09–4:53 after the stack), 2 by himself, 2 by the enemy offlaner
  (Timbersaw farmed two of Skywrath Mage's stacks at 18:12); a Rubick stack of
  the ancients at 10:00 sat until 24:09. Before the camp fix 9 of the 21 sat on
  another camp: 6 in the 6 double pulls (medium + ancients) counted on one camp,
  3 on a camp that did not spawn then.
  His 33 dewards: 20 sentries (0 gold), 13 observers (2,354 gold, 726 of it paid
  to a teammate); teammates' kills on his sentries paid him 481 more.
  Audit set (99 matches of 2026-10-07): no audit field worse than the baseline;
  every other field byte-identical to 4.12.0 but the stack camps — 547 of
  1,764 stacks moved: 257 that shared a camp and minute with another stack of
  the same player (253 repeats before, none now) and 290 that sat on a camp
  that did not spawn at that mark; the new camp is a median 5.7 cells from the
  stacker (the old 4.0) — and `spawnBlocks` ties (32 bans in 25 matches: two units at the same
  distance, which 4.12.0 itself picks either way run to run). Stacks: 45 %
  cleared by the stacker, 42 % by an ally, 11 % by an enemy, 2 % by no player;
  73 % within 2 minutes, 7 % after 5. Dewards: 2,724 events, equal to
  `wardsDewarded` for all 990 players; all 980 observer kills paid, no sentry;
  26 % paid to someone other than the killer, 35 denied, 5 with no payee.
  `positionTrack`: a row for every second in 99 of 99; +31 KB gzipped a game
  (median, max 101), the whole parse +24 % gzipped (141 KB median before).
  Parse time +~3 %.

### Wall-clock alignment (e.g. voice transcripts → game events)

`startDateTime` points to the demo's first packet (pick/strategy). For aligning
external timestamps with in-game events, use `hornDateTime` (= unix sec at
game-clock 0). To map a wall-clock unix timestamp `T` to game seconds:

```
game_sec(T) = (T - hornDateTime) - Σ pause.durationSec for each pause where pause.wallStart <= T
```

All per-event times inside the output (`teamfights[].startTime`, `deaths[].time`,
`roshanKills[].time`, …) are game-clock seconds already (0 = horn, negative =
pregame), so this gives you the axis to compare against them.

Per-player fields include `steamAccountId`, `heroId`, `heroName`, `isRadiant`,
`isVictory`, `kills`/`deaths`/`assists`, `networth`, `goldPerMinute`,
`experiencePerMinute`, `numLastHits`, `numDenies`, `level`, `heroDamage`,
`towerDamage`, `heroHealing`, `lane`, `role`, `position`, item slots, and
nested `stats` (per-minute time series + event lists).

## Build

```sh
go build -o parser .
```

Pure-Go, no CGO. Cross-builds with `GOOS`/`GOARCH`:

```sh
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -o parser-mac-arm64 .
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -o parser-linux-x64 .
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o parser-win-x64.exe .
```

CI does this for every tag `v*` and attaches the three binaries to the GitHub
release. Consumers should pin a specific tag and download the artifact.

## Tests

`main_test.go` contains a regression test for player team assignment (parser
output `isRadiant`/`isVictory` per heroId vs. OpenDota ground truth). It
requires `.dem` files in `test-replays/` (not committed — see
[test-replays/README.md](test-replays/README.md)).

```sh
go test -timeout 600s
```

Tests skip gracefully if fixtures are missing.

## Versioning

Semver. Bump rules:
- **patch**: bug fixes that preserve JSON schema (e.g. fixing team detection — v3.1.1).
- **minor**: new fields added to JSON output (additive only).
- **major**: removed/renamed fields, breaking schema change.
