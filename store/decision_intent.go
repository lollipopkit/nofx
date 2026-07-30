package store

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// Intent sources.
const (
	IntentSourceAIDecision  = "ai_decision"
	IntentSourceRiskControl = "risk_control"
	IntentSourceManual      = "manual"
)

// MatchMethod records how confidently a fill was attributed back to a decision.
// It is stored on every link row so that downstream analysis (and the learning
// pipeline in particular) can filter by attribution quality instead of treating
// a guess and an exact match as the same evidence.
type MatchMethod string

const (
	MatchExactOrderID      MatchMethod = "exact_order_id"
	MatchTimeWindow        MatchMethod = "time_window"
	MatchAmbiguous         MatchMethod = "ambiguous"
	MatchBackfillHeuristic MatchMethod = "backfill_heuristic"
)

// Time window used when falling back from exact order-id matching.
//
// A fill belongs to the most recent order submitted before it, so preceding
// intents are always preferred. The forward allowance only covers clock skew
// between the local submit timestamp and the exchange's trade timestamp, and is
// therefore deliberately short — a generous forward window would let a later
// order claim an earlier order's fill.
const (
	intentMatchLookbackMs = int64(5 * 60 * 1000)
	intentMatchForwardMs  = int64(30 * 1000)
	// Two orders for the same symbol/side/action submitted this close together
	// cannot be told apart by timestamp.
	intentMatchAmbiguityMs = int64(1000)
)

// DecisionIntent records one order submission caused by an AI decision (or by
// risk control). It exists to bridge a timing gap: the decision context lives in
// the synchronous order-placement path, while trader_positions rows are created
// tens of seconds later by the asynchronous OrderSync goroutine, and the two
// share no memory. Writing an intent at submit time lets OrderSync look it up
// when the fill finally arrives.
//
// The row is written before the decision record itself exists, so it is keyed by
// CycleUID (generated at cycle start) and has DecisionID backfilled by BindCycle
// once LogDecision has assigned an ID.
type DecisionIntent struct {
	ID           int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	TraderID     string `gorm:"column:trader_id;not null;index:idx_intents_lookup,priority:1" json:"trader_id"`
	ExchangeID   string `gorm:"column:exchange_id;not null;default:''" json:"exchange_id"`
	ExchangeType string `gorm:"column:exchange_type;not null;default:''" json:"exchange_type"`

	CycleUID    string `gorm:"column:cycle_uid;not null;default:'';index:idx_intents_cycle_uid" json:"cycle_uid"`
	DecisionID  int64  `gorm:"column:decision_id;not null;default:0;index:idx_intents_decision" json:"decision_id"`
	CycleNumber int    `gorm:"column:cycle_number;not null;default:0" json:"cycle_number"`
	// ActionIndex points at decision_records.decisions[i], which is what makes it
	// possible to recover the exact reasoning text behind this order.
	ActionIndex int    `gorm:"column:action_index;not null;default:0" json:"action_index"`
	Source      string `gorm:"column:source;not null;default:'ai_decision'" json:"source"`

	Symbol string `gorm:"column:symbol;not null;index:idx_intents_lookup,priority:2" json:"symbol"`
	Side   string `gorm:"column:side;not null;index:idx_intents_lookup,priority:3" json:"side"`
	Action string `gorm:"column:action;not null" json:"action"`

	IntendedQuantity float64 `gorm:"column:intended_quantity;default:0" json:"intended_quantity"`
	IntendedPrice    float64 `gorm:"column:intended_price;default:0" json:"intended_price"`
	Leverage         int     `gorm:"column:leverage;default:0" json:"leverage"`

	// SubmittedOrderID is deliberately a string: OKX, Hyperliquid, Bybit and Gate
	// all return string order ids, which is why the legacy int64
	// DecisionAction.OrderID is permanently 0 for them.
	SubmittedOrderID string `gorm:"column:submitted_order_id;not null;default:''" json:"submitted_order_id"`
	SubmittedAt      int64  `gorm:"column:submitted_at;not null;index:idx_intents_lookup,priority:4" json:"submitted_at"` // Unix milliseconds UTC

	CreatedAt int64 `gorm:"column:created_at" json:"created_at"` // Unix milliseconds UTC
	UpdatedAt int64 `gorm:"column:updated_at" json:"updated_at"` // Unix milliseconds UTC
}

// TableName returns the table name
func (DecisionIntent) TableName() string { return "decision_trade_intents" }

// DecisionIntentStore stores order-submission intents.
type DecisionIntentStore struct {
	db *gorm.DB

	availableOnce sync.Once
	available     bool
}

// NewDecisionIntentStore creates a new DecisionIntentStore
func NewDecisionIntentStore(db *gorm.DB) *DecisionIntentStore {
	return &DecisionIntentStore{db: db}
}

// initTables initializes intent tables
func (s *DecisionIntentStore) initTables() error {
	// For PostgreSQL with existing table, skip AutoMigrate
	if s.db.Dialector.Name() == "postgres" {
		var tableExists int64
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'decision_trade_intents'`).Scan(&tableExists)
		if tableExists > 0 {
			return nil
		}
	}
	return s.db.AutoMigrate(&DecisionIntent{})
}

// isAvailable reports whether the table exists. Attribution is a strictly
// optional side channel: several test harnesses migrate only trader_positions,
// and in those the whole store degrades to a no-op rather than erroring on every
// trade. The probe is cached because it runs on the trade-processing hot path.
func (s *DecisionIntentStore) isAvailable() bool {
	s.availableOnce.Do(func() {
		s.available = s.db.Migrator().HasTable(&DecisionIntent{})
	})
	return s.available
}

// Create inserts an intent and backfills its ID.
func (s *DecisionIntentStore) Create(intent *DecisionIntent) error {
	if intent == nil {
		return fmt.Errorf("intent is nil")
	}
	if !s.isAvailable() {
		return nil
	}

	nowMs := time.Now().UTC().UnixMilli()
	if intent.SubmittedAt == 0 {
		intent.SubmittedAt = nowMs
	}
	intent.CreatedAt = nowMs
	intent.UpdatedAt = nowMs
	if intent.Source == "" {
		intent.Source = IntentSourceAIDecision
	}
	intent.Symbol = strings.ToUpper(strings.TrimSpace(intent.Symbol))
	intent.Side = strings.ToUpper(strings.TrimSpace(intent.Side))

	// Omit ID so PostgreSQL uses its sequence instead of inserting an explicit 0.
	if err := s.db.Omit("ID").Create(intent).Error; err != nil {
		return fmt.Errorf("failed to create decision intent: %w", err)
	}
	return nil
}

// BindCycle backfills decision_id/cycle_number onto every intent written during
// the given cycle. Called once the decision record has been persisted and its ID
// is known.
func (s *DecisionIntentStore) BindCycle(traderID, cycleUID string, decisionID int64, cycleNumber int) error {
	if !s.isAvailable() || cycleUID == "" || decisionID == 0 {
		return nil
	}
	return s.db.Model(&DecisionIntent{}).
		Where("trader_id = ? AND cycle_uid = ? AND decision_id = 0", traderID, cycleUID).
		Updates(map[string]interface{}{
			"decision_id":  decisionID,
			"cycle_number": cycleNumber,
			"updated_at":   time.Now().UTC().UnixMilli(),
		}).Error
}

// IntentQuery describes a fill that needs to be attributed back to an intent.
type IntentQuery struct {
	TraderID string
	Symbol   string
	Side     string
	Action   string
	// ExchangeOrderID is the real exchange order id when the caller has it.
	// Empty means only the time-window path is available.
	ExchangeOrderID string
	TradeTimeMs     int64
}

// ResolveForTrade finds the intent that most likely produced a fill.
//
// Ambiguity is deliberately NOT resolved by guessing: when several intents from
// different decisions could explain the same fill, this returns a nil intent with
// MatchAmbiguous so the caller records an unattributed link. A wrong attribution
// is far more damaging than a missing one — it silently poisons the learning
// signal and cannot be told apart from a correct one after the fact.
func (s *DecisionIntentStore) ResolveForTrade(q IntentQuery) (*DecisionIntent, MatchMethod, error) {
	if !s.isAvailable() {
		return nil, "", nil
	}

	symbol := strings.ToUpper(strings.TrimSpace(q.Symbol))
	side := strings.ToUpper(strings.TrimSpace(q.Side))

	if orderID := strings.TrimSpace(q.ExchangeOrderID); orderID != "" {
		var exact DecisionIntent
		err := s.db.Where("trader_id = ? AND submitted_order_id = ? AND submitted_order_id != ''", q.TraderID, orderID).
			Order("submitted_at DESC").First(&exact).Error
		if err == nil {
			return &exact, MatchExactOrderID, nil
		}
		if err != gorm.ErrRecordNotFound {
			return nil, "", fmt.Errorf("failed to resolve intent by order id: %w", err)
		}
	}

	// Preferred: the most recent order submitted at or before the fill.
	var preceding []DecisionIntent
	err := s.db.Where(
		"trader_id = ? AND symbol = ? AND side = ? AND action = ? AND submitted_at >= ? AND submitted_at <= ?",
		q.TraderID, symbol, side, q.Action,
		q.TradeTimeMs-intentMatchLookbackMs,
		q.TradeTimeMs,
	).Order("submitted_at DESC").Limit(2).Find(&preceding).Error
	if err != nil {
		return nil, "", fmt.Errorf("failed to resolve intent by time window: %w", err)
	}

	if len(preceding) > 0 {
		best := preceding[0]
		// Only a near-simultaneous order from a different cycle is genuinely
		// indistinguishable. An older one is simply an earlier order that this
		// fill does not belong to.
		if len(preceding) > 1 {
			other := preceding[1]
			if other.CycleUID != best.CycleUID && best.SubmittedAt-other.SubmittedAt <= intentMatchAmbiguityMs {
				return nil, MatchAmbiguous, nil
			}
		}
		return &best, MatchTimeWindow, nil
	}

	// Fallback: the exchange timestamped the fill slightly before our submit.
	var following []DecisionIntent
	err = s.db.Where(
		"trader_id = ? AND symbol = ? AND side = ? AND action = ? AND submitted_at > ? AND submitted_at <= ?",
		q.TraderID, symbol, side, q.Action,
		q.TradeTimeMs,
		q.TradeTimeMs+intentMatchForwardMs,
	).Order("submitted_at ASC").Limit(2).Find(&following).Error
	if err != nil {
		return nil, "", fmt.Errorf("failed to resolve intent by clock skew window: %w", err)
	}
	if len(following) == 0 {
		return nil, "", nil
	}
	best := following[0]
	if len(following) > 1 {
		other := following[1]
		if other.CycleUID != best.CycleUID && other.SubmittedAt-best.SubmittedAt <= intentMatchAmbiguityMs {
			return nil, MatchAmbiguous, nil
		}
	}
	return &best, MatchTimeWindow, nil
}

// GetByID loads a single intent.
func (s *DecisionIntentStore) GetByID(id int64) (*DecisionIntent, error) {
	if !s.isAvailable() || id == 0 {
		return nil, nil
	}
	var intent DecisionIntent
	err := s.db.Where("id = ?", id).First(&intent).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get intent %d: %w", id, err)
	}
	return &intent, nil
}

// GetByDecision returns every intent recorded for a decision.
func (s *DecisionIntentStore) GetByDecision(traderID string, decisionID int64) ([]*DecisionIntent, error) {
	if !s.isAvailable() {
		return nil, nil
	}
	var intents []*DecisionIntent
	err := s.db.Where("trader_id = ? AND decision_id = ?", traderID, decisionID).
		Order("action_index ASC").Find(&intents).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get intents by decision: %w", err)
	}
	return intents, nil
}

// CountUnbound counts intents that never got a decision id. A non-zero value is
// expected and bounded: it means the process died mid-cycle, after orders were
// submitted but before the decision record was written.
func (s *DecisionIntentStore) CountUnbound(traderID string) (int64, error) {
	if !s.isAvailable() {
		return 0, nil
	}
	var count int64
	err := s.db.Model(&DecisionIntent{}).
		Where("trader_id = ? AND decision_id = 0 AND source = ?", traderID, IntentSourceAIDecision).
		Count(&count).Error
	if err != nil {
		return 0, fmt.Errorf("failed to count unbound intents: %w", err)
	}
	return count, nil
}
