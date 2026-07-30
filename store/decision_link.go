package store

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Link roles.
const (
	LinkRoleEntry = "entry"
	LinkRoleExit  = "exit"
)

// PositionDecisionLink attributes a single exchange fill to the decision that
// caused it.
//
// The granularity is one row per fill rather than one row per (position,
// decision) pair, for two reasons:
//
//  1. Exchanges split one order into many fills (OKX routinely returns 9 for a
//     single market order), and per-fill rows reconcile against the position:
//     SUM(entry quantities) must equal position.entry_quantity.
//  2. Gate's order sync re-runs ProcessTrade for already-known close fills every
//     30 seconds. An aggregated row with accumulation would grow without bound;
//     per-fill rows plus the unique index below make replay a no-op.
type PositionDecisionLink struct {
	ID         int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	TraderID   string `gorm:"column:trader_id;not null;index:idx_links_trader" json:"trader_id"`
	ExchangeID string `gorm:"column:exchange_id;not null;default:'';uniqueIndex:idx_links_fill_unique,priority:1" json:"exchange_id"`

	// PositionID is 0 for orphan fills — a close that found no matching open
	// position. Those are kept rather than dropped so the existing "position
	// stuck in OPEN" bug shows up in CoverageStats instead of only in a log line.
	PositionID int64  `gorm:"column:position_id;not null;default:0;index:idx_links_position" json:"position_id"`
	IntentID   int64  `gorm:"column:intent_id;not null;default:0;index:idx_links_intent" json:"intent_id"`
	DecisionID int64  `gorm:"column:decision_id;not null;default:0;index:idx_links_decision" json:"decision_id"`
	CycleUID   string `gorm:"column:cycle_uid;not null;default:'';index:idx_links_cycle_uid" json:"cycle_uid"`

	Role string `gorm:"column:role;not null;uniqueIndex:idx_links_fill_unique,priority:3" json:"role"`
	// ExchangeTradeID is the fill id, which is what every order-sync path already
	// threads through. It is the idempotency key.
	ExchangeTradeID string `gorm:"column:exchange_trade_id;not null;default:'';uniqueIndex:idx_links_fill_unique,priority:2" json:"exchange_trade_id"`

	Symbol      string  `gorm:"column:symbol;not null;default:''" json:"symbol"`
	Side        string  `gorm:"column:side;not null;default:''" json:"side"`
	Quantity    float64 `gorm:"column:quantity;default:0" json:"quantity"`
	Price       float64 `gorm:"column:price;default:0" json:"price"`
	Fee         float64 `gorm:"column:fee;default:0" json:"fee"`
	RealizedPnL float64 `gorm:"column:realized_pnl;default:0" json:"realized_pnl"`
	TradeTimeMs int64   `gorm:"column:trade_time_ms;not null;default:0;index:idx_links_trade_time" json:"trade_time_ms"`

	MatchMethod string `gorm:"column:match_method;not null;default:''" json:"match_method"`

	CreatedAt int64 `gorm:"column:created_at" json:"created_at"` // Unix milliseconds UTC
}

// TableName returns the table name
func (PositionDecisionLink) TableName() string { return "position_decision_links" }

// DecisionEntryOutcome is how one position that a decision opened finally ended.
type DecisionEntryOutcome struct {
	PositionID    int64   `json:"position_id"`
	Symbol        string  `json:"symbol"`
	Side          string  `json:"side"`
	Status        string  `json:"status"`
	EntryQuantity float64 `json:"entry_quantity"`
	// AttributedQuantity is how much of the position this decision opened. It is
	// less than EntryQuantity only when a later decision added to the position.
	AttributedQuantity float64 `json:"attributed_quantity"`
	Share              float64 `json:"share"`
	RealizedPnL        float64 `json:"realized_pnl"`
	// AttributedPnL is RealizedPnL scaled by Share. It is an approximation and is
	// only meaningful for CLOSED positions.
	AttributedPnL float64 `json:"attributed_pnl"`
	ExitTime      int64   `json:"exit_time"`
	CloseReason   string  `json:"close_reason"`
	MatchMethod   string  `json:"match_method"`
}

// DecisionOutcome answers "did the reasoning in this decision make or lose money".
//
// Entry and exit outcomes are reported separately on purpose: they judge
// different things. EntryOutcomes judges the decision to open; ExitRealizedPnL
// judges the decision to close. Most exits are not made by the AI at all (risk
// control, exchange-side stop loss / take profit), so a decision with entry
// outcomes and no exit PnL is the normal case, not a gap.
type DecisionOutcome struct {
	DecisionID        int64                  `json:"decision_id"`
	TraderID          string                 `json:"trader_id"`
	CycleNumber       int                    `json:"cycle_number"`
	EntryOutcomes     []DecisionEntryOutcome `json:"entry_outcomes"`
	ExitRealizedPnL   float64                `json:"exit_realized_pnl"`
	ExitFillCount     int                    `json:"exit_fill_count"`
	UnresolvedIntents int                    `json:"unresolved_intents"`
}

// AttributionCoverage reports how well fills are being tied back to decisions.
// It is the health metric for the whole attribution mechanism: a rising
// ambiguous ratio means the time-window fallback is being asked to do too much.
type AttributionCoverage struct {
	TotalLinks     int64            `json:"total_links"`
	ByMethod       map[string]int64 `json:"by_method"`
	Attributed     int64            `json:"attributed"`
	Unattributed   int64            `json:"unattributed"`
	Orphans        int64            `json:"orphans"`
	UnboundIntents int64            `json:"unbound_intents"`
}

// DecisionLinkStore stores fill-to-decision attributions.
type DecisionLinkStore struct {
	db *gorm.DB

	availableOnce sync.Once
	available     bool
}

// NewDecisionLinkStore creates a new DecisionLinkStore
func NewDecisionLinkStore(db *gorm.DB) *DecisionLinkStore {
	return &DecisionLinkStore{db: db}
}

// initTables initializes link tables
func (s *DecisionLinkStore) initTables() error {
	// For PostgreSQL with existing table, skip AutoMigrate
	if s.db.Dialector.Name() == "postgres" {
		var tableExists int64
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'position_decision_links'`).Scan(&tableExists)
		if tableExists > 0 {
			return nil
		}
	}
	return s.db.AutoMigrate(&PositionDecisionLink{})
}

// isAvailable reports whether the table exists — see DecisionIntentStore.isAvailable.
func (s *DecisionLinkStore) isAvailable() bool {
	s.availableOnce.Do(func() {
		s.available = s.db.Migrator().HasTable(&PositionDecisionLink{})
	})
	return s.available
}

// Attribute records one fill. Re-recording the same fill is a no-op, which is
// what makes replaying order sync safe.
func (s *DecisionLinkStore) Attribute(link *PositionDecisionLink) error {
	if link == nil {
		return fmt.Errorf("link is nil")
	}
	if !s.isAvailable() {
		return nil
	}
	if strings.TrimSpace(link.ExchangeTradeID) == "" {
		// Without an idempotency key a replay would duplicate the row, so skip
		// rather than write something that cannot be deduplicated.
		return nil
	}

	link.CreatedAt = time.Now().UTC().UnixMilli()
	link.Symbol = strings.ToUpper(strings.TrimSpace(link.Symbol))
	link.Side = strings.ToUpper(strings.TrimSpace(link.Side))

	err := s.db.Omit("ID").Clauses(clause.OnConflict{DoNothing: true}).Create(link).Error
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") || strings.Contains(err.Error(), "duplicate key") {
			return nil
		}
		return fmt.Errorf("failed to attribute fill: %w", err)
	}
	return nil
}

// BindCycle backfills decision_id onto links written before the decision record
// existed (order sync can complete before the cycle does).
func (s *DecisionLinkStore) BindCycle(traderID, cycleUID string, decisionID int64) error {
	if !s.isAvailable() || cycleUID == "" || decisionID == 0 {
		return nil
	}
	return s.db.Model(&PositionDecisionLink{}).
		Where("trader_id = ? AND cycle_uid = ? AND decision_id = 0", traderID, cycleUID).
		Update("decision_id", decisionID).Error
}

// linkAggregate is one position's worth of links for a single decision.
type linkAggregate struct {
	PositionID  int64
	Quantity    float64
	RealizedPnL float64
	MatchMethod string
	Count       int
}

// GetDecisionOutcome answers "did this decision's reasoning make or lose money".
func (s *DecisionLinkStore) GetDecisionOutcome(traderID string, decisionID int64) (*DecisionOutcome, error) {
	outcome := &DecisionOutcome{
		DecisionID:    decisionID,
		TraderID:      traderID,
		EntryOutcomes: []DecisionEntryOutcome{},
	}
	if !s.isAvailable() || decisionID == 0 {
		return outcome, nil
	}

	var links []PositionDecisionLink
	err := s.db.Where("trader_id = ? AND decision_id = ?", traderID, decisionID).
		Order("trade_time_ms ASC").Find(&links).Error
	if err != nil {
		return nil, fmt.Errorf("failed to load decision links: %w", err)
	}

	entries := map[int64]*linkAggregate{}
	order := []int64{}
	for _, link := range links {
		if link.Role == LinkRoleExit {
			outcome.ExitRealizedPnL += link.RealizedPnL
			outcome.ExitFillCount++
			continue
		}
		if link.PositionID == 0 {
			continue
		}
		agg, ok := entries[link.PositionID]
		if !ok {
			agg = &linkAggregate{PositionID: link.PositionID, MatchMethod: link.MatchMethod}
			entries[link.PositionID] = agg
			order = append(order, link.PositionID)
		}
		agg.Quantity += link.Quantity
		agg.Count++
		// Report the weakest attribution seen for this position — a single guessed
		// fill makes the whole grouping less trustworthy.
		if link.MatchMethod == string(MatchAmbiguous) || agg.MatchMethod == "" {
			agg.MatchMethod = link.MatchMethod
		}
	}

	for _, positionID := range order {
		agg := entries[positionID]
		var pos TraderPosition
		if err := s.db.Where("id = ?", positionID).First(&pos).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				continue
			}
			return nil, fmt.Errorf("failed to load position %d: %w", positionID, err)
		}

		entryQty := pos.EntryQuantity
		if entryQty == 0 {
			entryQty = pos.Quantity
		}
		share := 1.0
		if entryQty > 0 && agg.Quantity > 0 {
			share = agg.Quantity / entryQty
			if share > 1 {
				share = 1
			}
		}

		outcome.EntryOutcomes = append(outcome.EntryOutcomes, DecisionEntryOutcome{
			PositionID:         pos.ID,
			Symbol:             pos.Symbol,
			Side:               pos.Side,
			Status:             pos.Status,
			EntryQuantity:      entryQty,
			AttributedQuantity: agg.Quantity,
			Share:              share,
			RealizedPnL:        pos.RealizedPnL,
			AttributedPnL:      pos.RealizedPnL * share,
			ExitTime:           pos.ExitTime,
			CloseReason:        pos.CloseReason,
			MatchMethod:        agg.MatchMethod,
		})
	}

	// Intents with no fill at all: the order was rejected or never filled.
	var intents []DecisionIntent
	if err := s.db.Where("trader_id = ? AND decision_id = ?", traderID, decisionID).Find(&intents).Error; err == nil {
		linkedIntents := map[int64]bool{}
		for _, link := range links {
			if link.IntentID != 0 {
				linkedIntents[link.IntentID] = true
			}
		}
		for _, intent := range intents {
			if !linkedIntents[intent.ID] {
				outcome.UnresolvedIntents++
			}
		}
		if len(intents) > 0 {
			outcome.CycleNumber = intents[0].CycleNumber
		}
	}

	return outcome, nil
}

// GetCycleOutcomes returns outcomes for the most recently attributed decisions.
func (s *DecisionLinkStore) GetCycleOutcomes(traderID string, limit int) ([]*DecisionOutcome, error) {
	if !s.isAvailable() {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}

	var decisionIDs []int64
	err := s.db.Model(&PositionDecisionLink{}).
		Where("trader_id = ? AND decision_id != 0", traderID).
		Group("decision_id").
		Order("MAX(trade_time_ms) DESC").
		Limit(limit).
		Pluck("decision_id", &decisionIDs).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list attributed decisions: %w", err)
	}

	outcomes := make([]*DecisionOutcome, 0, len(decisionIDs))
	for _, decisionID := range decisionIDs {
		outcome, err := s.GetDecisionOutcome(traderID, decisionID)
		if err != nil {
			return nil, err
		}
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}

// CoverageStats reports attribution health since the given time.
func (s *DecisionLinkStore) CoverageStats(traderID string, sinceMs int64) (*AttributionCoverage, error) {
	coverage := &AttributionCoverage{ByMethod: map[string]int64{}}
	if !s.isAvailable() {
		return coverage, nil
	}

	var rows []struct {
		MatchMethod string
		Count       int64
	}
	err := s.db.Model(&PositionDecisionLink{}).
		Select("match_method, COUNT(*) as count").
		Where("trader_id = ? AND trade_time_ms >= ?", traderID, sinceMs).
		Group("match_method").Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to compute coverage: %w", err)
	}
	for _, row := range rows {
		coverage.ByMethod[row.MatchMethod] = row.Count
		coverage.TotalLinks += row.Count
	}

	base := s.db.Model(&PositionDecisionLink{}).Where("trader_id = ? AND trade_time_ms >= ?", traderID, sinceMs)
	if err := base.Session(&gorm.Session{}).Where("decision_id != 0").Count(&coverage.Attributed).Error; err != nil {
		return nil, fmt.Errorf("failed to count attributed links: %w", err)
	}
	if err := base.Session(&gorm.Session{}).Where("decision_id = 0").Count(&coverage.Unattributed).Error; err != nil {
		return nil, fmt.Errorf("failed to count unattributed links: %w", err)
	}
	if err := base.Session(&gorm.Session{}).Where("position_id = 0").Count(&coverage.Orphans).Error; err != nil {
		return nil, fmt.Errorf("failed to count orphan links: %w", err)
	}

	return coverage, nil
}
