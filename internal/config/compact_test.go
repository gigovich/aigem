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
	for _, c := range []struct {
		name, body string
		want       int
	}{
		{"set", `{"compactAtPct": 72, "hooks": {}}`, 72},
		{"at eviction", `{"compactAtPct": 65}`, DefaultCompactAtPct},
		{"above the hard trim", `{"compactAtPct": 95}`, DefaultCompactAtPct},
		{"not json", `not json`, DefaultCompactAtPct},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := os.WriteFile(file, []byte(c.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := CompactAtPct(); got != c.want {
				t.Errorf("%s: %d, want %d", c.body, got, c.want)
			}
		})
	}
}
