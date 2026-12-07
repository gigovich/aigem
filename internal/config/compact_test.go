package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCompactAtPctComesFromTheGlobalSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if got := CompactAtPct(); got != DefaultCompactAtPct {
		t.Fatalf("without settings.json: %d, want %d", got, DefaultCompactAtPct)
	}
	file := filepath.Join(dir, "aigem", "settings.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]int{
		`{"compactAtPct": 55, "hooks": {}}`: 55,
		`{"compactAtPct": 0}`:               DefaultCompactAtPct,
		`{"compactAtPct": 95}`:              DefaultCompactAtPct,
		`not json`:                          DefaultCompactAtPct,
	} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := CompactAtPct(); got != want {
			t.Fatalf("%s: %d, want %d", body, got, want)
		}
	}
}
