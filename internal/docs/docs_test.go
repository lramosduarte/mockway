package docs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGetTopics(t *testing.T) {
	cases := []struct {
		topic   string
		contain string
	}{
		{"", "name: mockway"},
		{"skill", "mockway validate"},
		{"dsl", "Mock Language Guide"},
		{"cli", "Practical Usage Guide"},
		{"api", "Admin API Contract"},
		{"llms", "# mockway"},
		{"all", "Admin API Contract"},
	}

	for _, tc := range cases {
		got, err := Get(tc.topic)
		if err != nil {
			t.Fatalf("Get(%q) unexpected error: %v", tc.topic, err)
		}
		if !strings.Contains(got, tc.contain) {
			t.Errorf("Get(%q) missing expected substring %q", tc.topic, tc.contain)
		}
	}

	if _, err := Get("nonexistent"); err == nil {
		t.Fatalf("expected error for unknown topic")
	}
}

func TestLLMsTxtExcludesPlannedWIPSpec(t *testing.T) {
	llms, err := Get("llms")
	if err != nil {
		t.Fatalf("Get(llms): %v", err)
	}
	if strings.Contains(llms, "07-planned-features") {
		t.Fatalf("llms.txt must not reference WIP spec 07-planned-features.md")
	}
	for _, want := range []string{"SKILL.md", "docs/mock-language.md", "docs/usage.md", "specs/05-admin-api.md"} {
		if !strings.Contains(llms, want) {
			t.Errorf("llms.txt missing expected reference %q", want)
		}
	}
}

func TestInstallSkillProjectAndOverwriteProtection(t *testing.T) {
	tmp := t.TempDir()

	// Dry-run does not create files
	dryRes, err := InstallSkill(InstallOptions{
		Targets: []string{"agents", "claude"},
		Dir:     tmp,
		DryRun:  true,
	})
	if err != nil {
		t.Fatalf("dry-run InstallSkill: %v", err)
	}
	if len(dryRes) != 2 || dryRes[0].Status != "would-install" || dryRes[1].Status != "would-install" {
		t.Fatalf("unexpected dry-run results: %+v", dryRes)
	}
	if _, err := os.Stat(dryRes[0].Path); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not have created %s", dryRes[0].Path)
	}

	// Real install
	res, err := InstallSkill(InstallOptions{
		Targets: []string{"agents,claude"},
		Dir:     tmp,
	})
	if err != nil {
		t.Fatalf("InstallSkill: %v", err)
	}
	if len(res) != 2 || res[0].Status != "installed" || res[1].Status != "installed" {
		t.Fatalf("unexpected install results: %+v", res)
	}

	// Idempotent re-run reports unchanged
	res2, err := InstallSkill(InstallOptions{
		Targets: []string{"agents"},
		Dir:     tmp,
	})
	if err != nil {
		t.Fatalf("second InstallSkill: %v", err)
	}
	if len(res2) != 1 || res2[0].Status != "unchanged" {
		t.Fatalf("expected unchanged, got %+v", res2)
	}

	// Modified file fails without --force
	if err := os.WriteFile(res[0].Path, []byte("custom skill"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallSkill(InstallOptions{Targets: []string{"agents"}, Dir: tmp}); err == nil {
		t.Fatalf("expected overwrite error without --force")
	}

	// Succeeds with --force
	res3, err := InstallSkill(InstallOptions{
		Targets: []string{"agents"},
		Dir:     tmp,
		Force:   true,
	})
	if err != nil {
		t.Fatalf("forced InstallSkill: %v", err)
	}
	if len(res3) != 1 || res3[0].Status != "updated" {
		t.Fatalf("expected updated, got %+v", res3)
	}
}

func TestInstallSkillGlobalAndCustomOut(t *testing.T) {
	home := t.TempDir()

	dests, err := ResolveSkillDestinations(InstallOptions{
		Targets: []string{"all"},
		Global:  true,
		HomeDir: home,
	})
	if err != nil {
		t.Fatalf("ResolveSkillDestinations(all, global): %v", err)
	}
	if len(dests) != len(validSkillTargets) {
		t.Fatalf("expected %d destinations, got %d: %v", len(validSkillTargets), len(dests), dests)
	}
	wantGemini := filepath.Join(home, ".gemini", "config", "skills", "mockway", "SKILL.md")
	foundGemini := false
	for _, d := range dests {
		if d == wantGemini {
			foundGemini = true
		}
	}
	if !foundGemini {
		t.Errorf("expected global gemini path %q in %v", wantGemini, dests)
	}

	customDir := filepath.Join(home, "custom-skills")
	res, err := InstallSkill(InstallOptions{OutPath: customDir})
	if err != nil {
		t.Fatalf("InstallSkill(OutPath): %v", err)
	}
	wantCustom := filepath.Join(customDir, "SKILL.md")
	if len(res) != 1 || res[0].Path != wantCustom || res[0].Status != "installed" {
		t.Fatalf("unexpected custom out result: %+v", res)
	}
}
