package config

import (
	"encoding/json"
	"os"
)

// The share of the context window at which a conversation is summarized. Below 50 summaries would
// replace the cheaper eviction of old tool output at 50%; above 80 the hard trim at 85% acts first.
const (
	DefaultCompactAtPct = 70
	MinCompactAtPct     = 50
	MaxCompactAtPct     = 80
)

// CompactAtPct reads "compactAtPct" from ~/.config/aigem/settings.json. A missing file or key, or a
// value outside MinCompactAtPct-MaxCompactAtPct, gives DefaultCompactAtPct.
func CompactAtPct() int {
	path, err := GlobalSettingsFile()
	if err != nil {
		return DefaultCompactAtPct
	}
	var s struct {
		CompactAtPct int `json:"compactAtPct"`
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &s) != nil ||
		s.CompactAtPct < MinCompactAtPct || s.CompactAtPct > MaxCompactAtPct {
		return DefaultCompactAtPct
	}
	return s.CompactAtPct
}
