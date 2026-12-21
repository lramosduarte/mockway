package mockway

import "embed"

// EmbeddedDocs embeds the canonical user documentation, AI Agent Skill, and
// llms.txt index directly into the mockway binary so offline CLI commands
// (mockway docs, mockway skill) always match the installed version.
//
//go:embed llms.txt skills/mockway/SKILL.md docs/mock-language.md docs/usage.md specs/05-admin-api.md
var EmbeddedDocs embed.FS
