package llm

import (
	"slices"
	"strings"
	"unicode"
)

const longPromptRunes = 160

// RoutingOptions configures deterministic fast/strong model tier routing.
type RoutingOptions struct {
	Enabled     bool
	FastModel   string
	StrongModel string
}

// SelectModel chooses FastModel or StrongModel deterministically based on prompt complexity and loop state.
// Returns fallback when routing is disabled or the selected tier model is unconfigured.
func SelectModel(prompt string, hasPriorTools bool, hasBuffer bool, opts RoutingOptions, fallback string) string {
	if !opts.Enabled {
		return fallback
	}

	fast := strings.TrimSpace(opts.FastModel)
	strong := strings.TrimSpace(opts.StrongModel)
	if fast == "" && strong == "" {
		return fallback
	}

	pickStrong := func() string {
		if strong != "" {
			return strong
		}
		return fallback
	}
	pickFast := func() string {
		if fast != "" {
			return fast
		}
		return fallback
	}

	if hasPriorTools {
		return pickStrong()
	}

	trimmed := strings.TrimSpace(prompt)
	if isComplexPrompt(trimmed) {
		return pickStrong()
	}

	if hasBuffer || trimmed != "" {
		return pickFast()
	}

	return fallback
}

func isComplexPrompt(prompt string) bool {
	if prompt == "" {
		return false
	}
	if strings.Contains(prompt, "\n") || len([]rune(prompt)) >= longPromptRunes {
		return true
	}

	lower := strings.ToLower(prompt)
	complexPhrases := []string{
		"multi-step",
		"step by step",
		"step-by-step",
		"stack trace",
		"exit code",
	}
	for _, phrase := range complexPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}

	tokens := strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_'
	})
	complexTokens := []string{
		"fix",
		"debug",
		"diagnose",
		"troubleshoot",
		"investigate",
		"refactor",
		"migrate",
		"analyze",
		"analyse",
		"review",
		"optimize",
		"plan",
		"error",
		"failed",
		"failing",
		"failure",
		"broken",
		"crash",
		"panic",
		"traceback",
	}
	for _, tok := range tokens {
		if slices.Contains(complexTokens, tok) {
			return true
		}
	}
	return false
}

type modelPricing struct {
	prefix     string
	inputPer1M float64
	cachePer1M float64
	outPer1M   float64
}

// Ordered most-specific prefix first so e.g. gpt-4o-mini matches before gpt-4o.
var modelPricingTable = []modelPricing{
	// Anthropic Claude
	{prefix: "claude-opus-4", inputPer1M: 15.00, cachePer1M: 1.50, outPer1M: 75.00},
	{prefix: "claude-4-opus", inputPer1M: 15.00, cachePer1M: 1.50, outPer1M: 75.00},
	{prefix: "claude-3-opus", inputPer1M: 15.00, cachePer1M: 1.50, outPer1M: 75.00},
	{prefix: "claude-sonnet-4", inputPer1M: 3.00, cachePer1M: 0.30, outPer1M: 15.00},
	{prefix: "claude-4-sonnet", inputPer1M: 3.00, cachePer1M: 0.30, outPer1M: 15.00},
	{prefix: "claude-3-7-sonnet", inputPer1M: 3.00, cachePer1M: 0.30, outPer1M: 15.00},
	{prefix: "claude-3-5-sonnet", inputPer1M: 3.00, cachePer1M: 0.30, outPer1M: 15.00},
	{prefix: "claude-3.5-sonnet", inputPer1M: 3.00, cachePer1M: 0.30, outPer1M: 15.00},
	{prefix: "claude-haiku-4", inputPer1M: 0.80, cachePer1M: 0.08, outPer1M: 4.00},
	{prefix: "claude-4-haiku", inputPer1M: 0.80, cachePer1M: 0.08, outPer1M: 4.00},
	{prefix: "claude-3-5-haiku", inputPer1M: 0.80, cachePer1M: 0.08, outPer1M: 4.00},
	{prefix: "claude-3.5-haiku", inputPer1M: 0.80, cachePer1M: 0.08, outPer1M: 4.00},
	{prefix: "claude-3-haiku", inputPer1M: 0.25, cachePer1M: 0.03, outPer1M: 1.25},

	// OpenAI
	{prefix: "gpt-5-mini", inputPer1M: 0.25, cachePer1M: 0.025, outPer1M: 2.00},
	{prefix: "gpt-5", inputPer1M: 1.25, cachePer1M: 0.125, outPer1M: 10.00},
	{prefix: "gpt-4.1-nano", inputPer1M: 0.10, cachePer1M: 0.025, outPer1M: 0.40},
	{prefix: "gpt-4.1-mini", inputPer1M: 0.40, cachePer1M: 0.10, outPer1M: 1.60},
	{prefix: "gpt-4.1", inputPer1M: 2.00, cachePer1M: 0.50, outPer1M: 8.00},
	{prefix: "gpt-4o-mini", inputPer1M: 0.15, cachePer1M: 0.075, outPer1M: 0.60},
	{prefix: "gpt-4o", inputPer1M: 2.50, cachePer1M: 1.25, outPer1M: 10.00},
	{prefix: "o4-mini", inputPer1M: 1.10, cachePer1M: 0.275, outPer1M: 4.40},
	{prefix: "o3-mini", inputPer1M: 1.10, cachePer1M: 0.275, outPer1M: 4.40},
	{prefix: "o3", inputPer1M: 2.00, cachePer1M: 0.50, outPer1M: 8.00},
	{prefix: "o1", inputPer1M: 15.00, cachePer1M: 7.50, outPer1M: 60.00},

	// Google Gemini
	{prefix: "gemini-2.5-flash-lite", inputPer1M: 0.10, cachePer1M: 0.025, outPer1M: 0.40},
	{prefix: "gemini-2.5-flash", inputPer1M: 0.30, cachePer1M: 0.075, outPer1M: 2.50},
	{prefix: "gemini-2.5-pro", inputPer1M: 1.25, cachePer1M: 0.3125, outPer1M: 10.00},
	{prefix: "gemini-2.0-flash", inputPer1M: 0.10, cachePer1M: 0.025, outPer1M: 0.40},
	{prefix: "gemini-1.5-pro", inputPer1M: 1.25, cachePer1M: 0.3125, outPer1M: 5.00},
	{prefix: "gemini-1.5-flash", inputPer1M: 0.075, cachePer1M: 0.01875, outPer1M: 0.30},
}

// EstimateCostUSD returns a best-effort USD cost estimate for u under model, or 0 if model is unknown.
func EstimateCostUSD(model string, u Usage) float64 {
	norm := normalizeModelForPricing(model)
	if norm == "" {
		return 0
	}

	var matched *modelPricing
	for i := range modelPricingTable {
		if strings.HasPrefix(norm, modelPricingTable[i].prefix) {
			matched = &modelPricingTable[i]
			break
		}
	}
	if matched == nil {
		return 0
	}

	prompt := max(0, u.PromptTokens)
	cached := max(0, u.CachedTokens)
	completion := max(0, u.CompletionTokens)
	uncached := max(0, prompt-cached)

	const perMillion = 1_000_000.0
	return (float64(uncached)*matched.inputPer1M +
		float64(cached)*matched.cachePer1M +
		float64(completion)*matched.outPer1M) / perMillion
}

func normalizeModelForPricing(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "models/")
	if _, after, ok := strings.Cut(m, "/"); ok {
		m = after
	}
	return m
}
