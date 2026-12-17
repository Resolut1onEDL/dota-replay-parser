package main

import (
	"encoding/json"
	"io"
)

// Healing Ward can appear only as an aura: neither HEAL events nor m_fHealing
// contain its contribution in 9124017036. The optional final scoreboard
// supplies the complete total. Never invent individual events or add it to
// the combat-log sum, which may already include some of the same healing.
func applyScoreboard(m *Match, input io.Reader) {
	var board struct {
		ID      int64 `json:"match_id"`
		Players []struct {
			Hero    int    `json:"hero_id"`
			Slot    *int   `json:"player_slot"`
			Healing *int32 `json:"hero_healing"`
		} `json:"players"`
	}
	data, err := io.ReadAll(io.LimitReader(input, 16<<20))
	if err != nil || json.Unmarshal(data, &board) != nil || m.ID <= 0 || m.ID != board.ID || len(board.Players) > 10 {
		return
	}
	// Match by side and hero. The replay's player indices need not be in
	// scoreboard order. Reject ambiguous identities before touching any row.
	slots, heroes := map[int]bool{}, map[int]bool{}
	for _, row := range board.Players {
		if row.Hero <= 0 || row.Slot == nil || heroes[row.Hero] || slots[*row.Slot] {
			return
		}
		if s := *row.Slot; s < 0 || (s > 4 && s < 128) || s > 132 {
			return
		}
		slots[*row.Slot], heroes[row.Hero] = true, true
	}
	byHero := map[int]*Player{}
	for i := range m.Players {
		p := &m.Players[i]
		if heroes[p.HeroID] {
			if byHero[p.HeroID] != nil {
				return
			}
			byHero[p.HeroID] = p
		}
	}
	for _, row := range board.Players {
		p := byHero[row.Hero]
		if p != nil && p.IsRadiant == (*row.Slot < 128) && row.Healing != nil && *row.Healing >= 0 {
			p.HeroHealing, p.HeroHealingSource = int(*row.Healing), "scoreboard"
		}
	}
}
