package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// Prefs holds user choices that persist across restarts, stored in
// ~/.local/state/aigem/preferences.json.
type Prefs struct {
	Model string `json:"model,omitempty"` // last selected model ref (provider/id)
	// Roles maps a role (RolePlanner, RoleImplementer) to the model ref ticket runs of it open.
	Roles map[string]string `json:"roles,omitempty"`
}

// Roles a model can be chosen for, besides being the default.
const (
	RolePlanner     = "planner"
	RoleImplementer = "implementer"
)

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
	return updatePrefs(func(p *Prefs) {
		if ref == "" {
			delete(p.Roles, role)
			return
		}
		if p.Roles == nil {
			p.Roles = map[string]string{}
		}
		p.Roles[role] = ref
	})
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
