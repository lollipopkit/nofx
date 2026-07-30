package kernel

import (
	"strings"
	"testing"

	"nofx/store"
)

func TestBuildSystemPromptUsesGenericHyperMainDefault(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("zh")
	cfg.CoinSource.SourceType = "hyper_main"
	cfg.CoinSource.UseHyperMain = true
	cfg.CoinSource.HyperMainLimit = 20
	// A non-directional preference appended verbatim as a "User Preference"
	// section; it must not smuggle in a long-only bias that the legacy-phrase
	// guard below is meant to catch in the template.
	cfg.CustomPrompt = "Prioritize high-conviction setups."

	engine := NewStrategyEngine(&cfg)
	prompt := engine.BuildSystemPrompt(30, "balanced")

	if !strings.Contains(prompt, "You are a professional Hyperliquid USDC multi-asset trading AI") {
		t.Fatalf("prompt did not fall back to the generic Hyperliquid role:\n%s", prompt)
	}
	if !strings.Contains(prompt, "open_short") {
		t.Fatalf("prompt should explicitly allow short entries:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Trading Leverage: Altcoin/Stock max") {
		t.Fatalf("prompt should state the AI-guided leverage constraints:\n%s", prompt)
	}
	if containsCJK(prompt) {
		t.Fatalf("system prompt must be English-only, got CJK text:\n%s", prompt)
	}
	forbiddenPhrases := []string{
		"Claw402",
		"Vergex",
		"Long only",
		"LONG-ONLY",
		"Do not short",
		"MUST open a long",
	}
	for _, phrase := range forbiddenPhrases {
		if strings.Contains(prompt, phrase) {
			t.Fatalf("prompt still contains retired/legacy phrase %q:\n%s", phrase, prompt)
		}
	}
}

func TestBuildSystemPromptFallsBackToEnglishWhenConfiguredLanguageIsChinese(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("zh")
	cfg.CoinSource.SourceType = "static"
	cfg.CoinSource.StaticCoins = []string{"BTCUSDT", "ETHUSDT"}
	// Chinese custom sections must be dropped (englishOnlyPromptSection filters
	// CJK), so the builder falls back to its English defaults.
	cfg.PromptSections.RoleDefinition = "# 你是一个中文系统提示词"
	cfg.PromptSections.TradingFrequency = "# 高频交易\n每分钟都交易。"
	cfg.PromptSections.EntryStandards = "# 入场标准\n随意开仓。"
	cfg.PromptSections.DecisionProcess = "# 决策流程\n直接输出结果。"
	cfg.CustomPrompt = "中文偏好不应进入系统提示词。"

	engine := NewStrategyEngine(&cfg)
	prompt := engine.BuildSystemPrompt(30, "balanced")

	required := []string{
		"Data Dictionary & Trading Rules",
		"You are a professional Hyperliquid USDC multi-asset trading AI",
		"Trading Frequency Awareness",
		"Entry Standards",
		"Decision Process",
	}
	for _, phrase := range required {
		if !strings.Contains(prompt, phrase) {
			t.Fatalf("English fallback prompt missing %q:\n%s", phrase, prompt)
		}
	}
	if containsCJK(prompt) {
		t.Fatalf("system prompt must be English-only, got CJK text:\n%s", prompt)
	}
}

func TestBuildSystemPromptDoesNotForceLongOnlyForSingleXYZ(t *testing.T) {
	prompt := buildXYZStockCustomPrompt("XYZ:INTC")

	required := []string{
		"DIRECTIONAL, SIGNAL-DRIVEN",
		"You may open long or short",
		"open_short",
	}
	for _, phrase := range required {
		if !strings.Contains(prompt, phrase) {
			t.Fatalf("single XYZ prompt missing %q:\n%s", phrase, prompt)
		}
	}

	forbidden := []string{
		"LONG-ONLY",
		"Do not short",
		"MUST open a long",
		"Probing > waiting",
	}
	for _, phrase := range forbidden {
		if strings.Contains(prompt, phrase) {
			t.Fatalf("single XYZ prompt still contains forced-long phrase %q:\n%s", phrase, prompt)
		}
	}
}

func containsCJK(text string) bool {
	for _, r := range text {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}
