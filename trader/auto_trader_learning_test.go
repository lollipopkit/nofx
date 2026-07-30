package trader

import (
	"strings"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/mcp"
	"nofx/store"
)

const validLessonsResponse = `<lessons>
{"verdict":"loss_avoidable","lessons":[
 {"lesson_type":"entry","symbol":"BTCUSDT","side":"long","regime":"range",
  "title":"Do not chase extended moves",
  "statement":"Do not open long after a >5% 1h move without a pullback.",
  "applies_when":"price rose more than 5% in the last hour and RSI7 is above 70",
  "rationale":"entries into exhaustion mean-revert"}]}
</lessons>`

// newLearningTrader wires a trader with a real (temporary) store so the whole
// reflection path — claim, prompt, parse, persist — is exercised end to end.
func newLearningTrader(t *testing.T, llm mcp.AIClient) *AutoTrader {
	t.Helper()

	st, err := store.New(t.TempDir() + "/nofx.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.Learning.Enabled = true
	cfg.ClampLimits()

	return &AutoTrader{
		id:             "trader-learn",
		name:           "learn-test",
		userID:         "user-1",
		store:          st,
		reflectClient:  llm,
		mcpClient:      llm,
		strategyEngine: kernel.NewStrategyEngine(&cfg),
		isRunning:      true,
		config: AutoTraderConfig{
			StrategyConfig: &cfg,
			StrategyID:     "strategy-1",
		},
	}
}

// seedClosedTrade writes a closed position plus the decision that opened it,
// linked the way the attribution layer links them.
func seedClosedTrade(t *testing.T, at *AutoTrader, symbol string) *store.TraderPosition {
	t.Helper()

	record := &store.DecisionRecord{
		TraderID:    at.id,
		CycleNumber: 1,
		Timestamp:   time.Now().UTC(),
		CoTTrace:    "BTC broke out with strong momentum; entering long on the impulse.",
		Success:     true,
		Decisions: []store.DecisionAction{{
			ActionIndex: 0,
			Action:      "open_long",
			Symbol:      symbol,
			Confidence:  82,
			StopLoss:    64000,
			TakeProfit:  67000,
			Timestamp:   time.Now().UTC(),
			Success:     true,
		}},
	}
	if err := at.store.Decision().LogDecision(record); err != nil {
		t.Fatalf("log decision: %v", err)
	}

	nowMs := time.Now().UTC().UnixMilli()
	pos := &store.TraderPosition{
		TraderID:        at.id,
		Symbol:          symbol,
		Side:            "LONG",
		EntryQuantity:   1,
		Quantity:        0,
		EntryPrice:      65000,
		ExitPrice:       64000,
		EntryTime:       nowMs - int64(30*time.Minute/time.Millisecond),
		ExitTime:        nowMs,
		RealizedPnL:     -1000,
		Leverage:        10,
		Status:          "CLOSED",
		CloseReason:     "stop_loss",
		EntryDecisionID: record.ID,
		CreatedAt:       nowMs,
		UpdatedAt:       nowMs,
	}
	if err := at.store.Position().Create(pos); err != nil {
		t.Fatalf("create position: %v", err)
	}
	return pos
}

// The full path: a closed trade becomes a shadow lesson that is not yet shown
// to the model.
func TestReflectOneClosedTradeStoresShadowLesson(t *testing.T) {
	llm := &agentMockLLM{responses: []*mcp.LLMResponse{{Content: validLessonsResponse}}}
	at := newLearningTrader(t, llm)
	pos := seedClosedTrade(t, at, "BTCUSDT")

	at.reflectOneClosedTrade(pos)

	reflections, err := at.store.Lesson().ListReflections(at.id, 10)
	if err != nil {
		t.Fatalf("list reflections: %v", err)
	}
	if len(reflections) != 1 {
		t.Fatalf("got %d reflections, want 1", len(reflections))
	}
	if reflections[0].Status != store.ReflectionDone {
		t.Fatalf("reflection status = %q, want %q", reflections[0].Status, store.ReflectionDone)
	}
	if reflections[0].Verdict != "loss_avoidable" {
		t.Fatalf("verdict = %q", reflections[0].Verdict)
	}

	lessons, err := at.store.Lesson().List(at.id, "", 10)
	if err != nil {
		t.Fatalf("list lessons: %v", err)
	}
	if len(lessons) != 1 {
		t.Fatalf("got %d lessons, want 1", len(lessons))
	}
	if lessons[0].Status != store.LessonShadow {
		t.Fatalf("a first-observation lesson must stay in shadow, got %q", lessons[0].Status)
	}
	if !strings.Contains(lessons[0].Statement, "pullback") {
		t.Fatalf("unexpected statement: %q", lessons[0].Statement)
	}
}

// The prompt must carry the original reasoning, otherwise the reflection is
// judging an outcome with no belief attached to it.
func TestReflectionPromptCarriesOriginalReasoning(t *testing.T) {
	llm := &agentMockLLM{responses: []*mcp.LLMResponse{{Content: validLessonsResponse}}}
	at := newLearningTrader(t, llm)
	pos := seedClosedTrade(t, at, "BTCUSDT")

	input, ok := at.buildReflectionInput(pos)
	if !ok {
		t.Fatal("reflection input should be available when the entry decision is linked")
	}
	if !strings.Contains(input.CoTTrace, "broke out with strong momentum") {
		t.Fatalf("original reasoning missing: %q", input.CoTTrace)
	}
	if input.Confidence != 82 {
		t.Fatalf("confidence = %d, want 82", input.Confidence)
	}
	// Long, entry 65000 → exit 64000 at 10x is roughly -15% on margin.
	if input.PnLPctMargin > -14 || input.PnLPctMargin < -16 {
		t.Fatalf("return on margin = %.2f, want about -15", input.PnLPctMargin)
	}
}

// Without a linked decision there is no (belief, outcome) pair, so the trade is
// skipped rather than reflected on from the outcome alone.
func TestReflectionSkipsTradesWithoutLinkedDecision(t *testing.T) {
	llm := &agentMockLLM{responses: []*mcp.LLMResponse{{Content: validLessonsResponse}}}
	at := newLearningTrader(t, llm)

	pos := seedClosedTrade(t, at, "BTCUSDT")
	pos.EntryDecisionID = 0

	at.reflectOneClosedTrade(pos)

	if llm.calls != 0 {
		t.Fatalf("LLM should not be called without the original reasoning, got %d calls", llm.calls)
	}
	reflections, _ := at.store.Lesson().ListReflections(at.id, 10)
	if len(reflections) != 1 || reflections[0].Status != store.ReflectionSkipped {
		t.Fatalf("expected one skipped reflection, got %+v", reflections)
	}
}

// A malformed response must be recorded and discarded, never partially stored.
func TestReflectionDiscardsMalformedResponse(t *testing.T) {
	llm := &agentMockLLM{responses: []*mcp.LLMResponse{{Content: "I think you should buy more."}}}
	at := newLearningTrader(t, llm)
	pos := seedClosedTrade(t, at, "BTCUSDT")

	at.reflectOneClosedTrade(pos)

	reflections, _ := at.store.Lesson().ListReflections(at.id, 10)
	if len(reflections) != 1 || reflections[0].Status != store.ReflectionParseFailed {
		t.Fatalf("expected parse_failed, got %+v", reflections)
	}
	lessons, _ := at.store.Lesson().List(at.id, "", 10)
	if len(lessons) != 0 {
		t.Fatalf("malformed response must not produce lessons, got %d", len(lessons))
	}
}

// Reflecting twice on the same position must not re-bill the LLM.
func TestReflectionIsIdempotentPerPosition(t *testing.T) {
	llm := &agentMockLLM{responses: []*mcp.LLMResponse{
		{Content: validLessonsResponse},
		{Content: validLessonsResponse},
	}}
	at := newLearningTrader(t, llm)
	pos := seedClosedTrade(t, at, "BTCUSDT")

	at.reflectOneClosedTrade(pos)
	at.reflectOneClosedTrade(pos)

	if llm.calls != 1 {
		t.Fatalf("LLM called %d times for the same position, want 1", llm.calls)
	}
}

// Once promoted, a lesson must actually reach the single-shot prompt.
func TestPromotedLessonIsInjectedIntoPrompt(t *testing.T) {
	llm := &agentMockLLM{responses: []*mcp.LLMResponse{{Content: validLessonsResponse}}}
	at := newLearningTrader(t, llm)
	pos := seedClosedTrade(t, at, "BTCUSDT")

	at.reflectOneClosedTrade(pos)

	lessons, _ := at.store.Lesson().List(at.id, "", 10)
	if len(lessons) != 1 {
		t.Fatalf("expected one lesson, got %d", len(lessons))
	}
	if err := at.store.Lesson().SetStatus(at.id, lessons[0].ID, store.LessonActive); err != nil {
		t.Fatalf("promote: %v", err)
	}

	ctx := &kernel.Context{
		CandidateCoins: []kernel.CandidateCoin{{Symbol: "BTCUSDT"}},
	}
	at.attachLessonsToContext(ctx)

	if len(ctx.Lessons) != 1 {
		t.Fatalf("promoted lesson was not recalled, got %d", len(ctx.Lessons))
	}

	prompt := at.strategyEngine.BuildUserPrompt(ctx)
	if !strings.Contains(prompt, "Learned Lessons") {
		t.Fatal("lessons section missing from the prompt")
	}
	if !strings.Contains(prompt, "pullback") {
		t.Fatal("lesson statement missing from the prompt")
	}
	if !strings.Contains(prompt, "priors, not commands") {
		t.Fatal("the framing that stops lessons being read as orders is missing")
	}
}

// Agent mode pulls lessons via the tool, so the prompt path must stay out of it.
func TestAgentModeDoesNotPushLessonsIntoPrompt(t *testing.T) {
	llm := &agentMockLLM{responses: []*mcp.LLMResponse{{Content: validLessonsResponse}}}
	at := newLearningTrader(t, llm)
	at.config.StrategyConfig.AgentMode = true

	pos := seedClosedTrade(t, at, "BTCUSDT")
	at.reflectOneClosedTrade(pos)
	lessons, _ := at.store.Lesson().List(at.id, "", 10)
	_ = at.store.Lesson().SetStatus(at.id, lessons[0].ID, store.LessonActive)

	ctx := &kernel.Context{CandidateCoins: []kernel.CandidateCoin{{Symbol: "BTCUSDT"}}}
	at.attachLessonsToContext(ctx)

	if len(ctx.Lessons) != 0 {
		t.Fatalf("agent mode must not push lessons into the prompt, got %d", len(ctx.Lessons))
	}

	st := &agentCycleState{ctx: ctx, record: &store.DecisionRecord{}}
	result := at.toolRecallLessons(`{}`, st)
	if !strings.Contains(result, "pullback") {
		t.Fatalf("recall_lessons should return the promoted lesson, got %s", result)
	}
}

// Learning is opt-in; a strategy that has not enabled it must never reflect.
func TestLearningDisabledSkipsEverything(t *testing.T) {
	llm := &agentMockLLM{responses: []*mcp.LLMResponse{{Content: validLessonsResponse}}}
	at := newLearningTrader(t, llm)
	at.config.StrategyConfig.Learning.Enabled = false

	at.reflectOnNewlyClosedTrades()

	if llm.calls != 0 {
		t.Fatalf("disabled learning still called the LLM %d times", llm.calls)
	}
}

// Seeding must land on the NEWEST close. Taking the oldest-but-N would put the
// watermark far in the past and make the loop crawl through history at the rate
// limit, never reaching the present.
func TestSeedWatermarkUsesNewestClose(t *testing.T) {
	llm := &agentMockLLM{}
	at := newLearningTrader(t, llm)

	nowMs := time.Now().UTC().UnixMilli()
	for i := 0; i < 5; i++ {
		pos := &store.TraderPosition{
			TraderID:    at.id,
			Symbol:      "BTCUSDT",
			Side:        "LONG",
			Quantity:    0,
			EntryPrice:  100,
			ExitPrice:   101,
			EntryTime:   nowMs - int64((10-i)*60_000),
			ExitTime:    nowMs - int64((5-i)*60_000),
			Status:      "CLOSED",
			RealizedPnL: 1,
		}
		// Create() forces status to OPEN; CreateOpenPosition respects an
		// explicitly closed row.
		if err := at.store.Position().CreateOpenPosition(pos); err != nil {
			t.Fatalf("create position %d: %v", i, err)
		}
	}
	newestExit := nowMs - int64(1*60_000)

	at.seedReflectionWatermark()

	watermark, err := at.store.Lesson().ReflectionWatermark(at.id)
	if err != nil {
		t.Fatalf("watermark: %v", err)
	}
	if watermark != newestExit {
		t.Fatalf("watermark = %d, want the newest close %d", watermark, newestExit)
	}

	// Nothing older should now be picked up.
	pending, err := at.store.Position().GetClosedPositionsSince(at.id, watermark, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("seeding left %d historical trades to replay", len(pending))
	}
}

// The symbol whitelist must reflect what the account trades NOW: one lesson
// naming a symbol outside it discards the entire batch review.
func TestKnownSymbolsCoversRecentTrades(t *testing.T) {
	llm := &agentMockLLM{}
	at := newLearningTrader(t, llm)

	nowMs := time.Now().UTC().UnixMilli()
	symbols := []string{"OLDCOIN", "MIDCOIN", "NEWCOIN"}
	for i, symbol := range symbols {
		pos := &store.TraderPosition{
			TraderID:   at.id,
			Symbol:     symbol,
			Side:       "LONG",
			EntryPrice: 100,
			ExitPrice:  101,
			EntryTime:  nowMs - int64((10-i)*60_000),
			ExitTime:   nowMs - int64((5-i)*60_000),
			Status:     "CLOSED",
		}
		if err := at.store.Position().CreateOpenPosition(pos); err != nil {
			t.Fatalf("create %s: %v", symbol, err)
		}
	}

	known := at.knownSymbols()
	found := map[string]bool{}
	for _, symbol := range known {
		found[symbol] = true
	}
	if !found["NEWCOIN"] {
		t.Fatalf("most recently traded symbol missing from whitelist: %v", known)
	}
}
