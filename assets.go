package coherehc

import "embed"

// SkillMarkdown is the embedded agent coordination manual printed by `cohere-hc --skill`
// and installed into agent skill folders by `cohere-hc skill install`.
//
//go:embed skills/cohere-hc-panels/SKILL.md
var SkillMarkdown string

// HerdrTemplatesFS embeds ready-to-use herdr-core agent templates (installed into ~/.config/herdr-core/templates/).
//
//go:embed herdr/templates/*.md
var HerdrTemplatesFS embed.FS
