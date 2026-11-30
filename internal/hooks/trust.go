package hooks

import (
	"errors"
	"fmt"

	"github.com/gigovich/aigem/internal/config"
	projecttrust "github.com/gigovich/aigem/internal/trust"
)

const hookTrustTarget = "project-hooks"

func hookFingerprint(project map[string][]Matcher, disabled bool) (string, error) {
	return projecttrust.Fingerprint(struct {
		Hooks    map[string][]Matcher `json:"hooks"`
		Disabled bool                 `json:"disableAllHooks"`
	}{Hooks: project, Disabled: disabled})
}

func hookTrustStatus(dir, fingerprint string) (projecttrust.Status, error) {
	if err := projecttrust.MigrateLegacy(dir, projecttrust.CapabilityHooks, []projecttrust.CurrentTarget{{
		Target: hookTrustTarget, Fingerprint: fingerprint,
	}}); err != nil {
		return projecttrust.Status{}, fmt.Errorf("migrate legacy project hook trust: %w", err)
	}
	status, err := projecttrust.Evaluate(dir, projecttrust.CapabilityHooks, hookTrustTarget, fingerprint)
	if err != nil {
		return projecttrust.Status{}, fmt.Errorf("evaluate project hook trust: %w", err)
	}
	return status, nil
}

func approveHooks(dir, fingerprint string) error {
	if err := projecttrust.Approve(dir, projecttrust.CapabilityHooks, hookTrustTarget, fingerprint, "user"); err != nil {
		return fmt.Errorf("approve project hooks: %w", err)
	}
	return nil
}

// Inspection is the project-local hook configuration and its approval state.
type Inspection struct {
	Hooks       map[string][]Matcher
	Disabled    bool
	Fingerprint string
	State       projecttrust.State
}

// Inspect returns the project-local hooks under cwd and whether they are approved.
func Inspect(cwd string) (Inspection, error) {
	r, warns := Load(cwd)
	insp := Inspection{Hooks: r.project, Disabled: r.projectDisabled, Fingerprint: r.fingerprint}
	if r.fingerprint != "" {
		status, err := hookTrustStatus(r.dir, r.fingerprint)
		if err != nil {
			return insp, err
		}
		insp.State = status.State
	}
	return insp, errors.Join(warns...)
}

// Approve approves the project hooks only if they still match fingerprint.
func Approve(cwd, fingerprint string) error {
	insp, err := Inspect(cwd)
	if err != nil {
		return err
	}
	if insp.Fingerprint != fingerprint {
		return projecttrust.ErrChanged
	}
	return approveHooks(config.ProjectDir(cwd), fingerprint)
}
