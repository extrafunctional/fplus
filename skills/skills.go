// Package skills holds fplus's Claude Code skills, for a person's own Claude
// Code on their machine: fplus skills puts them in its skills folder.
package skills

import "embed"

// FS is every skill: a folder each, with its SKILL.md.
//
//go:embed all:*/*
var FS embed.FS
