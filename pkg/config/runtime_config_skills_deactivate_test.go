package config

import (
	"strings"
	"testing"
)

func TestLoadRuntimeConfig_SkillsDeactivate(t *testing.T) {
	path := writeTemp(t, "rc.yaml", `
apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: RuntimeConfig
spec:
  skills:
    deactivate: revoke_and_forget
`)
	rc, err := LoadRuntimeConfig(path)
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}
	if rc.Spec.Skills == nil || rc.Spec.Skills.Deactivate != SkillsDeactivateRevokeAndForget {
		t.Fatalf("Skills = %+v, want deactivate revoke_and_forget", rc.Spec.Skills)
	}
}

func TestRuntimeConfigSpec_Validate_SkillsDeactivate(t *testing.T) {
	for _, mode := range []string{
		"", SkillsDeactivateRevoke, SkillsDeactivateNoop, SkillsDeactivateRevokeAndForget,
	} {
		s := &RuntimeConfigSpec{Skills: &SkillsConfig{Deactivate: mode}}
		if err := s.Validate(); err != nil {
			t.Errorf("mode %q: %v", mode, err)
		}
	}
	s := &RuntimeConfigSpec{Skills: &SkillsConfig{Deactivate: "forget"}}
	err := s.Validate()
	if err == nil {
		t.Fatal("an unknown mode must fail validation")
	}
	want := `skills.deactivate: must be "revoke", "noop" or "revoke_and_forget" (got: forget)`
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want it to contain %q", err, want)
	}
}
