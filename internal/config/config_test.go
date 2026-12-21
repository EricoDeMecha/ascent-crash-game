package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultsAreValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestParseUnitsAndEnv(t *testing.T) {
	t.Setenv("CRASH_TEST_DB", "postgres://u:p@h:5432/db?sslmode=disable")
	t.Setenv("CRASH_TEST_PORT", "")
	c, err := Parse([]byte(`
database:
  url: ${CRASH_TEST_DB}
game:
  salt: "a$b"
  house_edge: 0.5%
  min_bet: $0.10
  max_bet: 10_000
  max_profit: "1,000,000"
  max_round_loss: 2500000.5
  max_multiplier: 5000x
  starting_balance: 1000
  betting_window: 7s
dev:
  nats_port: ${CRASH_TEST_PORT:-4333}
  fast: true
gateway:
  origins: [play.example.com]
`))
	if err != nil {
		t.Fatal(err)
	}
	g := c.Game
	switch {
	case c.Database.URL != "postgres://u:p@h:5432/db?sslmode=disable":
		t.Errorf("url %q", c.Database.URL)
	case g.Salt != "a$b":
		t.Errorf("salt %q", g.Salt)
	case g.HouseEdge != 50, g.MinBet != 10, g.MaxBet != 1_000_000, g.MaxProfit != 100_000_000,
		g.MaxRoundLoss != 250_000_050, g.MaxMultiplier != 500_000, g.StartingBalance != 100_000:
		t.Errorf("units %+v", g)
	case g.BettingWindow != 7*time.Second:
		t.Errorf("window %v", g.BettingWindow)
	case c.Dev.NATSPort != 4333 || !c.Dev.Fast:
		t.Errorf("dev %+v", c.Dev)
	case len(c.Gateway.Origins) != 1:
		t.Errorf("origins %v", c.Gateway.Origins)
	case c.NATS.URL != Default().NATS.URL:
		t.Errorf("unset values keep defaults: %q", c.NATS.URL)
	}
	r, err := g.Round()
	if err != nil || r.EdgeBP != 50 || r.MaxMultiplier != 500_000 {
		t.Errorf("round %+v %v", r, err)
	}
}

func TestParseRejects(t *testing.T) {
	for name, doc := range map[string]string{
		"unknown key":      "game:\n  min_bett: 1\n",
		"three decimals":   "game:\n  min_bet: 0.105\n",
		"bad rules":        "game:\n  min_bet: 100\n  max_bet: 10\n",
		"edge too high":    "game:\n  house_edge: 100%\n",
		"bad level":        "log:\n  level: loud\n",
		"short window":     "game:\n  betting_window: 10ms\n",
		"not a multiplier": "game:\n  max_multiplier: lots\n",
		"unknown kms":      "keeper:\n  kms: hsm\n",
		"short local key":  "keeper:\n  local_key: abcd\n",
		"unknown fairness": "game:\n  fairness: dice\n",
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestShippedFileMatchesDefaults(t *testing.T) {
	// crash.yaml at the repository root documents every setting. Apart from
	// the values the file chooses for local play, it must equal Default(),
	// so it never drifts from the code.
	path := filepath.Join("..", "..", DefaultFile)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	d := Default()
	d.Game.Salt, d.Game.StartingBalance = c.Game.Salt, c.Game.StartingBalance
	d.Gateway.DevAuth, d.Log.Format = c.Gateway.DevAuth, c.Log.Format
	d.Database.URL = c.Database.URL
	if a, b := dump(t, c), dump(t, d); a != b {
		t.Errorf("crash.yaml differs from Default() beyond the local-play values:\nfile:\n%s\ndefault:\n%s", a, b)
	}
}

func TestPath(t *testing.T) {
	t.Setenv("CRASH_CONFIG", "")
	for _, tc := range []struct {
		args     []string
		path     string
		required bool
	}{
		{nil, DefaultFile, false},
		{[]string{"-bots", "3"}, DefaultFile, false},
		{[]string{"-config", "x.yaml"}, "x.yaml", true},
		{[]string{"--config=y.yaml", "-fast"}, "y.yaml", true},
		{[]string{"--", "-config", "z"}, DefaultFile, false},
	} {
		p, r := Path(tc.args)
		if p != tc.path || r != tc.required {
			t.Errorf("%v: got %q %v", tc.args, p, r)
		}
	}
	t.Setenv("CRASH_CONFIG", "env.yaml")
	if p, r := Path(nil); p != "env.yaml" || !r {
		t.Errorf("env: %q %v", p, r)
	}
	if _, _, err := FromArgs([]string{"-config", filepath.Join(t.TempDir(), "missing.yaml")}); err == nil {
		t.Error("a named file that is missing must fail")
	}
}

func dump(t *testing.T, c Config) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "c.yaml")
	if err := c.Write(f); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(f)
	return strings.TrimSpace(string(b))
}

func TestMarshalHidesThePassword(t *testing.T) {
	c := Default()
	c.Database.URL = "postgres://crash:s3cret@db:5432/crash"
	c.Keeper.LocalKey = strings.Repeat("ab", 32)
	c.Keeper.Vault.Token = "hvs.t0ken"
	b, err := c.Marshal()
	if err != nil || strings.Contains(string(b), "s3cret") || !strings.Contains(string(b), "crash:xxxxx@db") {
		t.Fatalf("%v\n%s", err, b)
	}
	if strings.Contains(string(b), "abab") || strings.Contains(string(b), "t0ken") {
		t.Fatalf("keeper secrets shown:\n%s", b)
	}
}
