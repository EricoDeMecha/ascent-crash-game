package gateway

import (
	"testing"

	"crashgame/internal/engine"
	"crashgame/internal/fair"
)

func TestRoundResultMasksPlayers(t *testing.T) {
	r := toRoundResult(engine.RoundEnded{Round: 7, CrashX100: 293, Scheme: fair.SchemeClientSeeds, ClientSeeds: []fair.ClientSeed{
		{Player: "alice", Seed: "s1"}, {Player: "Ø", Seed: "s2"}, {Player: "bø", Seed: "s3"},
	}})
	want := []string{"a***e", "Ø***", "b***ø"}
	for i, c := range r.ClientSeeds {
		if c.Player != want[i] || c.Seed != "s"+string(rune('1'+i)) {
			t.Errorf("seed %d: %+v, want player %s", i, c, want[i])
		}
	}
	if old := toRoundResult(engine.RoundEnded{Round: 1}); old.Scheme != fair.SchemeSalted {
		t.Errorf("an event without a scheme is salted, got %q", old.Scheme)
	}
}
