package trader

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"nofx/kernel"
	"nofx/market"
	"nofx/mcp"
	"nofx/store"
)

// Tool names exposed to the model in agent mode.
const (
	toolGetAccount      = "get_account"
	toolGetPositions    = "get_positions"
	toolGetCandidates   = "get_candidates"
	toolGetMarketData   = "get_market_data"
	toolGetRecentTrades = "get_recent_trades"
	toolRecallLessons   = "recall_lessons"
	toolOpenLong        = "open_long"
	toolOpenShort       = "open_short"
	toolCloseLong       = "close_long"
	toolCloseShort      = "close_short"
	toolFinish          = "finish_cycle"
)

// agentCycleState is the mutable per-cycle state the safety rails need.
//
// It deliberately mirrors the local variables of the single-shot execution loop
// (opens executed so far, the decision record being built) so that both paths
// enforce the same limits with the same counters.
type agentCycleState struct {
	ctx    *kernel.Context
	record *store.DecisionRecord
	// opensAttempted counts opens that cleared the throttle, matching how the
	// single-shot path consumes its per-cycle budget.
	opensAttempted int
	finished       bool
	finishNote     string
}

// applyExecutedActionToContext folds a just-executed order into the cycle
// snapshot so later tool calls — and the gates that read the same snapshot —
// see the position the model just took.
//
// The entry is approximate (fill price and quantity are only known once the
// exchange reports them); it exists to answer "do I already hold this", not to
// report PnL.
func applyExecutedActionToContext(ctx *kernel.Context, decision kernel.Decision) {
	if ctx == nil {
		return
	}
	symbol := normalizeUniverseSymbol(decision.Symbol)

	if isCloseAction(decision.Action) {
		remaining := ctx.Positions[:0]
		for _, pos := range ctx.Positions {
			if normalizeUniverseSymbol(pos.Symbol) == symbol {
				continue
			}
			remaining = append(remaining, pos)
		}
		ctx.Positions = remaining
		return
	}

	if !isOpenAction(decision.Action) {
		return
	}

	side := "long"
	if decision.Action == "open_short" {
		side = "short"
	}
	for _, pos := range ctx.Positions {
		if normalizeUniverseSymbol(pos.Symbol) == symbol {
			return // already reflected
		}
	}
	// Entry price and quantity are only known once the exchange reports the
	// fill, so they stay zero here.
	ctx.Positions = append(ctx.Positions, kernel.PositionInfo{
		Symbol:     decision.Symbol,
		Side:       side,
		Leverage:   decision.Leverage,
		UpdateTime: time.Now().UTC().UnixMilli(),
	})
}

// tradingTools returns the tool definitions handed to the model.
func tradingTools() []mcp.Tool {
	symbolParam := map[string]any{
		"type":        "string",
		"description": "Trading pair symbol exactly as listed in the candidates, e.g. BTCUSDT.",
	}
	reasoningParam := map[string]any{
		"type":        "string",
		"description": "One or two sentences on why this action is justified by the data you have seen. Recorded for later review.",
	}

	openParams := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"symbol": symbolParam,
			"position_size_usd": map[string]any{
				"type":        "number",
				"description": "Notional position value in USDT. Backend risk limits may reduce this.",
			},
			"leverage": map[string]any{
				"type":        "integer",
				"description": "Leverage multiple. Values above the configured cap are clamped down, not rejected.",
			},
			"stop_loss": map[string]any{
				"type":        "number",
				"description": "Stop loss trigger price. Must be on the losing side of the entry.",
			},
			"take_profit": map[string]any{
				"type":        "number",
				"description": "Take profit trigger price.",
			},
			"confidence": map[string]any{
				"type":        "integer",
				"description": "Confidence 0-100. Must meet the configured minimum or the order is rejected.",
			},
			"reasoning": reasoningParam,
		},
		"required": []string{"symbol", "position_size_usd", "leverage", "stop_loss", "take_profit", "confidence", "reasoning"},
	}

	closeParams := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"symbol":    symbolParam,
			"reasoning": reasoningParam,
		},
		"required": []string{"symbol", "reasoning"},
	}

	return []mcp.Tool{
		fn(toolGetAccount, "Get current account equity, available balance and unrealised PnL.", map[string]any{
			"type": "object", "properties": map[string]any{},
		}),
		fn(toolGetPositions, "List currently open positions with entry price, size, leverage and unrealised PnL.", map[string]any{
			"type": "object", "properties": map[string]any{},
		}),
		fn(toolGetCandidates, "List the symbols this strategy is allowed to trade this cycle.", map[string]any{
			"type": "object", "properties": map[string]any{},
		}),
		fn(toolGetMarketData, "Get candles and indicators (MACD, RSI, EMA, open interest, funding rate) for one candidate symbol.", map[string]any{
			"type":       "object",
			"properties": map[string]any{"symbol": symbolParam},
			"required":   []string{"symbol"},
		}),
		fn(toolGetRecentTrades, "Get this account's recently closed trades with realised PnL.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"limit": map[string]any{"type": "integer", "description": "How many trades to return (default 10, max 50)."},
			},
		}),
		fn(toolRecallLessons, "Recall lessons this account previously distilled from its own closed trades. They are priors about your own past behaviour, not live signals — apply one only when its condition matches the current data.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"symbol": map[string]any{
					"type":        "string",
					"description": "Optional. Bias recall toward one symbol; omit for general lessons.",
				},
			},
		}),
		fn(toolOpenLong, "Open a long position. Executes a real order immediately, subject to backend risk limits.", openParams),
		fn(toolOpenShort, "Open a short position. Executes a real order immediately, subject to backend risk limits.", openParams),
		fn(toolCloseLong, "Close an existing long position at market.", closeParams),
		fn(toolCloseShort, "Close an existing short position at market.", closeParams),
		fn(toolFinish, "End this trading cycle. Call this when you have taken every action you intend to take, including when the right move is to do nothing.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"summary": map[string]any{"type": "string", "description": "Short summary of what you concluded and did this cycle."},
			},
			"required": []string{"summary"},
		}),
	}
}

func fn(name, description string, params map[string]any) mcp.Tool {
	return mcp.Tool{
		Type: "function",
		Function: mcp.FunctionDef{
			Name:        name,
			Description: description,
			Parameters:  params,
		},
	}
}

// toolResult renders a tool response. Errors are returned as data rather than
// as Go errors so a bad call teaches the model instead of aborting the cycle.
func toolResult(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"error":"failed to encode tool result"}`
	}
	return string(b)
}

func toolError(format string, args ...any) string {
	return toolResult(map[string]any{"error": fmt.Sprintf(format, args...)})
}

// executeAgentTool dispatches one tool call.
func (at *AutoTrader) executeAgentTool(tc mcp.ToolCall, st *agentCycleState) string {
	name := tc.Function.Name
	raw := tc.Function.Arguments

	switch name {
	case toolGetAccount:
		return at.toolAccount(st)
	case toolGetPositions:
		return at.toolPositions(st)
	case toolGetCandidates:
		return at.toolCandidates(st)
	case toolGetMarketData:
		return at.toolMarketData(raw, st)
	case toolGetRecentTrades:
		return at.toolRecentTrades(raw)
	case toolRecallLessons:
		return at.toolRecallLessons(raw, st)
	case toolOpenLong, toolOpenShort, toolCloseLong, toolCloseShort:
		return at.toolTradeAction(name, raw, st)
	case toolFinish:
		var args struct {
			Summary string `json:"summary"`
		}
		_ = json.Unmarshal([]byte(raw), &args)
		st.finished = true
		st.finishNote = strings.TrimSpace(args.Summary)
		return toolResult(map[string]any{"ok": true, "message": "cycle ended"})
	default:
		return toolError("unknown tool %q", name)
	}
}

// ── Read-only tools ─────────────────────────────────────────────────────────

func (at *AutoTrader) toolAccount(st *agentCycleState) string {
	if st.ctx == nil {
		return toolError("no cycle context")
	}
	return toolResult(map[string]any{
		"total_equity":      st.ctx.Account.TotalEquity,
		"available_balance": st.ctx.Account.AvailableBalance,
		"unrealized_pnl":    st.ctx.Account.UnrealizedPnL,
		"position_count":    len(st.ctx.Positions),
	})
}

func (at *AutoTrader) toolPositions(st *agentCycleState) string {
	if st.ctx == nil {
		return toolError("no cycle context")
	}
	positions := make([]map[string]any, 0, len(st.ctx.Positions))
	for _, p := range st.ctx.Positions {
		positions = append(positions, map[string]any{
			"symbol":             p.Symbol,
			"side":               p.Side,
			"quantity":           p.Quantity,
			"entry_price":        p.EntryPrice,
			"mark_price":         p.MarkPrice,
			"leverage":           p.Leverage,
			"unrealized_pnl":     p.UnrealizedPnL,
			"unrealized_pnl_pct": p.UnrealizedPnLPct,
			"peak_pnl_pct":       p.PeakPnLPct,
			"liquidation_price":  p.LiquidationPrice,
			"margin_used":        p.MarginUsed,
		})
	}
	return toolResult(map[string]any{"positions": positions})
}

func (at *AutoTrader) toolCandidates(st *agentCycleState) string {
	if st.ctx == nil {
		return toolError("no cycle context")
	}
	symbols := make([]string, 0, len(st.ctx.CandidateCoins))
	for _, c := range st.ctx.CandidateCoins {
		symbols = append(symbols, c.Symbol)
	}
	return toolResult(map[string]any{"candidates": symbols})
}

func (at *AutoTrader) toolMarketData(raw string, st *agentCycleState) string {
	var args struct {
		Symbol string `json:"symbol"`
	}
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return toolError("invalid arguments: %v", err)
	}
	if st.ctx == nil {
		return toolError("no cycle context")
	}

	symbol := market.Normalize(strings.TrimSpace(args.Symbol))
	data, ok := st.ctx.MarketDataMap[symbol]
	if !ok || data == nil {
		// Try the raw form too — candidate symbols are not always normalised.
		data, ok = st.ctx.MarketDataMap[strings.TrimSpace(args.Symbol)]
	}
	if !ok || data == nil {
		return toolError("no market data for %q; call %s for the tradable list", args.Symbol, toolGetCandidates)
	}

	return toolResult(map[string]any{
		"symbol":    symbol,
		"formatted": market.Format(data),
	})
}

func (at *AutoTrader) toolRecentTrades(raw string) string {
	var args struct {
		Limit int `json:"limit"`
	}
	_ = json.Unmarshal([]byte(raw), &args)
	if args.Limit <= 0 {
		args.Limit = 10
	}
	if args.Limit > 50 {
		args.Limit = 50
	}
	if at.store == nil {
		return toolResult(map[string]any{"trades": []any{}})
	}

	traderIDs := []string{at.id}
	patterns := store.LegacyAutopilotTraderIDPatterns(at.name, at.userID)
	trades, err := at.store.Position().GetRecentTradesByTraderFilters(traderIDs, patterns, args.Limit)
	if err != nil {
		return toolError("failed to read trade history: %v", err)
	}
	return toolResult(map[string]any{"trades": trades})
}

// toolRecallLessons returns lessons distilled from this account's own history.
//
// In agent mode recall is pulled rather than pushed: the model asks when it
// wants context, which keeps the base prompt small and sidesteps the token
// budgeting the single-shot path needs.
func (at *AutoTrader) toolRecallLessons(raw string, st *agentCycleState) string {
	var args struct {
		Symbol string `json:"symbol"`
	}
	_ = json.Unmarshal([]byte(raw), &args)

	if at.store == nil || !at.store.Lesson().Available() {
		return toolResult(map[string]any{"lessons": []any{}, "note": "no learned lessons yet"})
	}
	if at.config.StrategyConfig == nil || !at.config.StrategyConfig.Learning.Enabled {
		return toolResult(map[string]any{"lessons": []any{}, "note": "learning is disabled for this strategy"})
	}

	query := at.lessonQueryForContext(st.ctx)
	if symbol := strings.TrimSpace(args.Symbol); symbol != "" {
		query.CandidateSymbols = append(query.CandidateSymbols, market.Normalize(symbol))
	}

	lessons, err := at.store.Lesson().SelectForPrompt(at.id, query)
	if err != nil {
		return toolError("failed to recall lessons: %v", err)
	}
	if len(lessons) == 0 {
		return toolResult(map[string]any{"lessons": []any{}, "note": "no learned lessons match this situation yet"})
	}

	out := make([]map[string]any, 0, len(lessons))
	ids := make([]int64, 0, len(lessons))
	for _, lesson := range lessons {
		ids = append(ids, lesson.ID)
		out = append(out, map[string]any{
			"lesson_type":  lesson.LessonType,
			"symbol":       lesson.Symbol,
			"side":         lesson.Side,
			"statement":    lesson.Statement,
			"applies_when": lesson.AppliesWhen,
			"confidence":   lesson.Confidence,
			"observed_n":   lesson.SupportCount,
		})
	}
	if err := at.store.Lesson().MarkInjected(ids); err != nil {
		at.logWarnf("⚠️ Failed to mark lessons injected: %v", err)
	}

	return toolResult(map[string]any{
		"lessons": out,
		"note":    "Priors from your own closed trades. Apply one only when its applies_when condition matches the data; they never override the hard risk limits.",
	})
}

// lessonQueryForContext derives the retrieval facets from the current cycle.
func (at *AutoTrader) lessonQueryForContext(ctx *kernel.Context) store.LessonQuery {
	query := store.LessonQuery{}
	if at.config.StrategyConfig != nil {
		query.MaxLessons = at.config.StrategyConfig.Learning.MaxLessons
		query.MaxChars = at.config.StrategyConfig.Learning.MaxChars
	}
	if ctx == nil {
		return query
	}
	for _, coin := range ctx.CandidateCoins {
		query.CandidateSymbols = append(query.CandidateSymbols, coin.Symbol)
	}
	for _, pos := range ctx.Positions {
		query.PositionSymbols = append(query.PositionSymbols, pos.Symbol)
		query.PositionSides = append(query.PositionSides, pos.Side)
	}
	return query
}

// ── Action tools ────────────────────────────────────────────────────────────

type agentActionArgs struct {
	Symbol          string  `json:"symbol"`
	PositionSizeUSD float64 `json:"position_size_usd"`
	Leverage        int     `json:"leverage"`
	StopLoss        float64 `json:"stop_loss"`
	TakeProfit      float64 `json:"take_profit"`
	Confidence      int     `json:"confidence"`
	Reasoning       string  `json:"reasoning"`
}

// toolTradeAction places a real order.
//
// Every gate the single-shot execution loop applies is applied here, in the same
// order and using the same helpers. This is the whole safety argument for giving
// the model action tools: the tool is a thin adapter onto the existing execution
// path, not a second way to reach the exchange.
func (at *AutoTrader) toolTradeAction(action, raw string, st *agentCycleState) string {
	var args agentActionArgs
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return toolError("invalid arguments: %v", err)
	}
	if strings.TrimSpace(args.Symbol) == "" {
		return toolError("symbol is required")
	}

	// Gate 1: the trader may have been stopped mid-cycle.
	at.isRunningMutex.RLock()
	running := at.isRunning
	at.isRunningMutex.RUnlock()
	if !running {
		return toolError("trader is stopped; no further orders will be placed this cycle")
	}

	// Gate 2: safe mode forbids new exposure.
	if at.safeMode && isOpenAction(action) {
		at.logWarnf("🛡️ Safe mode: BLOCKED %s %s (agent tool)", action, args.Symbol)
		return toolError("safe mode active (%s): opening new positions is disabled; you may still close", at.safeModeReason)
	}

	decision := kernel.Decision{
		Symbol:          args.Symbol,
		Action:          action,
		Leverage:        args.Leverage,
		PositionSizeUSD: args.PositionSizeUSD,
		StopLoss:        args.StopLoss,
		TakeProfit:      args.TakeProfit,
		Confidence:      args.Confidence,
		Reasoning:       args.Reasoning,
	}

	// Gate 3: restrict to the strategy's universe. This also canonicalises the
	// symbol (e.g. "QNTUSDC" → "xyz:QNT") so order placement downstream works.
	allowed := at.filterDecisionsToStrategyUniverse([]kernel.Decision{decision}, st.ctx)
	if len(allowed) == 0 {
		return toolError("%s is outside this strategy's tradable universe; call %s for the allowed list", args.Symbol, toolGetCandidates)
	}
	decision = allowed[0]

	// Gate 4: same validation and clamping the single-shot path performs.
	risk := at.config.StrategyConfig.RiskControl
	if err := kernel.ValidateDecision(&decision, st.ctx.Account.TotalEquity,
		risk.BTCETHMaxLeverage, risk.AltcoinMaxLeverage,
		risk.BTCETHMaxPositionValueRatio, risk.AltcoinMaxPositionValueRatio); err != nil {
		return toolError("rejected by risk validation: %v", err)
	}

	// Gate 5: throttle (min hold time, re-entry cooldown, opens per cycle/hour).
	if reason := at.tradeThrottleReason(decision, st.ctx, st.opensAttempted); reason != "" {
		at.logWarnf("🧊 %s %s blocked: %s", decision.Symbol, decision.Action, reason)
		return toolError("%s", reason)
	}

	// Count the attempt, not the success. The single-shot path consumes its
	// per-cycle open budget as soon as the throttle passes; counting only
	// successes here would let a model whose orders keep failing retry until it
	// exhausts the iteration cap, contradicting the prompt's promise that a
	// rejection is final for the cycle.
	if isOpenAction(decision.Action) {
		st.opensAttempted++
	}

	// Execute through the shared path, which enforces position value ratio,
	// minimum size and margin usage against live balances.
	actionRecord := store.DecisionAction{
		ActionIndex: len(st.record.Decisions),
		Action:      decision.Action,
		Symbol:      decision.Symbol,
		Leverage:    decision.Leverage,
		StopLoss:    decision.StopLoss,
		TakeProfit:  decision.TakeProfit,
		Confidence:  decision.Confidence,
		Reasoning:   decision.Reasoning,
		Timestamp:   time.Now().UTC(),
	}

	err := at.executeDecisionWithRecord(&decision, &actionRecord)
	if err != nil {
		at.logErrorf("❌ Agent tool %s %s failed: %v", decision.Symbol, decision.Action, err)
		actionRecord.Error = err.Error()
		st.record.ExecutionLog = append(st.record.ExecutionLog,
			fmt.Sprintf("❌ %s %s failed: %v", decision.Symbol, decision.Action, err))
	} else {
		actionRecord.Success = true
		st.record.ExecutionLog = append(st.record.ExecutionLog,
			fmt.Sprintf("✓ %s %s succeeded", decision.Symbol, decision.Action))
		// Keep the cycle snapshot in step with what the model has actually done.
		// Without this, a model that opens a position and then calls
		// get_positions to check its work sees nothing and reasonably concludes
		// the order failed — and the duplicate-position throttle, which reads
		// the same snapshot, would let it open the symbol again.
		applyExecutedActionToContext(st.ctx, decision)
	}
	st.record.Decisions = append(st.record.Decisions, actionRecord)

	if err != nil {
		return toolError("order failed: %v", err)
	}
	return toolResult(map[string]any{
		"ok":                true,
		"symbol":            decision.Symbol,
		"action":            decision.Action,
		"leverage":          decision.Leverage,
		"position_size_usd": decision.PositionSizeUSD,
		"note":              "Order submitted. Actual filled size may be lower if risk limits reduced it.",
	})
}
