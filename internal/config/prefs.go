package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Prefs holds user choices that persist across restarts, stored in
// ~/.local/state/aigem/preferences.json.
type Prefs struct {
	Model            string `json:"model,omitempty"` // last selected model ref (provider/id)
	PlannerModel     string `json:"planner_model,omitempty"`
	ImplementerModel string `json:"implementer_model,omitempty"`
}

// Roles a model can be chosen for, besides being the default.
const (
	RolePlanner     = "planner"
	RoleImplementer = "implementer"
)

// RoleModel is the ref saved for role, empty when none is.
func RoleModel(p Prefs, role string) string {
	switch role {
	case RolePlanner:
		return p.PlannerModel
	case RoleImplementer:
		return p.ImplementerModel
	}
	return ""
}

var prefsMu sync.Mutex // serializes read-modify-write of preferences.json

func prefsPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "preferences.json"), nil
}

// LoadPrefs reads saved preferences, returning a zero Prefs when none exist or
// the file is unreadable - preferences are best-effort and never block startup.
func LoadPrefs() Prefs {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	path, err := prefsPath()
	if err != nil {
		return Prefs{}
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return Prefs{}
	}
	var p Prefs
	if err := json.Unmarshal(data, &p); err != nil {
		return Prefs{}
	}
	return p
}

// SaveModelPref persists ref as the last selected model, preserving any other
// preferences already on disk.
func SaveModelPref(ref string) error {
	return updatePrefs(func(p *Prefs) { p.Model = ref })
}

// SaveRoleModelPref persists ref as role's model; an empty ref clears it.
func SaveRoleModelPref(role, ref string) error {
	switch role {
	case RolePlanner:
		return updatePrefs(func(p *Prefs) { p.PlannerModel = ref })
	case RoleImplementer:
		return updatePrefs(func(p *Prefs) { p.ImplementerModel = ref })
	}
	return fmt.Errorf("unknown model role %q", role)
}

func updatePrefs(change func(*Prefs)) error {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	path, err := prefsPath()
	if err != nil {
		return err
	}
	p := Prefs{}
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		_ = json.Unmarshal(data, &p)
	}
	change(&p)
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
