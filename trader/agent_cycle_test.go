package trader

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/mcp"
	"nofx/store"
)

// agentMockLLM replays a scripted sequence of LLM responses.
type agentMockLLM struct {
	responses []*mcp.LLMResponse
	calls     int
	lastReq   *mcp.Request
}

func (m *agentMockLLM) SetAPIKey(string, string, string) {}
func (m *agentMockLLM) SetTimeout(time.Duration)         {}

func (m *agentMockLLM) CallWithMessages(string, string) (string, error) {
	r, err := m.next()
	if err != nil {
		return "", err
	}
	return r.Content, nil
}

func (m *agentMockLLM) CallWithRequest(req *mcp.Request) (string, error) {
	r, err := m.next()
	if err != nil {
		return "", err
	}
	return r.Content, nil
}

func (m *agentMockLLM) CallWithRequestStream(req *mcp.Request, onChunk func(string)) (string, error) {
	r, err := m.next()
	if err != nil {
		return "", err
	}
	return r.Content, nil
}

func (m *agentMockLLM) CallWithRequestFull(req *mcp.Request) (*mcp.LLMResponse, error) {
	m.lastReq = req
	return m.next()
}

func (m *agentMockLLM) next() (*mcp.LLMResponse, error) {
	if m.calls < len(m.responses) {
		r := m.responses[m.calls]
		m.calls++
		return r, nil
	}
	// Default: end the loop rather than spinning forever.
	m.calls++
	return &mcp.LLMResponse{Content: "done"}, nil
}

func agentToolCall(id, name string, args map[string]any) *mcp.LLMResponse {
	raw, _ := json.Marshal(args)
	return &mcp.LLMResponse{
		ToolCalls: []mcp.ToolCall{{
			ID:       id,
			Type:     "function",
			Function: mcp.ToolCallFunction{Name: name, Arguments: string(raw)},
		}},
	}
}

// newAgentTrader builds an AutoTrader wired only as far as the agent loop needs:
// no exchange, no store. Action tools that reach execution will fail, which is
// exactly what the gate tests assert against.
func newAgentTrader(t *testing.T, llm mcp.AIClient) *AutoTrader {
	t.Helper()

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.AgentMode = true
	engine := kernel.NewStrategyEngine(&cfg)

	return &AutoTrader{
		id:             "trader-test",
		name:           "agent-test",
		mcpClient:      llm,
		strategyEngine: engine,
		isRunning:      true,
		config: AutoTraderConfig{
			StrategyConfig: &cfg,
		},
	}
}

func agentTestContext() *kernel.Context {
	return &kernel.Context{
		CurrentTime: time.Now().Format(time.RFC3339),
		Account: kernel.AccountInfo{
			TotalEquity:      10000,
			AvailableBalance: 5000,
		},
		CandidateCoins: []kernel.CandidateCoin{{Symbol: "BTCUSDT"}},
		Positions:      []kernel.PositionInfo{},
	}
}

// The loop must keep going across several tool calls and stop when the model
// says it is finished.
func TestAgentCycleRunsMultipleToolCallsUntilFinish(t *testing.T) {
	llm := &agentMockLLM{responses: []*mcp.LLMResponse{
		agentToolCall("1", toolGetAccount, map[string]any{}),
		agentToolCall("2", toolGetCandidates, map[string]any{}),
		agentToolCall("3", toolFinish, map[string]any{"summary": "no setup worth taking"}),
	}}
	at := newAgentTrader(t, llm)
	record := &store.DecisionRecord{}

	if err := at.runAgentCycle(agentTestContext(), record); err != nil {
		t.Fatalf("agent cycle: %v", err)
	}

	if llm.calls != 3 {
		t.Fatalf("LLM calls = %d, want 3 (loop must continue across tool calls)", llm.calls)
	}
	if len(record.Decisions) != 1 || record.Decisions[0].Action != "wait" {
		t.Fatalf("a cycle that traded nothing should still record a wait action, got %+v", record.Decisions)
	}
	if !strings.Contains(record.CoTTrace, "no setup worth taking") {
		t.Fatalf("finish summary missing from trace: %q", record.CoTTrace)
	}
}

// A model that never finishes must be stopped by the iteration cap.
func TestAgentCycleStopsAtIterationCap(t *testing.T) {
	responses := make([]*mcp.LLMResponse, agentMaxIterations+5)
	for i := range responses {
		responses[i] = agentToolCall(fmt.Sprintf("%d", i), toolGetAccount, map[string]any{})
	}
	llm := &agentMockLLM{responses: responses}
	at := newAgentTrader(t, llm)
	record := &store.DecisionRecord{}

	if err := at.runAgentCycle(agentTestContext(), record); err != nil {
		t.Fatalf("agent cycle: %v", err)
	}
	if llm.calls != agentMaxIterations {
		t.Fatalf("LLM calls = %d, want exactly the cap %d", llm.calls, agentMaxIterations)
	}
}

// Safe mode must block opening tools even though the model called them.
func TestAgentToolsRespectSafeMode(t *testing.T) {
	at := newAgentTrader(t, &agentMockLLM{})
	at.safeMode = true
	at.safeModeReason = "AI failed 3 consecutive times"

	st := &agentCycleState{ctx: agentTestContext(), record: &store.DecisionRecord{}}
	result := at.toolTradeAction(toolOpenLong, `{"symbol":"BTCUSDT","position_size_usd":100,"leverage":5,"stop_loss":1,"take_profit":2,"confidence":90,"reasoning":"x"}`, st)

	if !strings.Contains(result, "safe mode") {
		t.Fatalf("safe mode must block opens, got %s", result)
	}
	if len(st.record.Decisions) != 0 {
		t.Fatalf("blocked order must not be recorded as an executed decision")
	}
}

// A symbol outside the strategy universe must be refused.
func TestAgentToolsRejectSymbolOutsideUniverse(t *testing.T) {
	at := newAgentTrader(t, &agentMockLLM{})
	st := &agentCycleState{ctx: agentTestContext(), record: &store.DecisionRecord{}}

	result := at.toolTradeAction(toolOpenLong, `{"symbol":"DOGEUSDT","position_size_usd":100,"leverage":5,"stop_loss":1,"take_profit":2,"confidence":90,"reasoning":"x"}`, st)

	if !strings.Contains(result, "tradable universe") {
		t.Fatalf("out-of-universe symbol must be refused, got %s", result)
	}
	if len(st.record.Decisions) != 0 {
		t.Fatalf("refused order must not be recorded")
	}
}

// Risk validation runs on the tool path too — a below-minimum confidence is
// rejected rather than silently executed.
func TestAgentToolsApplyRiskValidation(t *testing.T) {
	at := newAgentTrader(t, &agentMockLLM{})
	st := &agentCycleState{ctx: agentTestContext(), record: &store.DecisionRecord{}}

	// Leverage 0 is invalid regardless of strategy configuration.
	result := at.toolTradeAction(toolOpenLong, `{"symbol":"BTCUSDT","position_size_usd":100,"leverage":0,"stop_loss":1,"take_profit":2,"confidence":90,"reasoning":"x"}`, st)

	if !strings.Contains(result, "risk validation") {
		t.Fatalf("invalid leverage must be rejected by validation, got %s", result)
	}
	if len(st.record.Decisions) != 0 {
		t.Fatalf("rejected order must not be recorded")
	}
}

// A stopped trader must not place orders even if the model keeps calling tools.
func TestAgentToolsRefuseWhenTraderStopped(t *testing.T) {
	at := newAgentTrader(t, &agentMockLLM{})
	at.isRunning = false

	st := &agentCycleState{ctx: agentTestContext(), record: &store.DecisionRecord{}}
	result := at.toolTradeAction(toolOpenLong, `{"symbol":"BTCUSDT","position_size_usd":100,"leverage":5,"stop_loss":1,"take_profit":2,"confidence":90,"reasoning":"x"}`, st)

	if !strings.Contains(result, "stopped") {
		t.Fatalf("stopped trader must refuse orders, got %s", result)
	}
}

// Malformed arguments must be reported back to the model as data, not abort the
// cycle — the model can then correct itself.
func TestAgentToolHandlesMalformedArguments(t *testing.T) {
	at := newAgentTrader(t, &agentMockLLM{})
	st := &agentCycleState{ctx: agentTestContext(), record: &store.DecisionRecord{}}

	result := at.executeAgentTool(mcp.ToolCall{
		ID:       "1",
		Function: mcp.ToolCallFunction{Name: toolOpenLong, Arguments: "not json"},
	}, st)

	if !strings.Contains(result, "invalid arguments") {
		t.Fatalf("malformed args should return an error result, got %s", result)
	}
}

// An unknown tool name is reported rather than panicking.
func TestAgentToolUnknownName(t *testing.T) {
	at := newAgentTrader(t, &agentMockLLM{})
	st := &agentCycleState{ctx: agentTestContext(), record: &store.DecisionRecord{}}

	result := at.executeAgentTool(mcp.ToolCall{
		ID:       "1",
		Function: mcp.ToolCallFunction{Name: "delete_everything", Arguments: "{}"},
	}, st)

	if !strings.Contains(result, "unknown tool") {
		t.Fatalf("unknown tool should be reported, got %s", result)
	}
}

// The tool definitions must actually be sent to the model, otherwise the loop
// silently degrades to single-shot behaviour.
func TestAgentCycleSendsToolDefinitions(t *testing.T) {
	llm := &agentMockLLM{responses: []*mcp.LLMResponse{
		agentToolCall("1", toolFinish, map[string]any{"summary": "done"}),
	}}
	at := newAgentTrader(t, llm)

	if err := at.runAgentCycle(agentTestContext(), &store.DecisionRecord{}); err != nil {
		t.Fatalf("agent cycle: %v", err)
	}
	if llm.lastReq == nil {
		t.Fatal("no request captured")
	}

	names := map[string]bool{}
	for _, tool := range llm.lastReq.Tools {
		names[tool.Function.Name] = true
	}
	for _, want := range []string{toolGetAccount, toolGetMarketData, toolOpenLong, toolCloseShort, toolFinish} {
		if !names[want] {
			t.Fatalf("tool %q was not offered to the model (got %v)", want, names)
		}
	}
}

// After the model opens a position, the cycle snapshot must show it. Otherwise
// a model that verifies its own work with get_positions sees nothing and
// concludes the order failed.
func TestExecutedOpenIsVisibleInSnapshot(t *testing.T) {
	ctx := agentTestContext()
	applyExecutedActionToContext(ctx, kernel.Decision{
		Symbol: "BTCUSDT", Action: "open_long", Leverage: 5,
	})

	if len(ctx.Positions) != 1 {
		t.Fatalf("snapshot has %d positions after an open, want 1", len(ctx.Positions))
	}
	if ctx.Positions[0].Side != "long" {
		t.Fatalf("side = %q, want long", ctx.Positions[0].Side)
	}

	// Closing it removes it again.
	applyExecutedActionToContext(ctx, kernel.Decision{Symbol: "BTCUSDT", Action: "close_long"})
	if len(ctx.Positions) != 0 {
		t.Fatalf("snapshot still shows %d positions after a close", len(ctx.Positions))
	}
}

// The duplicate-position throttle reads the same snapshot, so opening the same
// symbol twice in one cycle must be refused the second time.
func TestSecondOpenOfSameSymbolIsThrottled(t *testing.T) {
	at := newAgentTrader(t, &agentMockLLM{})
	st := &agentCycleState{ctx: agentTestContext(), record: &store.DecisionRecord{}}

	// Simulate the first open having gone through.
	applyExecutedActionToContext(st.ctx, kernel.Decision{
		Symbol: "BTCUSDT", Action: "open_long", Leverage: 5,
	})

	result := at.toolTradeAction(toolOpenLong,
		`{"symbol":"BTCUSDT","position_size_usd":100,"leverage":5,"stop_loss":1,"take_profit":2,"confidence":90,"reasoning":"again"}`, st)

	if !strings.Contains(result, "throttle") {
		t.Fatalf("re-opening a held symbol should be throttled, got %s", result)
	}
}

// A failing order still consumes the per-cycle open budget, matching the
// single-shot path — otherwise a model whose orders keep failing can retry
// until it exhausts the iteration cap.
func TestFailedOpenStillConsumesCycleBudget(t *testing.T) {
	at := newAgentTrader(t, &agentMockLLM{})
	st := &agentCycleState{ctx: agentTestContext(), record: &store.DecisionRecord{}}

	// No exchange is wired in this harness, so execution blows up after the
	// gates pass. The budget must already have been consumed by then.
	func() {
		defer func() { _ = recover() }()
		at.toolTradeAction(toolOpenLong,
			`{"symbol":"BTCUSDT","position_size_usd":100,"leverage":5,"stop_loss":1,"take_profit":2,"confidence":90,"reasoning":"x"}`, st)
	}()

	if st.opensAttempted != 1 {
		t.Fatalf("opensAttempted = %d, want 1 — the attempt must count even though it failed", st.opensAttempted)
	}
}
