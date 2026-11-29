// Package skills holds fplus's Claude Code skills, for a person's own Claude
// Code on their machine: fplus skills puts them in its skills folder.
package skills

import "embed"

// FS is the public skill set, fplus-dst: a folder, with its SKILL.md and the pages beside it. Nothing else is
// embedded: the client served at exfun.app/dl is built from the public repository's same files (the dev build's
// other skills live in cli/private/skills).
//
//go:embed all:fplus-dst
var FS embed.FS
