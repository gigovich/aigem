package config

import "testing"

func TestPrefsRoundTrip(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	if got := LoadPrefs(); got.Model != "" {
		t.Fatalf("no prefs file should yield zero Prefs, got %+v", got)
	}
	if err := SaveModelPref("openai/gpt-5.6-sol"); err != nil {
		t.Fatal(err)
	}
	if got := LoadPrefs(); got.Model != "openai/gpt-5.6-sol" {
		t.Fatalf("expected saved model, got %q", got.Model)
	}
	// A second save overwrites the model but the file stays valid.
	if err := SaveModelPref("local/gemma"); err != nil {
		t.Fatal(err)
	}
	if got := LoadPrefs(); got.Model != "local/gemma" {
		t.Fatalf("expected overwritten model, got %q", got.Model)
	}
}

func TestSaveRoleModelPrefKeepsOtherFields(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, step := range []struct{ role, ref string }{{"", "a/b"}, {RolePlanner, "c/d"}, {RoleImplementer, "e/f"}} {
		var err error
		if step.role == "" {
			err = SaveModelPref(step.ref)
		} else {
			err = SaveRoleModelPref(step.role, step.ref)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	want := Prefs{Model: "a/b", PlannerModel: "c/d", ImplementerModel: "e/f"}
	if got := LoadPrefs(); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got := RoleModel(want, RolePlanner); got != "c/d" {
		t.Fatalf("RoleModel planner = %q", got)
	}
	if err := SaveRoleModelPref(RolePlanner, ""); err != nil {
		t.Fatal(err)
	}
	want.PlannerModel = ""
	if got := LoadPrefs(); got != want {
		t.Fatalf("after clear got %+v, want %+v", got, want)
	}
	if err := SaveRoleModelPref("x", "a/b"); err == nil {
		t.Fatal("an unknown role must be refused")
	}
}
