package prompts

const (
	// humanWritingStyleGuide defines ASD-STE100-inspired plain-English writing rules
	// (style and structure, preserving project domain vocabulary) for human-facing
	// PR walkthroughs, visual demos, and PR review replies.
	humanWritingStyleGuide = `Writing style for human-facing output (Simplified Technical English style, keeping project domain terms):
- Use short sentences (aim for <= 20 words, one idea per sentence) in active voice.
- Lead with what the user sees or can do. Let screenshots, diagrams, and motion clips carry visual detail instead of repeating them in long paragraphs.
- Keep internal code details out of human prose: omit class/struct/type/method names, file paths, SwiftUI/CSS animation parameters, hex color codes, and unit test or dataset counts. Keep exact technical identifiers in design.md, specs, tasks, and code diffs.
- Format for fast scanning: use brief headings and short bullets instead of dense paragraphs.
- Co-locate each visual asset with its explanation (best-effort layout): give every screenshot, diagram, or motion clip its own ` + "`### <Short Descriptive Title>`" + ` heading, **What this shows:** ... and **What to check:** ... lines immediately adjacent to the embedded ` + "`![Caption](assets/...)`" + ` link in one self-contained section per asset, rather than grouping unexplained images at the top.`

	// reviewSummaryStyleGuide defines ASD-STE100-inspired brevity rules for
	// automated reviewer JSON summary fields posted to Linear and PRs.
	reviewSummaryStyleGuide = `Reviewer summary writing style (Simplified Technical English style):
- On "approve": write 1-2 short plain-English sentences (<= 35 words total) stating the outcome only. Do NOT list every verified item, repeat counts, hex tokens, file paths, or code symbols, or write a verification proof log.
- On "revise": write 1-2 short plain-English sentences naming the blocking issue; put exact file/line details in feedback or findings.`
)

func humanWritingStyle() string {
	return humanWritingStyleGuide
}

func reviewSummaryStyle() string {
	return reviewSummaryStyleGuide
}
