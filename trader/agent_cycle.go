package trader

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"nofx/kernel"
	"nofx/mcp"
	"nofx/store"
)

// agentMaxIterations bounds one cycle's tool-calling loop. It is a safety stop,
// not a target: a cycle that hits it has almost certainly gone in circles, and
// leaving it unbounded would let a confused model burn tokens indefinitely
// between scans.
const agentMaxIterations = 12

// runAgentCycleAndSave wraps runAgentCycle with the bookkeeping the single-shot
// path performs around its own AI call: cost accounting, safe-mode escalation on
// repeated failures, and persisting the decision record.
func (at *AutoTrader) runAgentCycleAndSave(ctx *kernel.Context, record *store.DecisionRecord) error {
	at.logInfof("🤖 Running agent cycle (tool-calling loop)...")

	err := at.runAgentCycle(ctx, record)

	if at.store != nil {
		if chargeErr := at.store.AICharge().Record(at.id, at.aiModel, at.config.AIModel); chargeErr != nil {
			at.logWarnf("⚠️ Failed to record AI charge: %v", chargeErr)
		}
	}

	if err != nil {
		at.consecutiveAIFailures++
		record.Success = false
		record.ErrorMessage = fmt.Sprintf("Agent cycle failed: %v", err)

		if at.consecutiveAIFailures >= 3 && !at.safeMode {
			at.safeMode = true
			at.safeModeReason = fmt.Sprintf("AI failed %d consecutive times: %v", at.consecutiveAIFailures, err)
			at.logErrorf("🛡️ SAFE MODE ACTIVATED — AI failed %d times in a row. No new positions will be opened.", at.consecutiveAIFailures)
		}

		if saveErr := at.saveDecision(record); saveErr != nil {
			at.logWarnf("⚠ Failed to save decision record: %v", saveErr)
		}
		return err
	}

	if at.consecutiveAIFailures > 0 {
		at.logInfof("✅ AI recovered after %d consecutive failures", at.consecutiveAIFailures)
		at.consecutiveAIFailures = 0
		if at.safeMode {
			at.safeMode = false
			at.safeModeReason = ""
			at.logInfof("🛡️ Safe mode deactivated — AI is responding again")
		}
	}

	if saveErr := at.saveDecision(record); saveErr != nil {
		at.logWarnf("⚠ Failed to save decision record: %v", saveErr)
	}
	return nil
}

// runAgentCycle drives one trading cycle as a multi-turn tool-calling loop
// instead of a single request/response.
//
// The model reads what it wants via read-only tools and places orders via action
// tools, ending the cycle by calling finish_cycle (or by replying with plain
// text). Orders execute the moment the tool is called — every risk gate lives in
// the tool implementation, see toolTradeAction.
//
// The single-shot path remains the default; see StrategyConfig.AgentMode.
func (at *AutoTrader) runAgentCycle(ctx *kernel.Context, record *store.DecisionRecord) error {
	if at.mcpClient == nil {
		return fmt.Errorf("no AI client configured")
	}

	// Same preparation the single-shot path performs. Without it the snapshot
	// below is empty and the model concludes there is nothing to trade.
	if err := kernel.PrepareContext(ctx, at.mcpClient, at.strategyEngine); err != nil {
		return err
	}

	systemPrompt := at.buildAgentSystemPrompt()
	userPrompt := at.strategyEngine.BuildUserPrompt(ctx)

	record.SystemPrompt = systemPrompt
	record.InputPrompt = userPrompt

	st := &agentCycleState{ctx: ctx, record: record}
	tools := tradingTools()
	msgs := []mcp.Message{mcp.NewUserMessage(userPrompt)}

	var (
		trace      strings.Builder
		rawTurns   []string
		totalCalls int
		start      = time.Now()
	)

	for i := 0; i < agentMaxIterations; i++ {
		// The trader can be stopped mid-cycle; stop reasoning too, not just
		// order placement.
		at.isRunningMutex.RLock()
		running := at.isRunning
		at.isRunningMutex.RUnlock()
		if !running {
			at.logInfof("⏹ Trader stopped during agent cycle, aborting at iteration %d", i+1)
			break
		}

		builder := mcp.NewRequestBuilder().
			WithSystemPrompt(systemPrompt).
			AddConversationHistory(msgs).
			WithToolChoice("auto")
		for _, tool := range tools {
			builder = builder.AddTool(tool)
		}
		req, err := builder.Build()
		if err != nil {
			return fmt.Errorf("failed to build agent request: %w", err)
		}

		resp, err := at.mcpClient.CallWithRequestFull(req)
		if err != nil {
			return fmt.Errorf("AI API call failed (iteration %d): %w", i+1, err)
		}
		totalCalls++
		rawTurns = append(rawTurns, resp.Content)

		if reasoning := strings.TrimSpace(resp.ReasoningContent); reasoning != "" {
			trace.WriteString(reasoning)
			trace.WriteString("\n")
		}

		// No tool calls means the model is done talking.
		if len(resp.ToolCalls) == 0 {
			if final := strings.TrimSpace(resp.Content); final != "" {
				trace.WriteString(final)
				trace.WriteString("\n")
			}
			break
		}

		// Echo the assistant's tool calls back, then answer each one.
		msgs = append(msgs, mcp.Message{
			Role:             "assistant",
			ReasoningContent: resp.ReasoningContent,
			ToolCalls:        resp.ToolCalls,
		})

		for _, tc := range resp.ToolCalls {
			at.logInfof("🔧 [iter %d] %s %s", i+1, tc.Function.Name, compactArgs(tc.Function.Arguments))
			result := at.executeAgentTool(tc, st)

			trace.WriteString(fmt.Sprintf("→ %s(%s) = %s\n",
				tc.Function.Name, compactArgs(tc.Function.Arguments), truncate(result, 300)))
			record.ExecutionLog = append(record.ExecutionLog,
				fmt.Sprintf("🔧 %s %s → %s", tc.Function.Name, compactArgs(tc.Function.Arguments), truncate(result, 200)))

			msgs = append(msgs, mcp.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    result,
			})
		}

		if st.finished {
			if st.finishNote != "" {
				trace.WriteString("Summary: " + st.finishNote + "\n")
			}
			break
		}
	}

	if !st.finished && totalCalls >= agentMaxIterations {
		at.logWarnf("⚠️ Agent cycle hit the %d-iteration cap without finishing", agentMaxIterations)
		record.ExecutionLog = append(record.ExecutionLog,
			fmt.Sprintf("⚠️ agent stopped at the %d-iteration cap", agentMaxIterations))
	}

	record.CoTTrace = trace.String()
	record.RawResponse = strings.Join(rawTurns, "\n---\n")
	record.AIRequestDurationMs = time.Since(start).Milliseconds()

	// Record a no-op action so a cycle that decided to do nothing is still
	// visible in the decision log rather than looking like a missing cycle.
	if len(record.Decisions) == 0 {
		record.Decisions = append(record.Decisions, store.DecisionAction{
			ActionIndex: 0,
			Action:      "wait",
			Symbol:      "ALL",
			Reasoning:   st.finishNote,
			Timestamp:   time.Now().UTC(),
			Success:     true,
		})
	}

	if decisionsJSON, err := json.MarshalIndent(record.Decisions, "", "  "); err == nil {
		record.DecisionJSON = string(decisionsJSON)
	}

	at.logInfof("🤖 Agent cycle finished: %d LLM calls, %d actions", totalCalls, len(record.Decisions))
	return nil
}

// buildAgentSystemPrompt reuses the strategy's system prompt and appends the
// tool-loop protocol. Keeping the strategy half identical means personalised
// prompts and risk wording behave the same in both modes.
func (at *AutoTrader) buildAgentSystemPrompt() string {
	base := at.strategyEngine.BuildSystemPrompt(0, "balanced")

	var sb strings.Builder
	sb.WriteString(base)
	sb.WriteString("\n\n# 🔁 Agent Mode\n\n")
	sb.WriteString("You are running as an agent with tools instead of producing a single decision block. ")
	sb.WriteString("Work iteratively: inspect what you need, then act.\n\n")
	sb.WriteString("- The market snapshot below is your starting point. Use `get_market_data`, `get_positions`, `get_account`, `get_candidates` and `get_recent_trades` to pull anything else you need before committing.\n")
	sb.WriteString("- `open_long`, `open_short`, `close_long` and `close_short` place REAL orders the moment you call them. There is no confirmation step and no undo.\n")
	sb.WriteString("- Backend risk limits still apply and may clamp your leverage or reduce your size. A tool result describing a rejection is final for this cycle — do not retry the same order with different numbers to get around a limit.\n")
	sb.WriteString("- Call `finish_cycle` when you are done, including when the correct action is to do nothing. Doing nothing is a legitimate outcome; do not manufacture a trade to fill the cycle.\n")
	sb.WriteString("- The output-format rules about `<reasoning>` and `<decision>` tags do NOT apply in this mode. Use tool calls instead.\n")
	sb.WriteString(fmt.Sprintf("- You have at most %d turns in this cycle. Spend them on evidence you will actually use.\n", agentMaxIterations))

	return sb.String()
}

func compactArgs(raw string) string {
	compact := strings.Join(strings.Fields(raw), " ")
	return truncate(compact, 160)
}

// truncate shortens text to at most max bytes without splitting a rune. This
// text is persisted as the decision trace, so a mid-rune cut would corrupt it.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
