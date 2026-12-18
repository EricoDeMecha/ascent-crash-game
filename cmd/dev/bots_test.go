package main

import (
	"regexp"
	"testing"
)

func TestBotNamesAreUniqueAndValid(t *testing.T) {
	valid := regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`) // gateway.DevAuth's rule
	seen := map[string]int{}
	for n := range 5000 {
		name := botName(n)
		if !valid.MatchString(name) {
			t.Fatalf("bot %d: invalid name %q", n, name)
		}
		if m, dup := seen[name]; dup {
			t.Fatalf("bots %d and %d are both %q", m, n, name)
		}
		seen[name] = n
	}
}
