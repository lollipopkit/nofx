package store

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newProposalFixture(t *testing.T) *StrategyProposalStore {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	proposals := NewStrategyProposalStore(db)
	if err := proposals.initTables(); err != nil {
		t.Fatalf("init proposal tables: %v", err)
	}
	return proposals
}

func testConfig() *StrategyConfig {
	cfg := GetDefaultStrategyConfig("en")
	cfg.RiskControl.MinConfidence = 78
	cfg.RiskControl.AltcoinMaxLeverage = 10
	return &cfg
}

// Anything not on the whitelist must be unreachable. A generic dotted-path
// setter is how "propose max_positions" quietly becomes "propose custom_prompt".
func TestProposalRejectsNonWhitelistedParam(t *testing.T) {
	proposals := newProposalFixture(t)

	_, err := proposals.Create(&StrategyProposal{
		TraderID:      "t1",
		Param:         "custom_prompt",
		ProposedValue: "1",
	})
	if err == nil {
		t.Fatal("a parameter outside the whitelist must be refused")
	}
}

func TestProposalWhitelistCoversOnlyRiskControl(t *testing.T) {
	for name := range ProposableParams {
		if len(name) < len("risk_control.") || name[:len("risk_control.")] != "risk_control." {
			t.Fatalf("proposable parameter %q is outside risk_control", name)
		}
	}
}

// A value beyond the allowed range is pulled to the boundary and the original
// is recorded, so the reviewer can see the model asked for more.
func TestProposalClampsOutOfRangeValue(t *testing.T) {
	proposals := newProposalFixture(t)

	saved, err := proposals.Create(&StrategyProposal{
		TraderID:      "t1",
		Param:         "risk_control.altcoin_max_leverage",
		CurrentValue:  "10",
		ProposedValue: "500",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if saved.ProposedValue != "20" {
		t.Fatalf("proposed value = %q, want it clamped to the max 20", saved.ProposedValue)
	}
	if saved.ClampedFrom != "500" {
		t.Fatalf("clamped_from = %q, want the original 500 recorded", saved.ClampedFrom)
	}
}

// Approving several proposals for the same parameter in sequence would compound
// changes the reviewer judged one at a time.
func TestOnlyOnePendingProposalPerParam(t *testing.T) {
	proposals := newProposalFixture(t)

	first, err := proposals.Create(&StrategyProposal{
		TraderID: "t1", Param: "risk_control.min_confidence",
		CurrentValue: "78", ProposedValue: "82",
	})
	if err != nil || first == nil {
		t.Fatalf("first create: %v", err)
	}

	second, err := proposals.Create(&StrategyProposal{
		TraderID: "t1", Param: "risk_control.min_confidence",
		CurrentValue: "78", ProposedValue: "85",
	})
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	if second != nil {
		t.Fatal("a second pending proposal for the same parameter must be refused")
	}
}

func TestApplyProposalWritesTheValue(t *testing.T) {
	cfg := testConfig()
	proposal := &StrategyProposal{
		Param:        "risk_control.min_confidence",
		CurrentValue: "78", ProposedValue: "82",
	}

	if err := ApplyProposal(cfg, proposal); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if cfg.RiskControl.MinConfidence != 82 {
		t.Fatalf("min_confidence = %d, want 82", cfg.RiskControl.MinConfidence)
	}
}

// The classic lost update: the strategy moved between proposal and approval, so
// applying would silently revert whatever the user changed.
func TestApplyProposalRefusesWhenStrategyChangedSince(t *testing.T) {
	cfg := testConfig()
	proposal := &StrategyProposal{
		Param:        "risk_control.min_confidence",
		CurrentValue: "78", ProposedValue: "82",
	}

	// The user edited the strategy in the meantime.
	cfg.RiskControl.MinConfidence = 90

	err := ApplyProposal(cfg, proposal)
	if err == nil {
		t.Fatal("applying a stale proposal must be refused")
	}
	if cfg.RiskControl.MinConfidence != 90 {
		t.Fatalf("the user's own value was overwritten: %d", cfg.RiskControl.MinConfidence)
	}
}

// Even if a proposal somehow carries an out-of-range value, apply re-checks it —
// the whitelist may have tightened since the proposal was written.
func TestApplyProposalRechecksRangeAtApplyTime(t *testing.T) {
	cfg := testConfig()
	proposal := &StrategyProposal{
		Param:        "risk_control.altcoin_max_leverage",
		CurrentValue: "10", ProposedValue: "125",
	}

	if err := ApplyProposal(cfg, proposal); err == nil {
		t.Fatal("an out-of-range value must be refused at apply time")
	}
	if cfg.RiskControl.AltcoinMaxLeverage != 10 {
		t.Fatalf("leverage was modified despite rejection: %d", cfg.RiskControl.AltcoinMaxLeverage)
	}
}

// ClampLimits is the last backstop: whatever is written, the engine's own limits
// still bound the persisted config.
func TestApplyProposalStillClampsThroughEngineLimits(t *testing.T) {
	cfg := testConfig()
	proposal := &StrategyProposal{
		Param:        "risk_control.max_positions",
		CurrentValue: "2", ProposedValue: "10",
	}
	cfg.RiskControl.MaxPositions = 2

	if err := ApplyProposal(cfg, proposal); err != nil {
		t.Fatalf("apply: %v", err)
	}

	clamped := *cfg
	clamped.ClampLimits()
	if cfg.RiskControl.MaxPositions != clamped.RiskControl.MaxPositions {
		t.Fatalf("apply did not leave the config in a clamped state: %d vs %d",
			cfg.RiskControl.MaxPositions, clamped.RiskControl.MaxPositions)
	}
}

// The UI needs to know whether a change loosens or tightens risk so it can ask
// for extra confirmation on the dangerous direction.
func TestRiskDirectionReflectsLooseningVsTightening(t *testing.T) {
	leverage := ProposableParams["risk_control.altcoin_max_leverage"]
	if got := leverage.RiskDirection(10, 20); got != RiskDirectionUp {
		t.Fatalf("raising leverage should be %q, got %q", RiskDirectionUp, got)
	}
	if got := leverage.RiskDirection(10, 5); got != RiskDirectionDown {
		t.Fatalf("lowering leverage should be %q, got %q", RiskDirectionDown, got)
	}

	// Confidence works the other way: a higher threshold is more selective.
	confidence := ProposableParams["risk_control.min_confidence"]
	if got := confidence.RiskDirection(78, 85); got != RiskDirectionDown {
		t.Fatalf("raising the confidence floor should reduce risk, got %q", got)
	}
	if got := confidence.RiskDirection(78, 60); got != RiskDirectionUp {
		t.Fatalf("lowering the confidence floor should raise risk, got %q", got)
	}
}

func TestExpireStaleMarksOldPendingProposals(t *testing.T) {
	proposals := newProposalFixture(t)

	saved, err := proposals.Create(&StrategyProposal{
		TraderID: "t1", Param: "risk_control.min_confidence",
		CurrentValue: "78", ProposedValue: "82",
	})
	if err != nil || saved == nil {
		t.Fatalf("create: %v", err)
	}

	if err := proposals.db.Model(&StrategyProposal{}).Where("id = ?", saved.ID).
		Update("expires_at", 1).Error; err != nil {
		t.Fatalf("backdate: %v", err)
	}

	n, err := proposals.ExpireStale("t1")
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if n != 1 {
		t.Fatalf("expired %d proposals, want 1", n)
	}
}

// The snapshot is taken from the trader's clamped in-memory config, but approval
// reads straight from ParseConfig, which is not clamped. Without clamping first,
// any strategy row holding an unclamped value (a missing field parses as 0)
// would fail the snapshot check forever and be permanently unapprovable.
func TestApplyProposalClampsBeforeComparingSnapshot(t *testing.T) {
	cfg := testConfig()
	// Simulate a stored config whose value is out of range — e.g. the field was
	// absent from the JSON and parsed as zero.
	cfg.RiskControl.MinPositionSize = 0

	clamped := *cfg
	clamped.ClampLimits()
	snapshot := clamped.RiskControl.MinPositionSize
	if snapshot == 0 {
		t.Skip("ClampLimits does not raise a zero min_position_size; nothing to assert")
	}

	proposal := &StrategyProposal{
		Param:        "risk_control.min_position_size",
		CurrentValue: formatNumeric(snapshot, "float"),
		// Stay inside the allowed range.
		ProposedValue: formatNumeric(snapshot+1, "float"),
	}

	if err := ApplyProposal(cfg, proposal); err != nil {
		t.Fatalf("apply should succeed once the config is clamped to match the snapshot: %v", err)
	}
}
