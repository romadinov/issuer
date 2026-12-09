// Package cli embeds the issuer command-line tool, its installer and the
// Claude Code skill so the server can publish them at /cli/issuer,
// /install.sh and /skill/SKILL.md.
package cli

import _ "embed"

//go:embed issuer
var Script []byte

//go:embed install.sh
var Installer string

//go:embed SKILL.md
var Skill []byte
