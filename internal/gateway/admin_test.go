package gateway_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"crashgame/internal/bus"
	"crashgame/internal/gateway"
)

func adminGet(t *testing.T, base, path, token string, out any) int {
	t.Helper()
	req, _ := http.NewRequest("GET", base+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func TestAdminAPI(t *testing.T) {
	chain, _ := chainWhere(t, func(c uint64) bool { return c >= 300 && c < 2000 })
	s := startStack(t, chain, "alice", "bob")
	var ledgerAsked bool
	h := s.gw.AdminHandler(gateway.AdminOptions{
		Token:        "s3cret",
		RoundLossCap: 50_000,
		Stats: func(context.Context, bus.AdminStatsRequest) (bus.AdminStats, error) {
			ledgerAsked = true
			return bus.AdminStats{}, &bus.Error{Code: bus.CodeUnavailable, Message: "no responders"}
		},
	})
	hs := httptest.NewServer(h)
	defer hs.Close()

	for _, tok := range []string{"", "wrong", "s3cre", "s3cret2"} {
		if code := adminGet(t, hs.URL, "/admin/api/live", tok, nil); code != http.StatusUnauthorized {
			t.Errorf("token %q: status %d, want 401", tok, code)
		}
	}

	alice, bob := dial(t, s, "alice"), dial(t, s, "bob")
	alice.waitBetting(1)
	bob.waitBetting(1)
	if r := alice.request(map[string]any{"type": "bet", "id": "a1", "amount": 1000}); r["ok"] != true {
		t.Fatalf("alice bet: %v", r)
	}
	if r := bob.request(map[string]any{"type": "bet", "id": "b1", "amount": 3000, "auto_cashout": 200}); r["ok"] != true {
		t.Fatalf("bob bet: %v", r)
	}
	alice.waitFor("round_started", func(m msg) bool { return m.num("round") == 1 })
	if r := alice.request(map[string]any{"type": "cashout", "id": "c1", "bet": "a1"}); r["ok"] != true {
		t.Fatalf("alice cash-out: %v", r)
	}

	// The hub applies the cash-out event shortly after the reply.
	var live gateway.AdminLive
	deadline := time.Now().Add(3 * time.Second)
	for {
		if code := adminGet(t, hs.URL, "/admin/api/live", "s3cret", &live); code != http.StatusOK {
			t.Fatalf("live: status %d", code)
		}
		if live.Phase != "running" || live.StillIn == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if live.Round != 1 || live.Players != 2 || live.Wagered != 4000 || live.StillIn != 1 || live.Active != 3000 ||
		live.LargestActive != 3000 || live.RoundLossCap != 50_000 || live.Limits == nil || live.Connections != 2 || !live.Synced {
		t.Errorf("live: %+v", live)
	}

	alice.waitFor("round_ended", func(m msg) bool { return m.num("round") == 1 })
	deadline = time.Now().Add(3 * time.Second)
	for len(live.Recent) == 0 && time.Now().Before(deadline) {
		adminGet(t, hs.URL, "/admin/api/live", "s3cret", &live)
		time.Sleep(20 * time.Millisecond)
	}
	if len(live.Recent) != 1 || live.Recent[0].Round != 1 || live.Recent[0].Wagered != 4000 || live.Recent[0].Status != "ended" {
		t.Errorf("recent rounds: %+v", live.Recent)
	}

	var fail map[string]string
	if code := adminGet(t, hs.URL, "/admin/api/stats", "s3cret", &fail); code != http.StatusServiceUnavailable || fail["error"] != "no_ledger" || !ledgerAsked {
		t.Errorf("stats without a ledger: %d %v", code, fail)
	}
}
