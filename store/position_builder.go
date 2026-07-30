package store

import (
	"fmt"
	"math"
	"nofx/logger"
	"strings"
	"time"
)

// PositionBuilder handles position creation and updates with support for:
// - Position averaging (merging multiple opens)
// - Partial closes (reducing quantity)
// - FIFO matching
// - Time-ordered processing
//
// It also attributes each fill back to the decision that caused it (see
// position_decision_links). Attribution is strictly best-effort: it must never
// affect trade bookkeeping, so every failure there is logged and swallowed.
type PositionBuilder struct {
	positionStore *PositionStore
	intentStore   *DecisionIntentStore
	linkStore     *DecisionLinkStore
}

// NewPositionBuilder creates a new PositionBuilder
func NewPositionBuilder(positionStore *PositionStore) *PositionBuilder {
	pb := &PositionBuilder{positionStore: positionStore}
	// Same package, so the attribution stores can be built from the existing
	// handle — this keeps all ten NewPositionBuilder call sites unchanged.
	if positionStore != nil && positionStore.db != nil {
		pb.intentStore = NewDecisionIntentStore(positionStore.db)
		pb.linkStore = NewDecisionLinkStore(positionStore.db)
	}
	return pb
}

// TradeContext describes one exchange fill.
type TradeContext struct {
	TraderID     string
	ExchangeID   string
	ExchangeType string
	Symbol       string
	Side         string
	Action       string

	Quantity    float64
	Price       float64
	Fee         float64
	RealizedPnL float64
	TradeTimeMs int64 // Unix milliseconds UTC

	// TradeID is the exchange fill id. It is the idempotency key for attribution
	// and is what every order-sync path already passes as the legacy orderID
	// argument.
	TradeID string
	// ExchangeOrderID is the real exchange order id when the caller has it.
	// When set, attribution is exact instead of time-window based.
	ExchangeOrderID string
	// DecisionIntentID is set by the synchronous order path, where the causing
	// intent is known outright and no matching is needed.
	DecisionIntentID int64
}

// ProcessTrade processes a single trade and updates position accordingly
// tradeTimeMs is Unix milliseconds UTC
//
// Deprecated: prefer ProcessTradeCtx, which can carry the real exchange order id
// and thereby attribute fills exactly rather than by time window.
func (pb *PositionBuilder) ProcessTrade(
	traderID, exchangeID, exchangeType, symbol, side, action string,
	quantity, price, fee, realizedPnL float64,
	tradeTimeMs int64,
	orderID string,
) error {
	// Every existing caller passes a fill id here, not an order id.
	return pb.ProcessTradeCtx(TradeContext{
		TraderID:     traderID,
		ExchangeID:   exchangeID,
		ExchangeType: exchangeType,
		Symbol:       symbol,
		Side:         side,
		Action:       action,
		Quantity:     quantity,
		Price:        price,
		Fee:          fee,
		RealizedPnL:  realizedPnL,
		TradeTimeMs:  tradeTimeMs,
		TradeID:      orderID,
	})
}

// ProcessTradeCtx processes a single trade and updates position accordingly.
func (pb *PositionBuilder) ProcessTradeCtx(tc TradeContext) error {
	if strings.HasPrefix(tc.Action, "open_") {
		return pb.handleOpen(tc)
	} else if strings.HasPrefix(tc.Action, "close_") {
		return pb.handleClose(tc)
	}
	return nil
}

// handleOpen handles opening positions (create new or average into existing)
func (pb *PositionBuilder) handleOpen(tc TradeContext) error {
	// Get existing OPEN position for (symbol, side)
	existing, err := pb.positionStore.GetOpenPositionBySymbol(tc.TraderID, tc.Symbol, tc.Side)
	if err != nil {
		return fmt.Errorf("failed to get open position: %w", err)
	}

	nowMs := time.Now().UTC().UnixMilli()
	if existing == nil {
		// Create new position
		position := &TraderPosition{
			TraderID:           tc.TraderID,
			ExchangeID:         tc.ExchangeID,
			ExchangeType:       tc.ExchangeType,
			ExchangePositionID: fmt.Sprintf("sync_%s_%s_%d", tc.Symbol, tc.Side, tc.TradeTimeMs),
			Symbol:             tc.Symbol,
			Side:               tc.Side,
			Quantity:           tc.Quantity,
			EntryPrice:         tc.Price,
			EntryOrderID:       tc.TradeID,
			EntryTime:          tc.TradeTimeMs,
			Leverage:           1,
			Status:             "OPEN",
			Source:             "sync",
			Fee:                tc.Fee,
			CreatedAt:          nowMs,
			UpdatedAt:          nowMs,
		}
		if err := pb.positionStore.CreateOpenPosition(position); err != nil {
			return err
		}
		pb.attribute(tc, position.ID, LinkRoleEntry, 0)
		return nil
	}

	// Merge: Calculate weighted average entry price and update position
	logger.Infof("  📊 Averaging position: %s %s %.6f @ %.2f + %.6f @ %.2f",
		tc.Symbol, tc.Side, existing.Quantity, existing.EntryPrice, tc.Quantity, tc.Price)

	// Also update exchange_id and exchange_type if they were empty
	if existing.ExchangeID == "" || existing.ExchangeType == "" {
		if err := pb.positionStore.UpdatePositionExchangeInfo(existing.ID, tc.ExchangeID, tc.ExchangeType); err != nil {
			logger.Infof("  ⚠️  Failed to update exchange info: %v", err)
		}
	}

	if err := pb.positionStore.UpdatePositionQuantityAndPrice(existing.ID, tc.Quantity, tc.Price, tc.Fee); err != nil {
		return err
	}
	pb.attribute(tc, existing.ID, LinkRoleEntry, 0)
	return nil
}

// handleClose handles closing positions (partial or full)
func (pb *PositionBuilder) handleClose(tc TradeContext) error {
	// Get OPEN position
	position, err := pb.positionStore.GetOpenPositionBySymbol(tc.TraderID, tc.Symbol, tc.Side)
	if err != nil {
		return fmt.Errorf("failed to get open position: %w", err)
	}

	if position == nil {
		// No open position found - just skip
		// This can happen if trades are processed out of order or database was cleared
		logger.Infof("  ⚠️  No matching open position for %s %s (tradeID: %s), skipping", tc.Symbol, tc.Side, tc.TradeID)
		// Still record the fill as an orphan so the condition is countable in
		// CoverageStats rather than only visible in this log line.
		pb.attribute(tc, 0, LinkRoleExit, tc.RealizedPnL)
		return nil
	}

	const QUANTITY_TOLERANCE = 0.0001

	realizedPnL := tc.RealizedPnL
	// Calculate realized PnL if not provided (some exchanges like Lighter don't return it)
	if realizedPnL == 0 && position.EntryPrice > 0 {
		if tc.Side == "LONG" {
			realizedPnL = (tc.Price - position.EntryPrice) * tc.Quantity
		} else {
			realizedPnL = (position.EntryPrice - tc.Price) * tc.Quantity
		}
		// Round to 2 decimal places
		realizedPnL = math.Round(realizedPnL*100) / 100
	}

	if tc.Quantity < position.Quantity-QUANTITY_TOLERANCE {
		// Partial close: reduce quantity and update weighted average exit price
		logger.Infof("  📉 Partial close: %s %s %.6f → %.6f (closed %.6f @ %.2f, PnL: %.2f)",
			tc.Symbol, tc.Side, position.Quantity, position.Quantity-tc.Quantity, tc.Quantity, tc.Price, realizedPnL)
		if err := pb.positionStore.ReducePositionQuantity(position.ID, tc.Quantity, tc.Price, tc.Fee, realizedPnL); err != nil {
			return err
		}
		pb.attribute(tc, position.ID, LinkRoleExit, realizedPnL)
		return nil
	}

	// Full close (or close with tolerance): mark as CLOSED
	closeQty := tc.Quantity
	if tc.Quantity > position.Quantity {
		logger.Infof("  ⚠️  Over-close detected: %s %s trying to close %.6f but only %.6f open, closing full position",
			tc.Symbol, tc.Side, tc.Quantity, position.Quantity)
		closeQty = position.Quantity
	}

	// Calculate final weighted average exit price
	// Include previously accumulated partial close prices + this final close
	closedBefore := position.EntryQuantity - position.Quantity
	totalClosed := closedBefore + closeQty
	var finalExitPrice float64
	if totalClosed > 0 {
		finalExitPrice = (position.ExitPrice*closedBefore + tc.Price*closeQty) / totalClosed
		// Use adaptive precision based on price magnitude (for meme coins with very small prices)
		finalExitPrice = adaptivePriceRound(finalExitPrice, position.ExitPrice, tc.Price, position.EntryPrice)
	} else {
		finalExitPrice = tc.Price
	}

	// Calculate total PnL (existing + new)
	totalPnL := position.RealizedPnL + realizedPnL

	// Calculate total fee (existing + new)
	totalFee := position.Fee + tc.Fee

	logger.Infof("  ✅ Full close: %s %s %.6f @ %.2f (avg exit: %.2f, entry: %.2f, PnL: %.2f)",
		tc.Symbol, tc.Side, closeQty, tc.Price, finalExitPrice, position.EntryPrice, totalPnL)

	if err := pb.positionStore.ClosePositionFully(
		position.ID,
		finalExitPrice,
		tc.TradeID,
		tc.TradeTimeMs,
		totalPnL,
		totalFee,
		"sync",
	); err != nil {
		return err
	}
	pb.attribute(tc, position.ID, LinkRoleExit, realizedPnL)
	return nil
}

// attribute records which decision caused this fill.
//
// It never returns an error and never panics out: attribution is a side channel
// for the learning pipeline, and losing it must not be able to interrupt trade
// bookkeeping or the stop-loss placement that follows an order.
func (pb *PositionBuilder) attribute(tc TradeContext, positionID int64, role string, realizedPnL float64) {
	defer func() {
		if r := recover(); r != nil {
			logger.Warnf("⚠️ Decision attribution panicked for %s %s: %v", tc.Symbol, tc.Side, r)
		}
	}()

	if pb.linkStore == nil || pb.intentStore == nil || !pb.linkStore.isAvailable() {
		return
	}

	var (
		intent *DecisionIntent
		method MatchMethod
		err    error
	)

	if tc.DecisionIntentID != 0 {
		// Synchronous path: the causing intent is known by construction.
		intent, err = pb.intentStore.GetByID(tc.DecisionIntentID)
		if err != nil {
			logger.Warnf("⚠️ Failed to load decision intent %d: %v", tc.DecisionIntentID, err)
			return
		}
		if intent != nil {
			method = MatchExactOrderID
		}
	}
	if intent == nil && method == "" {
		intent, method, err = pb.intentStore.ResolveForTrade(IntentQuery{
			TraderID:        tc.TraderID,
			Symbol:          tc.Symbol,
			Side:            tc.Side,
			Action:          tc.Action,
			ExchangeOrderID: tc.ExchangeOrderID,
			TradeTimeMs:     tc.TradeTimeMs,
		})
		if err != nil {
			logger.Warnf("⚠️ Failed to resolve decision intent for %s %s: %v", tc.Symbol, tc.Side, err)
			return
		}
	}

	// No candidate at all — nothing worth recording.
	if intent == nil && method == "" {
		return
	}

	link := &PositionDecisionLink{
		TraderID:        tc.TraderID,
		ExchangeID:      tc.ExchangeID,
		PositionID:      positionID,
		Role:            role,
		ExchangeTradeID: tc.TradeID,
		Symbol:          tc.Symbol,
		Side:            tc.Side,
		Quantity:        tc.Quantity,
		Price:           tc.Price,
		Fee:             tc.Fee,
		RealizedPnL:     realizedPnL,
		TradeTimeMs:     tc.TradeTimeMs,
		MatchMethod:     string(method),
	}
	if intent != nil {
		link.IntentID = intent.ID
		link.DecisionID = intent.DecisionID
		link.CycleUID = intent.CycleUID
	}

	if err := pb.linkStore.Attribute(link); err != nil {
		logger.Warnf("⚠️ Failed to record decision link for %s %s: %v", tc.Symbol, tc.Side, err)
		return
	}

	// Ambiguous fills stay unattributed on the position too — a guess here would
	// be indistinguishable from a real attribution later.
	if positionID == 0 || intent == nil {
		return
	}
	if role == LinkRoleEntry {
		if err := pb.positionStore.SetEntryDecisionIfEmpty(positionID, intent.DecisionID, intent.ID); err != nil {
			logger.Warnf("⚠️ Failed to set entry decision on position %d: %v", positionID, err)
		}
		return
	}
	if err := pb.positionStore.SetExitDecision(positionID, intent.DecisionID, intent.ID); err != nil {
		logger.Warnf("⚠️ Failed to set exit decision on position %d: %v", positionID, err)
	}
}

// quantitiesMatch checks if two quantities are close enough (within tolerance)
func quantitiesMatch(a, b float64) bool {
	const QUANTITY_TOLERANCE = 0.0001
	return math.Abs(a-b) < QUANTITY_TOLERANCE
}
