package main

import (
	"strings"
	"testing"
)

func TestScoreboardHealing(t *testing.T) {
	// 9124017036: 24 casts, no Healing Ward HEAL events, m_fHealing = 0.
	m := Match{ID: 9124017036, Players: []Player{
		{HeroID: 8}, {HeroID: 119, IsRadiant: true, HeroHealing: 125},
		{HeroID: 80, IsRadiant: true, HeroHealing: 3}, {HeroID: 9, HeroHealing: 5},
	}}
	applyScoreboard(&m, strings.NewReader(`{"match_id":9124017036,"players":[
		{"hero_id":119,"player_slot":0,"hero_healing":347},
		{"hero_id":8,"player_slot":128,"hero_healing":27717},
		{"hero_id":80,"player_slot":1,"hero_healing":0},
		{"hero_id":9,"player_slot":129,"hero_healing":null}
	]}`))
	for i, want := range []int{27717, 347, 0, 5} {
		p := m.Players[i]
		if p.HeroHealing != want || (p.HeroHealingSource == "scoreboard") != (i < 3) {
			t.Errorf("hero %d: got %d from %q, want %d", p.HeroID, p.HeroHealing, p.HeroHealingSource, want)
		}
	}
}

func TestScoreboardRejectsMismatches(t *testing.T) {
	for _, raw := range []string{
		`{}`, `not JSON`,
		`{"match_id":2,"players":[{"hero_id":8,"player_slot":128,"hero_healing":1}]}`,
		`{"match_id":1,"players":[{"hero_id":8,"player_slot":0,"hero_healing":1}]}`,
		`{"match_id":1,"players":[{"hero_id":9,"player_slot":128,"hero_healing":1}]}`,
		`{"match_id":1,"players":[{"hero_id":8,"player_slot":133,"hero_healing":1}]}`,
		`{"match_id":1,"players":[{"hero_id":8,"player_slot":128,"hero_healing":-1}]}`,
		`{"match_id":1,"players":[{"hero_id":8,"player_slot":128,"hero_healing":1},{"hero_id":9,"player_slot":128}]}`,
		`{"match_id":1,"players":[{"hero_id":8,"player_slot":128,"hero_healing":1},{"hero_id":8,"player_slot":129}]}`,
	} {
		m := Match{ID: 1, Players: []Player{{HeroID: 8, HeroHealing: 123}}}
		applyScoreboard(&m, strings.NewReader(raw))
		if p := m.Players[0]; p.HeroHealing != 123 || p.HeroHealingSource != "" {
			t.Errorf("overwrote the replay for %s", raw)
		}
	}
}
