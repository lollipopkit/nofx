package store

import (
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newDrawdownFixture(t *testing.T) (*gorm.DB, *PositionStore) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	positions := NewPositionStore(db)
	if err := positions.InitTables(); err != nil {
		t.Fatalf("init position table: %v", err)
	}
	if err := db.AutoMigrate(&Trader{}, &EquitySnapshot{}); err != nil {
		t.Fatalf("migrate trader/equity tables: %v", err)
	}
	return db, positions
}

// The trader's recorded initial balance is authoritative — it is what the
// dashboard shows, so the stats must use the same baseline.
func TestResolveStartingEquityPrefersTraderInitialBalance(t *testing.T) {
	db, positions := newDrawdownFixture(t)

	if err := db.Create(&Trader{ID: "trader-1", UserID: "u1", Name: "t", InitialBalance: 1000}).Error; err != nil {
		t.Fatalf("create trader: %v", err)
	}
	if err := db.Create(&EquitySnapshot{TraderID: "trader-1", Timestamp: time.Now(), TotalEquity: 9999}).Error; err != nil {
		t.Fatalf("create equity snapshot: %v", err)
	}

	if got := positions.resolveStartingEquity([]string{"trader-1"}); got != 1000 {
		t.Fatalf("starting equity = %v, want 1000 (trader initial balance wins)", got)
	}
}

// When the trader row is gone or has no initial balance, fall back to the
// earliest equity snapshot.
func TestResolveStartingEquityFallsBackToEarliestSnapshot(t *testing.T) {
	db, positions := newDrawdownFixture(t)

	base := time.Now().Add(-2 * time.Hour)
	if err := db.Create(&EquitySnapshot{TraderID: "trader-1", Timestamp: base.Add(time.Hour), TotalEquity: 800}).Error; err != nil {
		t.Fatalf("create later snapshot: %v", err)
	}
	if err := db.Create(&EquitySnapshot{TraderID: "trader-1", Timestamp: base, TotalEquity: 500}).Error; err != nil {
		t.Fatalf("create earliest snapshot: %v", err)
	}

	if got := positions.resolveStartingEquity([]string{"trader-1"}); got != 500 {
		t.Fatalf("starting equity = %v, want 500 (earliest snapshot)", got)
	}
}

// With no baseline available the percentage must be suppressed rather than
// derived from an invented number.
func TestResolveStartingEquityReturnsZeroWhenUnknown(t *testing.T) {
	_, positions := newDrawdownFixture(t)

	if got := positions.resolveStartingEquity([]string{"trader-unknown"}); got != 0 {
		t.Fatalf("starting equity = %v, want 0 when nothing is known", got)
	}
}

func TestCalculateMaxDrawdownScalesWithBaseline(t *testing.T) {
	// Cumulative curve peaks at +100 then drops to -50, so the peak-to-trough
	// drop is 150 regardless of baseline.
	pnls := []float64{100, -150, 20}

	pct, abs := calculateMaxDrawdownFromPnls(pnls, 1000)
	if abs != 150 {
		t.Fatalf("absolute drawdown = %v, want 150", abs)
	}
	// Peak equity 1100, trough 950 → 13.6%.
	if pct < 13.6 || pct > 13.7 {
		t.Fatalf("drawdown pct on 1000 baseline = %v, want ~13.64", pct)
	}

	// The old hardcoded 10000 baseline understates the same drawdown ~7x, which
	// is what made this number misleading on small accounts.
	pctBig, _ := calculateMaxDrawdownFromPnls(pnls, 10000)
	if pctBig >= pct {
		t.Fatalf("larger baseline should yield smaller pct, got %v vs %v", pctBig, pct)
	}

	pctUnknown, absUnknown := calculateMaxDrawdownFromPnls(pnls, 0)
	if pctUnknown != 0 {
		t.Fatalf("unknown baseline must suppress pct, got %v", pctUnknown)
	}
	if absUnknown != 150 {
		t.Fatalf("absolute drawdown must survive an unknown baseline, got %v", absUnknown)
	}
}
