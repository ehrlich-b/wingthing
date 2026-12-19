// Package testprovider contains fake provider protocols for isolated acceptance tests.
package testprovider

import _ "embed"

//go:embed scoped_claude.py
var ScopedClaude string

//go:embed codex.py
var Codex string

// EverywhereClaude speaks the interactive Claude hooks/transcript protocol for
// the everywhere walk. It never contacts a provider or runs model-supplied code.
//
//go:embed everywhere_claude.py
var EverywhereClaude string
