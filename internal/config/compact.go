package config

import (
	"encoding/json"
	"os"
)

// DefaultCompactAtPct is the share of the context window at which a conversation is summarized.
const DefaultCompactAtPct = 70

// CompactAtPct reads "compactAtPct" from ~/.config/aigem/settings.json. A missing file, a missing
// key or a value outside 1-80 gives DefaultCompactAtPct; above 80 the hard trim before every model
// call (at 85%) would act first.
func CompactAtPct() int {
	path, err := GlobalSettingsFile()
	if err != nil {
		return DefaultCompactAtPct
	}
	var s struct {
		CompactAtPct int `json:"compactAtPct"`
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &s) != nil || s.CompactAtPct < 1 || s.CompactAtPct > 80 {
		return DefaultCompactAtPct
	}
	return s.CompactAtPct
}
