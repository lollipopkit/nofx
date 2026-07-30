package store

import "testing"

func TestDefaultHyperMainStrategyDoesNotEnableNofxOSData(t *testing.T) {
	cfg := GetDefaultStrategyConfig("zh")
	assertHyperMainDefault(t, cfg)
	ind := cfg.Indicators
	if ind.NofxOSAPIKey != "" {
		t.Fatalf("default should not include a NofxOS API key for the built-in Hyperliquid strategy")
	}
	if ind.EnableQuantData || ind.EnableQuantOI || ind.EnableQuantNetflow || ind.EnableOIRanking || ind.EnableNetFlowRanking || ind.EnablePriceRanking {
		t.Fatalf("default Hyperliquid strategy must not enable NofxOS datasets: %+v", ind)
	}
	if !ind.EnableRawKlines {
		t.Fatalf("raw Hyperliquid klines must stay enabled")
	}
}

func TestHyperMainDefaultSurvivesClampAndNormalize(t *testing.T) {
	cfg := GetDefaultStrategyConfig("zh")
	cfg.CoinSource.UseAI500 = true
	cfg.ClampLimits()
	assertHyperMainDefault(t, cfg)
	if cfg.CoinSource.UseAI500 {
		t.Fatalf("Hyperliquid main strategy must clear stale AI500 flag: %+v", cfg.CoinSource)
	}
}

func TestEmptyCoinSourceInfersHyperMainNotAI500(t *testing.T) {
	cfg := GetDefaultStrategyConfig("zh")
	cfg.CoinSource = CoinSourceConfig{}
	cfg.NormalizeProductSchema()
	if cfg.CoinSource.SourceType != "hyper_main" || !cfg.CoinSource.UseHyperMain || cfg.CoinSource.HyperMainLimit != 30 {
		t.Fatalf("coin source = %+v, want inferred hyper_main top-30", cfg.CoinSource)
	}
}

func assertHyperMainDefault(t *testing.T, cfg StrategyConfig) {
	t.Helper()
	if cfg.CoinSource.SourceType != "hyper_main" || !cfg.CoinSource.UseHyperMain || cfg.CoinSource.HyperMainLimit != 20 {
		t.Fatalf("coin source = %+v, want Hyperliquid top-20-by-volume default", cfg.CoinSource)
	}
}
