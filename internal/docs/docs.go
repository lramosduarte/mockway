package docs

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lramosduarte/mockway"
)

// TopicInfo describes an embedded documentation topic available via `mockway docs`.
type TopicInfo struct {
	Name        string
	Path        string
	Description string
}

var topicCatalog = []TopicInfo{
	{
		Name:        "skill",
		Path:        "skills/mockway/SKILL.md",
		Description: "Concise operational quick reference and AI Agent Skill (default)",
	},
	{
		Name:        "dsl",
		Path:        "docs/mock-language.md",
		Description: "Mock Language Guide (.md cookbook, recipes, templates, when, and cheat sheet)",
	},
	{
		Name:        "cli",
		Path:        "docs/usage.md",
		Description: "Practical CLI, Admin API, CI/ephemeral runner, Git sync, and deployment guide",
	},
	{
		Name:        "api",
		Path:        "specs/05-admin-api.md",
		Description: "Complete HTTP contract for the Admin API (/_admin/*)",
	},
	{
		Name:        "llms",
		Path:        "llms.txt",
		Description: "Curated llms.txt documentation index",
	},
}

// Topics returns the ordered list of individual embedded documentation topics.
func Topics() []TopicInfo {
	out := make([]TopicInfo, len(topicCatalog))
	copy(out, topicCatalog)
	return out
}

// Get returns the Markdown content for a documentation topic.
// An empty topic defaults to "skill". "all" concatenates skill, dsl, cli, and api.
func Get(topic string) (string, error) {
	key := strings.ToLower(strings.TrimSpace(topic))
	if key == "" {
		key = "skill"
	}

	if key == "all" {
		order := []string{"skill", "dsl", "cli", "api"}
		var b strings.Builder
		for i, name := range order {
			content, err := Get(name)
			if err != nil {
				return "", err
			}
			if i > 0 {
				b.WriteString("\n---\n\n")
			}
			b.WriteString(strings.TrimRight(content, "\n"))
			b.WriteString("\n")
		}
		return b.String(), nil
	}

	for _, t := range topicCatalog {
		if t.Name == key {
			raw, err := fs.ReadFile(mockway.EmbeddedDocs, t.Path)
			if err != nil {
				return "", fmt.Errorf("read embedded doc %q (%s): %w", key, t.Path, err)
			}
			return string(raw), nil
		}
	}

	return "", fmt.Errorf("unknown docs topic %q (available: skill, dsl, cli, api, llms, all)", topic)
}

// SkillContent returns the embedded SKILL.md content.
func SkillContent() (string, error) {
	return Get("skill")
}

// InstallOptions controls where and how `mockway skill install` writes SKILL.md.
type InstallOptions struct {
	Targets []string // e.g. ["agents"], ["claude", "gemini"], ["all"]
	Global  bool     // install under user home directory instead of project Dir
	Dir     string   // base project directory when Global is false (default ".")
	HomeDir string   // optional override for user home directory (testing)
	OutPath string   // explicit destination directory or .md file path (overrides Targets/Global)
	Force   bool     // overwrite an existing SKILL.md when content differs
	DryRun  bool     // compute destinations without creating or modifying files
}

// InstallResult reports the outcome for a single destination file.
type InstallResult struct {
	Path   string
	Status string // "installed" | "updated" | "unchanged" | "would-install" | "would-update"
}

var validSkillTargets = []string{"agents", "claude", "gemini", "codex", "cursor"}

// ResolveSkillDestinations resolves target skill paths without writing to disk.
func ResolveSkillDestinations(opts InstallOptions) ([]string, error) {
	if out := strings.TrimSpace(opts.OutPath); out != "" {
		dest := out
		if !strings.HasSuffix(strings.ToLower(dest), ".md") {
			dest = filepath.Join(dest, "SKILL.md")
		}
		return []string{filepath.Clean(dest)}, nil
	}

	targets := opts.Targets
	if len(targets) == 0 {
		targets = []string{"agents"}
	}

	expanded := make([]string, 0, len(targets))
	seen := make(map[string]bool)
	for _, raw := range targets {
		for _, part := range strings.Split(raw, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			if name == "all" {
				for _, vt := range validSkillTargets {
					if !seen[vt] {
						seen[vt] = true
						expanded = append(expanded, vt)
					}
				}
				continue
			}
			if !isValidTarget(name) {
				return nil, fmt.Errorf("unknown skill target %q (available: %s, all)", name, strings.Join(validSkillTargets, ", "))
			}
			if !seen[name] {
				seen[name] = true
				expanded = append(expanded, name)
			}
		}
	}
	if len(expanded) == 0 {
		expanded = []string{"agents"}
	}

	baseDir := opts.Dir
	if opts.Global {
		home := strings.TrimSpace(opts.HomeDir)
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("resolve home directory: %w", err)
			}
		}
		baseDir = home
	} else if strings.TrimSpace(baseDir) == "" {
		baseDir = "."
	}

	paths := make([]string, 0, len(expanded))
	for _, target := range expanded {
		rel := skillRelativePath(target, opts.Global)
		paths = append(paths, filepath.Join(baseDir, rel))
	}
	return paths, nil
}

func isValidTarget(name string) bool {
	for _, vt := range validSkillTargets {
		if vt == name {
			return true
		}
	}
	return false
}

func skillRelativePath(target string, global bool) string {
	switch target {
	case "agents":
		return filepath.Join(".agents", "skills", "mockway", "SKILL.md")
	case "claude":
		return filepath.Join(".claude", "skills", "mockway", "SKILL.md")
	case "gemini":
		if global {
			return filepath.Join(".gemini", "config", "skills", "mockway", "SKILL.md")
		}
		return filepath.Join(".gemini", "skills", "mockway", "SKILL.md")
	case "codex":
		return filepath.Join(".codex", "skills", "mockway", "SKILL.md")
	case "cursor":
		return filepath.Join(".cursor", "skills", "mockway", "SKILL.md")
	default:
		return filepath.Join(".agents", "skills", "mockway", "SKILL.md")
	}
}

// InstallSkill writes the embedded SKILL.md to all resolved destinations.
func InstallSkill(opts InstallOptions) ([]InstallResult, error) {
	content, err := SkillContent()
	if err != nil {
		return nil, err
	}
	contentBytes := []byte(content)

	dests, err := ResolveSkillDestinations(opts)
	if err != nil {
		return nil, err
	}

	results := make([]InstallResult, 0, len(dests))
	for _, dest := range dests {
		existing, readErr := os.ReadFile(dest)
		switch {
		case readErr == nil:
			if bytes.Equal(existing, contentBytes) {
				results = append(results, InstallResult{Path: dest, Status: "unchanged"})
				continue
			}
			if !opts.Force {
				return results, fmt.Errorf("destination %q already exists with different content (use --force to overwrite)", dest)
			}
			if opts.DryRun {
				results = append(results, InstallResult{Path: dest, Status: "would-update"})
				continue
			}
			if err := os.WriteFile(dest, contentBytes, 0o644); err != nil {
				return results, fmt.Errorf("overwrite %q: %w", dest, err)
			}
			results = append(results, InstallResult{Path: dest, Status: "updated"})

		case os.IsNotExist(readErr):
			if opts.DryRun {
				results = append(results, InstallResult{Path: dest, Status: "would-install"})
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return results, fmt.Errorf("create directory for %q: %w", dest, err)
			}
			if err := os.WriteFile(dest, contentBytes, 0o644); err != nil {
				return results, fmt.Errorf("write %q: %w", dest, err)
			}
			results = append(results, InstallResult{Path: dest, Status: "installed"})

		default:
			return results, fmt.Errorf("inspect %q: %w", dest, readErr)
		}
	}

	return results, nil
}
