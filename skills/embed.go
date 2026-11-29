// Package skills holds the skill that teaches an agent to use bunshin desktops well.
package skills

import _ "embed"

// Desktops is the skill, as a Markdown file with front matter.
//
//go:embed bunshin-desktops/SKILL.md
var Desktops string
