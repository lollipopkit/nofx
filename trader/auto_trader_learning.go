package trader

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"nofx/kernel"
	"nofx/logger"
	"nofx/store"
)

const (
	// learningTickInterval matches the drawdown monitor's cadence. Reflection is
	// not latency sensitive; this just needs to be often enough that a closed
	// trade is reviewed while it is still recent.
	learningTickInterval = 1 * time.Minute
	// maxReflectionsPerHour caps spend. Anything skipped moves the watermark
	// forward rather than being retried forever.
	maxReflectionsPerHour = 6
	// reflectionBatchLimit bounds how many closed trades one tick will consider.
	reflectionBatchLimit = 5
)

// startLearningLoop starts the background reflection worker.
//
// It is deliberately shaped like startDrawdownMonitor: same waitgroup, same stop
// channel, so Stop() reclaims it without extra plumbing.
func (at *AutoTrader) startLearningLoop() {
	at.monitorWg.Add(1)
	go func() {
		defer at.monitorWg.Done()

		ticker := time.NewTicker(learningTickInterval)
		defer ticker.Stop()

		logger.Info("🧠 Started trade reflection loop (check every minute)")

		for {
			select {
			case <-ticker.C:
				at.reflectOnNewlyClosedTrades()
			case <-at.stopMonitorCh:
				logger.Info("⏹ Stopped trade reflection loop")
				return
			}
		}
	}()
}

// learningEnabled reports whether reflection should run for this trader.
func (at *AutoTrader) learningEnabled() bool {
	if at.store == nil || at.config.StrategyConfig == nil {
		return false
	}
	if !at.config.StrategyConfig.Learning.Enabled {
		return false
	}
	return at.store.Lesson().Available()
}

// attachLessonsToContext fills ctx.Lessons for the single-shot prompt.
//
// Failure here is never fatal: a cycle without recalled memory is exactly how
// the system behaved before learning existed.
func (at *AutoTrader) attachLessonsToContext(ctx *kernel.Context) {
	if ctx == nil || at.config.StrategyConfig == nil || at.config.StrategyConfig.AgentMode {
		return
	}
	if !at.learningEnabled() {
		return
	}

	lessons, err := at.store.Lesson().SelectForPrompt(at.id, at.lessonQueryForContext(ctx))
	if err != nil {
		at.logWarnf("⚠️ Failed to recall lessons: %v", err)
		return
	}
	if len(lessons) == 0 {
		return
	}

	ids := make([]int64, 0, len(lessons))
	for _, lesson := range lessons {
		ids = append(ids, lesson.ID)
		ctx.Lessons = append(ctx.Lessons, kernel.LessonForPrompt{
			ID:           lesson.ID,
			LessonType:   lesson.LessonType,
			Symbol:       lesson.Symbol,
			Side:         lesson.Side,
			Statement:    lesson.Statement,
			AppliesWhen:  lesson.AppliesWhen,
			Confidence:   lesson.Confidence,
			SupportCount: lesson.SupportCount,
		})
	}
	if err := at.store.Lesson().MarkInjected(ids); err != nil {
		at.logWarnf("⚠️ Failed to mark lessons injected: %v", err)
	}
	at.logInfof("🧠 Recalled %d lesson(s) into this cycle's prompt", len(ids))
}

// reflectOnNewlyClosedTrades reviews trades closed since the last reflection.
//
// Nothing here may disturb trading: it never touches safeMode or the failure
// counters, and every error path logs and returns.
func (at *AutoTrader) reflectOnNewlyClosedTrades() {
	defer func() {
		if r := recover(); r != nil {
			logger.Warnf("⚠️ Reflection loop panicked: %v", r)
		}
	}()

	if !at.learningEnabled() {
		return
	}
	// One reflection can take minutes (the client retries with backoff), and the
	// ticker will fire again meanwhile.
	if !at.learningBusy.CompareAndSwap(false, true) {
		return
	}
	defer at.learningBusy.Store(false)

	lessons := at.store.Lesson()

	watermark, err := lessons.ReflectionWatermark(at.id)
	if err != nil {
		at.logWarnf("⚠️ Failed to read reflection watermark: %v", err)
		return
	}
	if watermark == 0 {
		// First run: start from now. Seeding from zero would fire one LLM call
		// per historical close, which for a long-running trader is hundreds of
		// requests the moment learning is switched on.
		at.seedReflectionWatermark()
		return
	}

	positions, err := at.store.Position().GetClosedPositionsSince(at.id, watermark, reflectionBatchLimit)
	if err != nil {
		at.logWarnf("⚠️ Failed to list newly closed trades: %v", err)
		return
	}

	for _, pos := range positions {
		if pos == nil {
			continue
		}
		at.reflectOneClosedTrade(pos)
	}
}

// seedReflectionWatermark marks the most recent closed trade as already
// reviewed, so learning starts from the present rather than replaying history.
func (at *AutoTrader) seedReflectionWatermark() {
	positions, err := at.store.Position().GetClosedPositionsSince(at.id, 0, 200)
	if err != nil || len(positions) == 0 {
		// No history at all: record a zero-position marker so the watermark is
		// non-zero and the next tick proceeds normally.
		marker, markerErr := at.store.Lesson().BeginReflection(&store.TradeReflection{
			TraderID: at.id,
			ExitTime: time.Now().UTC().UnixMilli(),
		})
		if markerErr == nil && marker != nil {
			// BeginReflection always writes "pending"; settle it so the marker
			// is not mistaken for an in-flight reflection.
			_ = at.store.Lesson().FinishReflection(marker.ID, store.ReflectionSkipped, "none", "", nil)
		}
		return
	}

	newest := positions[len(positions)-1]
	reflection, err := at.store.Lesson().BeginReflection(&store.TradeReflection{
		TraderID:   at.id,
		PositionID: newest.ID,
		ExitTime:   newest.ExitTime,
		Symbol:     newest.Symbol,
		Side:       newest.Side,
	})
	if err != nil || reflection == nil {
		return
	}
	_ = at.store.Lesson().FinishReflection(reflection.ID, store.ReflectionSkipped,
		"none", "", nil)
	at.logInfof("🧠 Reflection watermark seeded at the most recent close; history is not replayed")
}

// reflectOneClosedTrade reviews a single closed position.
func (at *AutoTrader) reflectOneClosedTrade(pos *store.TraderPosition) {
	lessons := at.store.Lesson()

	// Claim first: the row is the idempotency guard and, because it is written
	// before the LLM call, a crash loop cannot bill the same trade twice.
	reflection, err := lessons.BeginReflection(&store.TradeReflection{
		TraderID:   at.id,
		PositionID: pos.ID,
		DecisionID: pos.EntryDecisionID,
		ExitTime:   pos.ExitTime,
		Symbol:     pos.Symbol,
		Side:       pos.Side,
		PnL:        pos.RealizedPnL,
	})
	if err != nil {
		at.logWarnf("⚠️ Failed to claim reflection for position %d: %v", pos.ID, err)
		return
	}
	if reflection == nil {
		return // already reflected
	}

	hourAgo := time.Now().Add(-1 * time.Hour).UTC().UnixMilli()
	count, err := lessons.CountReflectionsSince(at.id, hourAgo)
	if err == nil && count > maxReflectionsPerHour {
		_ = lessons.FinishReflection(reflection.ID, store.ReflectionRateLimited, "none", "", nil)
		at.logInfof("🧠 Reflection rate limit reached (%d/h); skipping position %d", maxReflectionsPerHour, pos.ID)
		return
	}

	input, ok := at.buildReflectionInput(pos)
	if !ok {
		// Without the original reasoning there is no (belief, outcome) pair to
		// learn from — only an outcome, which teaches nothing transferable.
		_ = lessons.FinishReflection(reflection.ID, store.ReflectionSkipped, "none", "", nil)
		return
	}

	systemPrompt, userPrompt := kernel.BuildTradeReflectionPrompt(input)

	client := at.reflectClient
	if client == nil {
		client = at.mcpClient
	}
	if client == nil {
		_ = lessons.FinishReflection(reflection.ID, store.ReflectionLLMFailed, "none", "", nil)
		return
	}

	raw, err := client.CallWithMessages(systemPrompt, userPrompt)
	if at.store != nil {
		if chargeErr := at.store.AICharge().RecordWithPurpose(at.id, at.aiModel, at.config.AIModel, store.AIChargeReflectTrade); chargeErr != nil {
			at.logWarnf("⚠️ Failed to record reflection charge: %v", chargeErr)
		}
	}
	if err != nil {
		// Same posture as the Telegram agent's memory compaction: log, keep the
		// prior state, move on.
		at.logWarnf("⚠️ Reflection LLM call failed for position %d: %v", pos.ID, err)
		_ = lessons.FinishReflection(reflection.ID, store.ReflectionLLMFailed, "none", "", nil)
		return
	}

	result, err := kernel.ParseLessonsResponse(raw, input.KnownSymbols)
	if err != nil {
		at.logWarnf("⚠️ Could not parse reflection for position %d: %v", pos.ID, err)
		_ = lessons.FinishReflection(reflection.ID, store.ReflectionParseFailed, "none", raw, nil)
		return
	}

	storedIDs := at.storeReflectionLessons(pos, result)
	_ = lessons.FinishReflection(reflection.ID, store.ReflectionDone, result.Verdict, raw, storedIDs)

	at.logInfof("🧠 Reflected on %s %s (PnL %+.2f): verdict=%s, %d lesson(s)",
		pos.Symbol, pos.Side, pos.RealizedPnL, result.Verdict, len(storedIDs))
}

// buildReflectionInput assembles the reflection prompt inputs. Returns false
// when the original reasoning cannot be recovered.
func (at *AutoTrader) buildReflectionInput(pos *store.TraderPosition) (kernel.TradeReflectionInput, bool) {
	input := kernel.TradeReflectionInput{
		Symbol:      pos.Symbol,
		Side:        pos.Side,
		EntryPrice:  pos.EntryPrice,
		ExitPrice:   pos.ExitPrice,
		Quantity:    pos.EntryQuantity,
		Leverage:    pos.Leverage,
		RealizedPnL: pos.RealizedPnL,
		CloseReason: pos.CloseReason,
	}
	if input.Quantity == 0 {
		input.Quantity = pos.Quantity
	}
	if pos.EntryPrice > 0 {
		direction := 1.0
		if strings.EqualFold(pos.Side, "SHORT") {
			direction = -1.0
		}
		leverage := float64(pos.Leverage)
		if leverage <= 0 {
			leverage = 1
		}
		input.PnLPctMargin = direction * (pos.ExitPrice - pos.EntryPrice) / pos.EntryPrice * 100 * leverage
	}
	if pos.ExitTime > pos.EntryTime {
		input.HoldDuration = formatHoldDuration(pos.ExitTime - pos.EntryTime)
	}

	if pos.EntryDecisionID == 0 {
		return input, false
	}
	record, err := at.store.Decision().GetRecordByID(at.id, pos.EntryDecisionID)
	if err != nil || record == nil {
		return input, false
	}
	input.CoTTrace = record.CoTTrace

	for _, action := range record.Decisions {
		if strings.EqualFold(action.Symbol, pos.Symbol) && isOpenAction(action.Action) {
			input.Confidence = action.Confidence
			input.StopLoss = action.StopLoss
			input.TakeProfit = action.TakeProfit
			break
		}
	}

	if strings.TrimSpace(input.CoTTrace) == "" {
		return input, false
	}

	traderIDs := []string{at.id}
	patterns := store.LegacyAutopilotTraderIDPatterns(at.name, at.userID)
	if stats, err := at.store.Position().GetFullStatsByTraderFilters(traderIDs, patterns); err == nil && stats != nil {
		input.TotalTrades = stats.TotalTrades
		input.WinRate = stats.WinRate
		input.ProfitFactor = stats.ProfitFactor
	}

	input.KnownSymbols = at.knownSymbols(pos.Symbol)

	return input, true
}

// knownSymbols is the whitelist a reflection may reference, so a hallucinated
// ticker cannot enter the lesson store.
func (at *AutoTrader) knownSymbols(extra ...string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, 16)
	add := func(sym string) {
		sym = strings.ToUpper(strings.TrimSpace(sym))
		if sym == "" || seen[sym] {
			return
		}
		seen[sym] = true
		out = append(out, sym)
	}
	for _, sym := range extra {
		add(sym)
	}
	if at.config.StrategyConfig != nil {
		for _, sym := range at.config.StrategyConfig.CoinSource.StaticCoins {
			add(sym)
		}
	}
	if at.store != nil {
		if positions, err := at.store.Position().GetClosedPositionsSince(at.id, 0, 100); err == nil {
			for _, pos := range positions {
				if pos != nil {
					add(pos.Symbol)
				}
			}
		}
	}
	return out
}

// storeReflectionLessons persists the lessons a reflection produced.
func (at *AutoTrader) storeReflectionLessons(pos *store.TraderPosition, result *kernel.ReflectionResult) []int64 {
	if result == nil || len(result.Lessons) == 0 {
		return nil
	}

	positionIDs, _ := json.Marshal([]int64{pos.ID})
	decisionIDs, _ := json.Marshal([]int64{pos.EntryDecisionID})

	ids := make([]int64, 0, len(result.Lessons))
	for _, item := range result.Lessons {
		lesson := &store.TraderLesson{
			TraderID:            at.id,
			UserID:              at.userID,
			StrategyID:          at.config.StrategyID,
			Scope:               "trader",
			LessonType:          item.LessonType,
			Symbol:              item.Symbol,
			Side:                item.Side,
			Timeframe:           item.Timeframe,
			Regime:              item.Regime,
			Title:               item.Title,
			Statement:           item.Statement,
			AppliesWhen:         item.AppliesWhen,
			Rationale:           item.Rationale,
			Source:              store.LessonSourcePerTrade,
			EvidencePnL:         pos.RealizedPnL,
			EvidencePositionIDs: string(positionIDs),
			EvidenceDecisionIDs: string(decisionIDs),
		}
		saved, err := at.store.Lesson().UpsertReinforce(lesson)
		if err != nil {
			at.logWarnf("⚠️ Failed to store lesson: %v", err)
			continue
		}
		if saved != nil {
			ids = append(ids, saved.ID)
		}
	}
	return ids
}

func formatHoldDuration(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}
