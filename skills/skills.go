// Package skills embeds the Agent Skills (https://agentskills.io) that teach coding agents to use
// gomutator. "gomutator init-skill" installs them into a project.
//
// It is at the top of the module, and not in internal, because the skills are also meant to be read
// and copied from the repository, and go:embed cannot reach files outside its own directory.
package skills

import "embed"

// Names holds the names of the skills in the order in which they are installed. Each is a directory
// of FS that contains a SKILL.md.
var Names = []string{"gomutator", "mutation-test-loop"}

// FS holds <name>/SKILL.md for each of Names.
//
//go:embed */SKILL.md
var FS embed.FS
