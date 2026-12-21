package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunDocsAndSkillCLI(t *testing.T) {
	var buf bytes.Buffer
	if err := runDocsTo([]string{"--list"}, &buf); err != nil {
		t.Fatalf("runDocsTo(--list): %v", err)
	}
	listOut := buf.String()
	for _, want := range []string{"skill", "dsl", "cli", "api", "llms", "all"} {
		if !strings.Contains(listOut, want) {
			t.Errorf("docs --list missing topic %q:\n%s", want, listOut)
		}
	}

	buf.Reset()
	if err := runDocsTo(nil, &buf); err != nil {
		t.Fatalf("runDocsTo(default): %v", err)
	}
	if !strings.Contains(buf.String(), "name: mockway") {
		t.Errorf("default mockway docs output did not contain embedded SKILL.md")
	}

	buf.Reset()
	if err := runDocsTo([]string{"dsl"}, &buf); err != nil {
		t.Fatalf("runDocsTo(dsl): %v", err)
	}
	if !strings.Contains(buf.String(), "Mock Language Guide") {
		t.Errorf("mockway docs dsl output missing expected heading")
	}

	if err := runDocsTo([]string{"invalid-topic"}, &buf); err == nil {
		t.Fatalf("expected error for invalid docs topic")
	}

	buf.Reset()
	if err := runSkillTo([]string{"print"}, &buf); err != nil {
		t.Fatalf("runSkillTo(print): %v", err)
	}
	if !strings.Contains(buf.String(), "mockway validate") {
		t.Errorf("mockway skill print missing validate guidance")
	}

	tmp := t.TempDir()
	buf.Reset()
	if err := runSkillTo([]string{"install", "--dir", tmp, "--target", "agents,claude"}, &buf); err != nil {
		t.Fatalf("runSkillTo(install): %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "installed:") {
		t.Errorf("expected installed status in output, got: %s", out)
	}
	for _, rel := range []string{
		filepath.Join(".agents", "skills", "mockway", "SKILL.md"),
		filepath.Join(".claude", "skills", "mockway", "SKILL.md"),
	} {
		data, err := os.ReadFile(filepath.Join(tmp, rel))
		if err != nil {
			t.Fatalf("expected installed skill at %s: %v", rel, err)
		}
		if !strings.Contains(string(data), "name: mockway") {
			t.Errorf("installed skill %s missing frontmatter", rel)
		}
	}

	if err := runSkillTo([]string{"bogus"}, &buf); err == nil {
		t.Fatalf("expected error for unknown skill subcommand")
	}
}
