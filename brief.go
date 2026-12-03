// Package curio holds the example brief: what Claude looks for when no brief
// of your own is configured.
package curio

import _ "embed"

// ExampleBrief is the brief curio uses when PROMPT_FILE isn't set: a sample
// reader's interests, style, things to avoid and the output rules. Copy
// prompt.example.md, make it yours, and point PROMPT_FILE at the copy.
//
//go:embed prompt.example.md
var ExampleBrief string
