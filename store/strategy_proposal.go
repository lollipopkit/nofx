package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// Proposal lifecycle.
const (
	ProposalPending     = "pending"
	ProposalApproved    = "approved"
	ProposalRejected    = "rejected"
	ProposalExpired     = "expired"
	ProposalSuperseded  = "superseded"
	ProposalApplyFailed = "apply_failed"
)

// Proposal provenance.
const (
	ProposalSourceBatch  = "batch_reflection"
	ProposalSourceManual = "manual"
)

// Which direction a parameter change moves risk. Drives the extra confirmation
// step in the UI: loosening a limit deserves more friction than tightening it.
const (
	RiskDirectionUp      = "up"
	RiskDirectionDown    = "down"
	RiskDirectionNeutral = "neutral"
)

// proposalTTL bounds how long a proposal stays actionable. Market conditions
// that justified it go stale, and so does the reasoning behind it.
const proposalTTL = 7 * 24 * time.Hour

// StrategyProposal is a proposed change to one strategy parameter, awaiting
// human review.
//
// AI can propose; only a person can apply. The row keeps everything needed to
// audit that decision after the fact, including full config snapshots.
type StrategyProposal struct {
	ID         int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	UserID     string `gorm:"column:user_id;not null;default:''" json:"user_id"`
	TraderID   string `gorm:"column:trader_id;not null;index:idx_proposals_trader" json:"trader_id"`
	StrategyID string `gorm:"column:strategy_id;not null;default:''" json:"strategy_id"`
	Source     string `gorm:"column:source;not null;default:'batch_reflection'" json:"source"`

	Param string `gorm:"column:param;not null" json:"param"`
	// CurrentValue is a snapshot taken when the proposal was made. It is
	// re-checked at approval time: if the strategy changed in between, applying
	// blindly would silently revert that change.
	CurrentValue  string `gorm:"column:current_value;not null;default:''" json:"current_value"`
	ProposedValue string `gorm:"column:proposed_value;not null;default:''" json:"proposed_value"`
	// ClampedFrom is non-empty when the model's original value exceeded the
	// allowed range and was pulled back to the boundary.
	ClampedFrom string `gorm:"column:clamped_from;not null;default:''" json:"clamped_from"`

	Rationale      string  `gorm:"column:rationale;not null;default:''" json:"rationale"`
	ExpectedEffect string  `gorm:"column:expected_effect;not null;default:''" json:"expected_effect"`
	RiskDirection  string  `gorm:"column:risk_direction;not null;default:'neutral'" json:"risk_direction"`
	Confidence     float64 `gorm:"column:confidence;default:0" json:"confidence"`

	EvidenceLessonIDs   string `gorm:"column:evidence_lesson_ids;not null;default:'[]'" json:"evidence_lesson_ids"`
	EvidencePositionIDs string `gorm:"column:evidence_position_ids;not null;default:'[]'" json:"evidence_position_ids"`

	Status     string `gorm:"column:status;not null;default:'pending';index:idx_proposals_status" json:"status"`
	ReviewedBy string `gorm:"column:reviewed_by;not null;default:''" json:"reviewed_by"`
	ReviewedAt int64  `gorm:"column:reviewed_at;default:0" json:"reviewed_at"`
	ReviewNote string `gorm:"column:review_note;not null;default:''" json:"review_note"`
	AppliedAt  int64  `gorm:"column:applied_at;default:0" json:"applied_at"`

	// Full config snapshots either side of the change — the audit trail.
	ConfigBefore string `gorm:"column:config_before;not null;default:''" json:"-"`
	ConfigAfter  string `gorm:"column:config_after;not null;default:''" json:"-"`

	ExpiresAt int64 `gorm:"column:expires_at;default:0" json:"expires_at"`
	CreatedAt int64 `gorm:"column:created_at" json:"created_at"`
	UpdatedAt int64 `gorm:"column:updated_at" json:"updated_at"`
}

// TableName returns the table name
func (StrategyProposal) TableName() string { return "strategy_proposals" }

// ParamSpec describes one parameter the AI may propose changing.
type ParamSpec struct {
	Kind          string // "int" or "float"
	Min           float64
	Max           float64
	RiskDirection func(current, proposed float64) string
	Get           func(cfg *StrategyConfig) float64
	Apply         func(cfg *StrategyConfig, value float64)
	Description   string
}

// higherIsRiskier is the common case: raising leverage, position ratios or
// margin usage all increase exposure.
func higherIsRiskier(current, proposed float64) string {
	switch {
	case proposed > current:
		return RiskDirectionUp
	case proposed < current:
		return RiskDirectionDown
	default:
		return RiskDirectionNeutral
	}
}

// higherIsSafer covers thresholds where a larger value means more selectivity.
func higherIsSafer(current, proposed float64) string {
	switch {
	case proposed > current:
		return RiskDirectionDown
	case proposed < current:
		return RiskDirectionUp
	default:
		return RiskDirectionNeutral
	}
}

// ProposableParams is the complete set of parameters the AI may propose
// changing, with explicit getters and setters.
//
// Deliberately NOT a reflection-based path-walker: a generic
// "set any field by dotted path" helper is how "propose max_positions" quietly
// becomes "propose custom_prompt", and custom_prompt can overwrite the safety
// wording in the system prompt. Everything here is a numeric risk-control knob;
// prompts, language, strategy type and grid settings are unreachable by design.
var ProposableParams = map[string]ParamSpec{
	"risk_control.min_confidence": {
		Kind: "int", Min: 50, Max: 95,
		RiskDirection: higherIsSafer,
		Get:           func(c *StrategyConfig) float64 { return float64(c.RiskControl.MinConfidence) },
		Apply:         func(c *StrategyConfig, v float64) { c.RiskControl.MinConfidence = int(v) },
		Description:   "Minimum AI confidence required to open a position",
	},
	"risk_control.min_risk_reward_ratio": {
		Kind: "float", Min: 1, Max: 10,
		RiskDirection: higherIsSafer,
		Get:           func(c *StrategyConfig) float64 { return c.RiskControl.MinRiskRewardRatio },
		Apply:         func(c *StrategyConfig, v float64) { c.RiskControl.MinRiskRewardRatio = v },
		Description:   "Minimum take-profit to stop-loss ratio",
	},
	"risk_control.max_positions": {
		Kind: "int", Min: 1, Max: 10,
		RiskDirection: higherIsRiskier,
		Get:           func(c *StrategyConfig) float64 { return float64(c.RiskControl.MaxPositions) },
		Apply:         func(c *StrategyConfig, v float64) { c.RiskControl.MaxPositions = int(v) },
		Description:   "Maximum simultaneous open positions",
	},
	"risk_control.btc_eth_max_leverage": {
		Kind: "int", Min: 1, Max: 20,
		RiskDirection: higherIsRiskier,
		Get:           func(c *StrategyConfig) float64 { return float64(c.RiskControl.BTCETHMaxLeverage) },
		Apply:         func(c *StrategyConfig, v float64) { c.RiskControl.BTCETHMaxLeverage = int(v) },
		Description:   "Maximum leverage on BTC/ETH",
	},
	"risk_control.altcoin_max_leverage": {
		Kind: "int", Min: 1, Max: 20,
		RiskDirection: higherIsRiskier,
		Get:           func(c *StrategyConfig) float64 { return float64(c.RiskControl.AltcoinMaxLeverage) },
		Apply:         func(c *StrategyConfig, v float64) { c.RiskControl.AltcoinMaxLeverage = int(v) },
		Description:   "Maximum leverage on altcoins",
	},
	"risk_control.btc_eth_max_position_value_ratio": {
		Kind: "float", Min: 0.1, Max: 10,
		RiskDirection: higherIsRiskier,
		Get:           func(c *StrategyConfig) float64 { return c.RiskControl.BTCETHMaxPositionValueRatio },
		Apply:         func(c *StrategyConfig, v float64) { c.RiskControl.BTCETHMaxPositionValueRatio = v },
		Description:   "BTC/ETH position value as a multiple of equity",
	},
	"risk_control.altcoin_max_position_value_ratio": {
		Kind: "float", Min: 0.1, Max: 10,
		RiskDirection: higherIsRiskier,
		Get:           func(c *StrategyConfig) float64 { return c.RiskControl.AltcoinMaxPositionValueRatio },
		Apply:         func(c *StrategyConfig, v float64) { c.RiskControl.AltcoinMaxPositionValueRatio = v },
		Description:   "Altcoin position value as a multiple of equity",
	},
	"risk_control.max_margin_usage": {
		Kind: "float", Min: 0.1, Max: 1,
		RiskDirection: higherIsRiskier,
		Get:           func(c *StrategyConfig) float64 { return c.RiskControl.MaxMarginUsage },
		Apply:         func(c *StrategyConfig, v float64) { c.RiskControl.MaxMarginUsage = v },
		Description:   "Maximum share of margin in use",
	},
	"risk_control.min_position_size": {
		Kind: "float", Min: 1, Max: 10000,
		RiskDirection: higherIsRiskier,
		Get:           func(c *StrategyConfig) float64 { return c.RiskControl.MinPositionSize },
		Apply:         func(c *StrategyConfig, v float64) { c.RiskControl.MinPositionSize = v },
		Description:   "Minimum position size in USDT",
	},
}

// ProposableParamNames returns the whitelist keys, sorted for stable prompts.
func ProposableParamNames() []string {
	names := make([]string, 0, len(ProposableParams))
	for name := range ProposableParams {
		names = append(names, name)
	}
	sortStrings(names)
	return names
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// StrategyProposalStore stores parameter change proposals.
type StrategyProposalStore struct {
	db *gorm.DB

	availableOnce sync.Once
	available     bool
}

// NewStrategyProposalStore creates a new StrategyProposalStore
func NewStrategyProposalStore(db *gorm.DB) *StrategyProposalStore {
	return &StrategyProposalStore{db: db}
}

func (s *StrategyProposalStore) initTables() error {
	if s.db.Dialector.Name() == "postgres" {
		var tableExists int64
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'strategy_proposals'`).Scan(&tableExists)
		if tableExists > 0 {
			return nil
		}
	}
	return s.db.AutoMigrate(&StrategyProposal{})
}

func (s *StrategyProposalStore) isAvailable() bool {
	s.availableOnce.Do(func() {
		s.available = s.db.Migrator().HasTable(&StrategyProposal{})
	})
	return s.available
}

// Available reports whether the proposals table exists.
func (s *StrategyProposalStore) Available() bool { return s.isAvailable() }

// Create records a proposal, refusing anything outside the whitelist or already
// pending for the same parameter.
func (s *StrategyProposalStore) Create(p *StrategyProposal) (*StrategyProposal, error) {
	if !s.isAvailable() || p == nil {
		return nil, nil
	}

	spec, ok := ProposableParams[p.Param]
	if !ok {
		return nil, fmt.Errorf("parameter %q is not proposable", p.Param)
	}

	proposed, err := parseNumeric(p.ProposedValue)
	if err != nil {
		return nil, fmt.Errorf("proposed value %q is not numeric", p.ProposedValue)
	}
	clamped := clampToSpec(proposed, spec)
	if clamped != proposed {
		p.ClampedFrom = formatNumeric(proposed, spec.Kind)
		p.ProposedValue = formatNumeric(clamped, spec.Kind)
	}

	// Only one open proposal per parameter — otherwise approving them in
	// sequence silently compounds changes the reviewer judged individually.
	var existing int64
	if err := s.db.Model(&StrategyProposal{}).
		Where("trader_id = ? AND param = ? AND status = ?", p.TraderID, p.Param, ProposalPending).
		Count(&existing).Error; err != nil {
		return nil, fmt.Errorf("failed to check pending proposals: %w", err)
	}
	if existing > 0 {
		return nil, nil
	}

	nowMs := time.Now().UTC().UnixMilli()
	p.Status = ProposalPending
	p.CreatedAt = nowMs
	p.UpdatedAt = nowMs
	p.ExpiresAt = nowMs + proposalTTL.Milliseconds()
	if p.Source == "" {
		p.Source = ProposalSourceBatch
	}
	if p.EvidenceLessonIDs == "" {
		p.EvidenceLessonIDs = "[]"
	}
	if p.EvidencePositionIDs == "" {
		p.EvidencePositionIDs = "[]"
	}

	if err := s.db.Omit("ID").Create(p).Error; err != nil {
		return nil, fmt.Errorf("failed to create proposal: %w", err)
	}
	return p, nil
}

// List returns proposals for the UI/API.
func (s *StrategyProposalStore) List(userID, traderID, status string, limit int) ([]StrategyProposal, error) {
	if !s.isAvailable() {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	query := s.db.Where("user_id = ?", userID)
	if traderID != "" {
		query = query.Where("trader_id = ?", traderID)
	}
	if status != "" {
		query = query.Where("status = ?", status)
	}
	var proposals []StrategyProposal
	if err := query.Order("id DESC").Limit(limit).Find(&proposals).Error; err != nil {
		return nil, fmt.Errorf("failed to list proposals: %w", err)
	}
	return proposals, nil
}

// Get loads one proposal, scoped to its owner.
func (s *StrategyProposalStore) Get(userID string, id int64) (*StrategyProposal, error) {
	if !s.isAvailable() {
		return nil, nil
	}
	var proposal StrategyProposal
	err := s.db.Where("id = ? AND user_id = ?", id, userID).First(&proposal).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get proposal %d: %w", id, err)
	}
	return &proposal, nil
}

// Settle records the outcome of a review.
func (s *StrategyProposalStore) Settle(id int64, status, reviewedBy, note, configBefore, configAfter string) error {
	if !s.isAvailable() {
		return nil
	}
	nowMs := time.Now().UTC().UnixMilli()
	updates := map[string]interface{}{
		"status":      status,
		"reviewed_by": reviewedBy,
		"reviewed_at": nowMs,
		"review_note": note,
		"updated_at":  nowMs,
	}
	if status == ProposalApproved {
		updates["applied_at"] = nowMs
		updates["config_before"] = configBefore
		updates["config_after"] = configAfter
	}
	return s.db.Model(&StrategyProposal{}).Where("id = ?", id).Updates(updates).Error
}

// ExpireStale marks pending proposals past their TTL as expired.
func (s *StrategyProposalStore) ExpireStale(traderID string) (int64, error) {
	if !s.isAvailable() {
		return 0, nil
	}
	nowMs := time.Now().UTC().UnixMilli()
	result := s.db.Model(&StrategyProposal{}).
		Where("trader_id = ? AND status = ? AND expires_at > 0 AND expires_at < ?", traderID, ProposalPending, nowMs).
		Updates(map[string]interface{}{"status": ProposalExpired, "updated_at": nowMs})
	return result.RowsAffected, result.Error
}

// ApplyProposal writes an approved change into a strategy config.
//
// Returns an error when the live value no longer matches the snapshot taken at
// proposal time — the reviewer would otherwise be approving a diff that no
// longer describes reality, and the apply would revert whatever changed since.
func ApplyProposal(cfg *StrategyConfig, p *StrategyProposal) error {
	if cfg == nil || p == nil {
		return fmt.Errorf("nil config or proposal")
	}
	spec, ok := ProposableParams[p.Param]
	if !ok {
		return fmt.Errorf("parameter %q is not proposable", p.Param)
	}

	proposed, err := parseNumeric(p.ProposedValue)
	if err != nil {
		return fmt.Errorf("proposed value %q is not numeric", p.ProposedValue)
	}
	// Re-check the range at apply time, not only at creation: the whitelist may
	// have tightened since the proposal was made.
	if clamped := clampToSpec(proposed, spec); clamped != proposed {
		return fmt.Errorf("proposed value %v is outside the allowed range [%v, %v]", proposed, spec.Min, spec.Max)
	}

	// The snapshot was taken from the trader's in-memory config, which is always
	// clamped. The config handed in here comes straight from ParseConfig, which
	// is not — so a stored value that is zero or out of range would otherwise
	// look like "someone changed it" and make approval permanently impossible
	// for that strategy.
	cfg.ClampLimits()

	if p.CurrentValue != "" {
		snapshot, err := parseNumeric(p.CurrentValue)
		if err == nil {
			live := spec.Get(cfg)
			if !numericallyEqual(live, snapshot) {
				return fmt.Errorf("strategy changed since this was proposed (%s is now %v, was %v)",
					p.Param, formatNumeric(live, spec.Kind), formatNumeric(snapshot, spec.Kind))
			}
		}
	}

	spec.Apply(cfg, proposed)
	// The final backstop: whatever was written, the config is clamped to the
	// engine's own limits before it is persisted.
	cfg.ClampLimits()
	return nil
}

func clampToSpec(value float64, spec ParamSpec) float64 {
	if value < spec.Min {
		return spec.Min
	}
	if value > spec.Max {
		return spec.Max
	}
	return value
}

func numericallyEqual(a, b float64) bool {
	diff := a - b
	return diff < 1e-9 && diff > -1e-9
}

func parseNumeric(raw string) (float64, error) {
	var value float64
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &value); err != nil {
		return 0, err
	}
	return value, nil
}

func formatNumeric(value float64, kind string) string {
	if kind == "int" {
		return fmt.Sprintf("%d", int64(value))
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.4f", value), "0"), ".")
}
