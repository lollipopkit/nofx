package store

import (
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// attributionFixture wires up the three tables attribution spans.
type attributionFixture struct {
	db        *gorm.DB
	positions *PositionStore
	intents   *DecisionIntentStore
	links     *DecisionLinkStore
	builder   *PositionBuilder
}

func newAttributionFixture(t *testing.T) *attributionFixture {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}

	positions := NewPositionStore(db)
	if err := positions.InitTables(); err != nil {
		t.Fatalf("init position table: %v", err)
	}
	intents := NewDecisionIntentStore(db)
	if err := intents.initTables(); err != nil {
		t.Fatalf("init intent table: %v", err)
	}
	links := NewDecisionLinkStore(db)
	if err := links.initTables(); err != nil {
		t.Fatalf("init link table: %v", err)
	}

	return &attributionFixture{
		db:        db,
		positions: positions,
		intents:   intents,
		links:     links,
		builder:   NewPositionBuilder(positions),
	}
}

func (f *attributionFixture) newIntent(t *testing.T, cycleUID, symbol, side, action string, submittedAt int64) *DecisionIntent {
	t.Helper()
	intent := &DecisionIntent{
		TraderID:    "trader-1",
		ExchangeID:  "ex-1",
		CycleUID:    cycleUID,
		Symbol:      symbol,
		Side:        side,
		Action:      action,
		SubmittedAt: submittedAt,
	}
	if err := f.intents.Create(intent); err != nil {
		t.Fatalf("create intent: %v", err)
	}
	return intent
}

func (f *attributionFixture) fill(symbol, side, action string, qty, price, pnl float64, tradeTimeMs int64, tradeID string) TradeContext {
	return TradeContext{
		TraderID:     "trader-1",
		ExchangeID:   "ex-1",
		ExchangeType: "okx",
		Symbol:       symbol,
		Side:         side,
		Action:       action,
		Quantity:     qty,
		Price:        price,
		RealizedPnL:  pnl,
		TradeTimeMs:  tradeTimeMs,
		TradeID:      tradeID,
	}
}

func (f *attributionFixture) countLinks(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.db.Model(&PositionDecisionLink{}).Count(&n).Error; err != nil {
		t.Fatalf("count links: %v", err)
	}
	return n
}

func (f *attributionFixture) position(t *testing.T, symbol, side string) *TraderPosition {
	t.Helper()
	var pos TraderPosition
	if err := f.db.Where("trader_id = ? AND symbol = ? AND side = ?", "trader-1", symbol, side).
		Order("id DESC").First(&pos).Error; err != nil {
		t.Fatalf("load position: %v", err)
	}
	return &pos
}

// Gate re-runs ProcessTrade for known fills every 30s, so replaying a fill must
// not create extra rows or accumulate quantity.
func TestAttributeIsIdempotentAcrossReplays(t *testing.T) {
	f := newAttributionFixture(t)
	now := time.Now().UnixMilli()
	f.newIntent(t, "cycle-a", "BTCUSDT", "LONG", "open_long", now-1000)

	tc := f.fill("BTCUSDT", "LONG", "open_long", 1.0, 100, 0, now, "fill-1")
	for i := 0; i < 3; i++ {
		if err := f.builder.ProcessTradeCtx(tc); err != nil {
			t.Fatalf("process trade %d: %v", i, err)
		}
	}

	if got := f.countLinks(t); got != 1 {
		t.Fatalf("replaying one fill produced %d link rows, want 1", got)
	}

	var link PositionDecisionLink
	if err := f.db.First(&link).Error; err != nil {
		t.Fatalf("load link: %v", err)
	}
	if link.Quantity != 1.0 {
		t.Fatalf("link quantity = %v, want 1.0 (replays must not accumulate)", link.Quantity)
	}
}

// One order split into many fills (OKX routinely returns 9) must reconcile
// against the position, and the entry pointer must record only the first open.
func TestAttributeHandlesSplitFillsAndKeepsFirstEntryDecision(t *testing.T) {
	f := newAttributionFixture(t)
	now := time.Now().UnixMilli()
	intent := f.newIntent(t, "cycle-a", "BTCUSDT", "LONG", "open_long", now-1000)

	quantities := []float64{0.6683, 0.0717, 0.0002, 0.0002, 0.0002, 0.0001, 0.0001, 0.0001, 0.0001}
	var total float64
	for i, qty := range quantities {
		total += qty
		tc := f.fill("BTCUSDT", "LONG", "open_long", qty, 64855, 0, now+int64(i), "fill-"+string(rune('a'+i)))
		if err := f.builder.ProcessTradeCtx(tc); err != nil {
			t.Fatalf("process split fill %d: %v", i, err)
		}
	}

	if got := f.countLinks(t); got != int64(len(quantities)) {
		t.Fatalf("got %d link rows for %d fills", got, len(quantities))
	}

	var linkedQty float64
	if err := f.db.Model(&PositionDecisionLink{}).
		Where("role = ?", LinkRoleEntry).
		Select("COALESCE(SUM(quantity), 0)").Scan(&linkedQty).Error; err != nil {
		t.Fatalf("sum link quantity: %v", err)
	}

	pos := f.position(t, "BTCUSDT", "LONG")
	if diff := linkedQty - pos.EntryQuantity; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("linked quantity %v != position entry quantity %v", linkedQty, pos.EntryQuantity)
	}
	if pos.EntryIntentID != intent.ID {
		t.Fatalf("entry_intent_id = %d, want %d", pos.EntryIntentID, intent.ID)
	}

	// A later add must not steal the entry pointer.
	second := f.newIntent(t, "cycle-b", "BTCUSDT", "LONG", "open_long", now+10_000)
	tc := f.fill("BTCUSDT", "LONG", "open_long", 0.1, 65000, 0, now+11_000, "fill-add")
	if err := f.builder.ProcessTradeCtx(tc); err != nil {
		t.Fatalf("process add: %v", err)
	}
	pos = f.position(t, "BTCUSDT", "LONG")
	if pos.EntryIntentID != intent.ID {
		t.Fatalf("entry_intent_id was overwritten to %d (second intent %d); first open must win",
			pos.EntryIntentID, second.ID)
	}
}

// Partial closes each carry their own PnL, and the exit pointer tracks the last
// decision to close.
func TestAttributePartialClosesTrackLastExitDecision(t *testing.T) {
	f := newAttributionFixture(t)
	now := time.Now().UnixMilli()

	f.newIntent(t, "cycle-open", "ETHUSDT", "LONG", "open_long", now-5000)
	if err := f.builder.ProcessTradeCtx(f.fill("ETHUSDT", "LONG", "open_long", 1.0, 100, 0, now-4000, "open-1")); err != nil {
		t.Fatalf("open: %v", err)
	}

	closeB := f.newIntent(t, "cycle-b", "ETHUSDT", "LONG", "close_long", now-3000)
	if err := f.builder.ProcessTradeCtx(f.fill("ETHUSDT", "LONG", "close_long", 0.4, 110, 4, now-2900, "close-1")); err != nil {
		t.Fatalf("partial close: %v", err)
	}
	pos := f.position(t, "ETHUSDT", "LONG")
	if pos.ExitIntentID != closeB.ID {
		t.Fatalf("after partial close exit_intent_id = %d, want %d", pos.ExitIntentID, closeB.ID)
	}

	closeC := f.newIntent(t, "cycle-c", "ETHUSDT", "LONG", "close_long", now-1000)
	if err := f.builder.ProcessTradeCtx(f.fill("ETHUSDT", "LONG", "close_long", 0.6, 120, 12, now-900, "close-2")); err != nil {
		t.Fatalf("full close: %v", err)
	}

	pos = f.position(t, "ETHUSDT", "LONG")
	if pos.Status != "CLOSED" {
		t.Fatalf("position status = %s, want CLOSED", pos.Status)
	}
	if pos.ExitIntentID != closeC.ID {
		t.Fatalf("exit_intent_id = %d, want last closer %d", pos.ExitIntentID, closeC.ID)
	}

	var exitPnL float64
	if err := f.db.Model(&PositionDecisionLink{}).
		Where("role = ?", LinkRoleExit).
		Select("COALESCE(SUM(realized_pnl), 0)").Scan(&exitPnL).Error; err != nil {
		t.Fatalf("sum exit pnl: %v", err)
	}
	if diff := exitPnL - pos.RealizedPnL; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("sum of exit link PnL %v != position realized PnL %v", exitPnL, pos.RealizedPnL)
	}
}

// Order sync can finish before the cycle does, so links are written with
// decision_id 0 and bound afterwards.
func TestBindCyclePropagatesDecisionIDEverywhere(t *testing.T) {
	f := newAttributionFixture(t)
	now := time.Now().UnixMilli()
	intent := f.newIntent(t, "cycle-a", "BTCUSDT", "LONG", "open_long", now-1000)

	if err := f.builder.ProcessTradeCtx(f.fill("BTCUSDT", "LONG", "open_long", 1.0, 100, 0, now, "fill-1")); err != nil {
		t.Fatalf("process trade: %v", err)
	}

	var link PositionDecisionLink
	if err := f.db.First(&link).Error; err != nil {
		t.Fatalf("load link: %v", err)
	}
	if link.DecisionID != 0 {
		t.Fatalf("decision_id = %d before binding, want 0", link.DecisionID)
	}

	const decisionID = int64(4242)
	if err := f.intents.BindCycle("trader-1", "cycle-a", decisionID, 7); err != nil {
		t.Fatalf("bind intents: %v", err)
	}
	if err := f.links.BindCycle("trader-1", "cycle-a", decisionID); err != nil {
		t.Fatalf("bind links: %v", err)
	}
	if err := f.positions.BindCycleDecision("trader-1", "cycle-a", decisionID); err != nil {
		t.Fatalf("bind positions: %v", err)
	}

	reloaded, err := f.intents.GetByID(intent.ID)
	if err != nil || reloaded == nil {
		t.Fatalf("reload intent: %v", err)
	}
	if reloaded.DecisionID != decisionID || reloaded.CycleNumber != 7 {
		t.Fatalf("intent bound to decision %d cycle %d", reloaded.DecisionID, reloaded.CycleNumber)
	}
	if err := f.db.First(&link, link.ID).Error; err != nil {
		t.Fatalf("reload link: %v", err)
	}
	if link.DecisionID != decisionID {
		t.Fatalf("link decision_id = %d, want %d", link.DecisionID, decisionID)
	}
	if pos := f.position(t, "BTCUSDT", "LONG"); pos.EntryDecisionID != decisionID {
		t.Fatalf("position entry_decision_id = %d, want %d", pos.EntryDecisionID, decisionID)
	}

	outcome, err := f.links.GetDecisionOutcome("trader-1", decisionID)
	if err != nil {
		t.Fatalf("decision outcome: %v", err)
	}
	if len(outcome.EntryOutcomes) != 1 {
		t.Fatalf("got %d entry outcomes, want 1", len(outcome.EntryOutcomes))
	}
}

// A fill belongs to the most recent order preceding it; an older order for the
// same symbol is not a competing candidate.
func TestResolveForTradePrefersMostRecentPrecedingIntent(t *testing.T) {
	f := newAttributionFixture(t)
	now := time.Now().UnixMilli()
	f.newIntent(t, "cycle-a", "BTCUSDT", "LONG", "close_long", now-60_000)
	recent := f.newIntent(t, "cycle-b", "BTCUSDT", "LONG", "close_long", now-1000)

	intent, method, err := f.intents.ResolveForTrade(IntentQuery{
		TraderID:    "trader-1",
		Symbol:      "BTCUSDT",
		Side:        "LONG",
		Action:      "close_long",
		TradeTimeMs: now,
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if method != MatchTimeWindow {
		t.Fatalf("match method = %q, want %q", method, MatchTimeWindow)
	}
	if intent == nil || intent.ID != recent.ID {
		t.Fatalf("resolved intent = %v, want most recent preceding %d", intent, recent.ID)
	}
}

// Two orders submitted too close together to be told apart must not be guessed
// between: a wrong attribution is worse than a missing one.
func TestResolveForTradeLeavesAmbiguousFillsUnattributed(t *testing.T) {
	f := newAttributionFixture(t)
	now := time.Now().UnixMilli()
	f.newIntent(t, "cycle-a", "BTCUSDT", "LONG", "open_long", now-1000)
	f.newIntent(t, "cycle-b", "BTCUSDT", "LONG", "open_long", now-1000)

	intent, method, err := f.intents.ResolveForTrade(IntentQuery{
		TraderID:    "trader-1",
		Symbol:      "BTCUSDT",
		Side:        "LONG",
		Action:      "open_long",
		TradeTimeMs: now,
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if method != MatchAmbiguous {
		t.Fatalf("match method = %q, want %q", method, MatchAmbiguous)
	}
	if intent != nil {
		t.Fatalf("ambiguous match returned intent %d; must not guess", intent.ID)
	}

	if err := f.builder.ProcessTradeCtx(f.fill("BTCUSDT", "LONG", "open_long", 1.0, 100, 0, now, "fill-1")); err != nil {
		t.Fatalf("process trade: %v", err)
	}
	var link PositionDecisionLink
	if err := f.db.First(&link).Error; err != nil {
		t.Fatalf("load link: %v", err)
	}
	if link.DecisionID != 0 || link.IntentID != 0 {
		t.Fatalf("ambiguous link carried decision %d intent %d, want both 0", link.DecisionID, link.IntentID)
	}
	if link.MatchMethod != string(MatchAmbiguous) {
		t.Fatalf("match_method = %q, want %q", link.MatchMethod, MatchAmbiguous)
	}
	if pos := f.position(t, "BTCUSDT", "LONG"); pos.EntryDecisionID != 0 || pos.EntryIntentID != 0 {
		t.Fatalf("ambiguous fill wrote pointers onto the position")
	}
}

// Fills from the same cycle (one order, many fills) are not ambiguous.
func TestResolveForTradeAcceptsMultipleIntentsFromSameCycle(t *testing.T) {
	f := newAttributionFixture(t)
	now := time.Now().UnixMilli()
	f.newIntent(t, "cycle-a", "BTCUSDT", "LONG", "open_long", now-2000)
	f.newIntent(t, "cycle-a", "BTCUSDT", "LONG", "open_long", now-1000)

	intent, method, err := f.intents.ResolveForTrade(IntentQuery{
		TraderID:    "trader-1",
		Symbol:      "BTCUSDT",
		Side:        "LONG",
		Action:      "open_long",
		TradeTimeMs: now,
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if method != MatchTimeWindow || intent == nil {
		t.Fatalf("same-cycle candidates should resolve, got method %q intent %v", method, intent)
	}
}

// A close with no matching open position is recorded as an orphan so the
// condition is countable rather than only visible in a log line.
func TestOrphanCloseIsRecordedAndCounted(t *testing.T) {
	f := newAttributionFixture(t)
	now := time.Now().UnixMilli()
	f.newIntent(t, "cycle-a", "BTCUSDT", "LONG", "close_long", now-1000)

	if err := f.builder.ProcessTradeCtx(f.fill("BTCUSDT", "LONG", "close_long", 1.0, 100, 5, now, "fill-orphan")); err != nil {
		t.Fatalf("process orphan close: %v", err)
	}

	coverage, err := f.links.CoverageStats("trader-1", 0)
	if err != nil {
		t.Fatalf("coverage: %v", err)
	}
	if coverage.Orphans != 1 {
		t.Fatalf("orphans = %d, want 1", coverage.Orphans)
	}
	if coverage.TotalLinks != 1 {
		t.Fatalf("total links = %d, want 1", coverage.TotalLinks)
	}
}

// Attribution is optional: several harnesses migrate only trader_positions, and
// there the whole mechanism must degrade to a no-op instead of erroring.
func TestProcessTradeWorksWithoutAttributionTables(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	positions := NewPositionStore(db)
	if err := positions.InitTables(); err != nil {
		t.Fatalf("init position table: %v", err)
	}

	builder := NewPositionBuilder(positions)
	now := time.Now().UnixMilli()
	err = builder.ProcessTrade("trader-1", "ex-1", "okx", "BTCUSDT", "LONG", "open_long",
		1.0, 100, 0.1, 0, now, "fill-1")
	if err != nil {
		t.Fatalf("process trade without attribution tables: %v", err)
	}

	var count int64
	if err := db.Model(&TraderPosition{}).Count(&count).Error; err != nil {
		t.Fatalf("count positions: %v", err)
	}
	if count != 1 {
		t.Fatalf("position count = %d, want 1", count)
	}
}
