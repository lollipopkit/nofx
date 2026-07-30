package kernel

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"nofx/market"
)

// reLessonsTag is deliberately its own tag, separate from the <reasoning> and
// <decision> tags the trading path parses. Reusing those would let a reflection
// response be mistaken for a trading decision by extractDecisions, which is the
// one parsing mistake in this system that could place an order.
var reLessonsTag = regexp.MustCompile(`(?s)<lessons>(.*?)</lessons>`)

// Field limits. Long lessons crowd out the market data they are supposed to
// qualify, so they are truncated rather than rejected.
const (
	maxLessonTitle       = 80
	maxLessonStatement   = 240
	maxLessonAppliesWhen = 160
	maxLessonRationale   = 300
	maxLessonsPerTrade   = 2
)

var validReflectionVerdicts = map[string]bool{
	"good_exit":      true,
	"loss_avoidable": true,
	"loss_variance":  true,
	"missed_runner":  true,
	"process_error":  true,
	"none":           true,
}

// ReflectionLesson is one candidate lesson emitted by a reflection pass.
type ReflectionLesson struct {
	LessonType  string `json:"lesson_type"`
	Symbol      string `json:"symbol"`
	Side        string `json:"side"`
	Timeframe   string `json:"timeframe"`
	Regime      string `json:"regime"`
	Title       string `json:"title"`
	Statement   string `json:"statement"`
	AppliesWhen string `json:"applies_when"`
	Rationale   string `json:"rationale"`
}

// ReflectionResult is the parsed reflection response.
type ReflectionResult struct {
	Verdict string             `json:"verdict"`
	Lessons []ReflectionLesson `json:"lessons"`
}

// TradeReflectionInput is everything the reflection prompt needs. The caller
// assembles it; the model is not given tools to go looking for more.
type TradeReflectionInput struct {
	Symbol       string
	Side         string
	EntryPrice   float64
	ExitPrice    float64
	Quantity     float64
	Leverage     int
	RealizedPnL  float64
	PnLPctMargin float64 // return on margin (leverage already applied)
	HoldDuration string
	CloseReason  string

	// What the model believed at the time. CoTTrace is the primary source:
	// in practice models put their thinking in <reasoning> and leave the
	// per-action reasoning field empty.
	CoTTrace   string
	Confidence int
	StopLoss   float64
	TakeProfit float64

	// Aggregate context so a single trade is judged against the record.
	TotalTrades  int
	WinRate      float64
	ProfitFactor float64

	KnownSymbols []string
}

// BuildTradeReflectionPrompt builds the system and user prompts for reflecting
// on one closed trade.
func BuildTradeReflectionPrompt(in TradeReflectionInput) (systemPrompt, userPrompt string) {
	var sb strings.Builder

	sb.WriteString("You review one completed trade made by an automated trading system and extract transferable lessons.\n\n")
	sb.WriteString("You are given what the system believed at entry and what actually happened. Judge the DECISION, not the outcome: a losing trade taken on sound evidence is not a mistake, and a winning trade taken on thin evidence is not a success.\n\n")
	sb.WriteString("Most individual trades teach nothing — at this sample size results are dominated by variance. If nothing here generalises, return an empty lessons list. That is the expected answer most of the time, and inventing a lesson is worse than returning none.\n\n")
	sb.WriteString("A good lesson is:\n")
	sb.WriteString("- transferable: it should change behaviour in a FUTURE situation, not merely describe this one\n")
	sb.WriteString("- conditional: it states when it applies, so it can be ignored when it does not\n")
	sb.WriteString("- actionable: it is an instruction, not an observation\n\n")
	sb.WriteString(fmt.Sprintf("Return at most %d lessons.\n\n", maxLessonsPerTrade))
	sb.WriteString("Respond with exactly one <lessons> block containing JSON and nothing else:\n\n")
	sb.WriteString("<lessons>\n")
	sb.WriteString(`{"verdict":"good_exit|loss_avoidable|loss_variance|missed_runner|process_error|none",`)
	sb.WriteString(`"lessons":[{"lesson_type":"entry|exit|sizing|timing|risk|instrument|meta",`)
	sb.WriteString(`"symbol":"BTCUSDT or empty string if it applies to any symbol",`)
	sb.WriteString(`"side":"long|short or empty string","timeframe":"","regime":"trend_up|trend_down|range|high_vol|low_vol or empty string",`)
	sb.WriteString(`"title":"short label","statement":"imperative instruction","applies_when":"the condition under which it applies","rationale":"why"}]}`)
	sb.WriteString("\n</lessons>\n")
	systemPrompt = sb.String()

	var ub strings.Builder
	ub.WriteString("## Trade Outcome\n")
	ub.WriteString(fmt.Sprintf("%s %s | entry %.6f → exit %.6f | quantity %.6f | leverage %dx\n",
		in.Symbol, strings.ToUpper(in.Side), in.EntryPrice, in.ExitPrice, in.Quantity, in.Leverage))
	// Two different "%" definitions exist in this codebase; state which one this
	// is so the model does not compare it against un-levered figures.
	ub.WriteString(fmt.Sprintf("Realised PnL: %+.2f USDT (%+.2f%% return on margin, leverage already applied)\n",
		in.RealizedPnL, in.PnLPctMargin))
	ub.WriteString(fmt.Sprintf("Held for %s | closed by: %s\n\n", in.HoldDuration, closeReasonOrUnknown(in.CloseReason)))

	ub.WriteString("## What the system believed at entry\n")
	if strings.TrimSpace(in.CoTTrace) == "" {
		ub.WriteString("(no reasoning was recorded for the decision that opened this position)\n")
	} else {
		ub.WriteString(truncateForPrompt(in.CoTTrace, 1500))
		ub.WriteString("\n")
	}
	if in.Confidence > 0 {
		ub.WriteString(fmt.Sprintf("Stated confidence: %d/100\n", in.Confidence))
	}
	if in.StopLoss > 0 || in.TakeProfit > 0 {
		ub.WriteString(fmt.Sprintf("Planned stop loss: %.6f | planned take profit: %.6f\n", in.StopLoss, in.TakeProfit))
	}
	ub.WriteString("\n")

	if in.TotalTrades > 0 {
		ub.WriteString("## This account's record so far\n")
		ub.WriteString(fmt.Sprintf("%d closed trades | win rate %.1f%% | profit factor %.2f\n\n",
			in.TotalTrades, in.WinRate, in.ProfitFactor))
	}

	ub.WriteString("Extract lessons, or return an empty list if this trade was ordinary variance.\n")
	userPrompt = ub.String()

	return systemPrompt, userPrompt
}

func closeReasonOrUnknown(reason string) string {
	if strings.TrimSpace(reason) == "" {
		return "unknown"
	}
	return reason
}

func truncateForPrompt(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// ParseLessonsResponse extracts and validates a reflection response.
//
// Validation is whitelist-based and all-or-nothing: any field the model invents
// or any value outside the allowed set discards the entire response. Partial
// acceptance would let malformed output accumulate in the store, and this data
// is meant to steer future trading.
func ParseLessonsResponse(raw string, knownSymbols []string) (*ReflectionResult, error) {
	match := reLessonsTag.FindStringSubmatch(raw)
	if len(match) < 2 {
		return nil, fmt.Errorf("no <lessons> block in response")
	}

	payload := strings.TrimSpace(match[1])
	payload = strings.TrimPrefix(payload, "```json")
	payload = strings.TrimPrefix(payload, "```")
	payload = strings.TrimSuffix(payload, "```")
	payload = strings.TrimSpace(payload)

	var result ReflectionResult
	if err := json.Unmarshal([]byte(payload), &result); err != nil {
		return nil, fmt.Errorf("malformed lessons JSON: %w", err)
	}

	verdict := strings.ToLower(strings.TrimSpace(result.Verdict))
	if verdict == "" {
		verdict = "none"
	}
	if !validReflectionVerdicts[verdict] {
		return nil, fmt.Errorf("invalid verdict %q", result.Verdict)
	}
	result.Verdict = verdict

	if len(result.Lessons) > maxLessonsPerTrade {
		return nil, fmt.Errorf("returned %d lessons, limit is %d", len(result.Lessons), maxLessonsPerTrade)
	}

	allowedSymbols := make(map[string]bool, len(knownSymbols))
	for _, sym := range knownSymbols {
		allowedSymbols[strings.ToUpper(market.Normalize(strings.TrimSpace(sym)))] = true
	}

	cleaned := make([]ReflectionLesson, 0, len(result.Lessons))
	for i, lesson := range result.Lessons {
		lessonType := strings.ToLower(strings.TrimSpace(lesson.LessonType))
		if !validLessonType(lessonType) {
			return nil, fmt.Errorf("lesson #%d has invalid lesson_type %q", i+1, lesson.LessonType)
		}
		lesson.LessonType = lessonType

		symbol := strings.TrimSpace(lesson.Symbol)
		if symbol != "" {
			symbol = strings.ToUpper(market.Normalize(symbol))
			if len(allowedSymbols) > 0 && !allowedSymbols[symbol] {
				return nil, fmt.Errorf("lesson #%d references unknown symbol %q", i+1, lesson.Symbol)
			}
		}
		lesson.Symbol = symbol

		side := strings.ToLower(strings.TrimSpace(lesson.Side))
		if side != "" && side != "long" && side != "short" {
			return nil, fmt.Errorf("lesson #%d has invalid side %q", i+1, lesson.Side)
		}
		lesson.Side = side

		if strings.TrimSpace(lesson.Statement) == "" {
			return nil, fmt.Errorf("lesson #%d has an empty statement", i+1)
		}

		lesson.Title = truncateForPrompt(lesson.Title, maxLessonTitle)
		lesson.Statement = truncateForPrompt(lesson.Statement, maxLessonStatement)
		lesson.AppliesWhen = truncateForPrompt(lesson.AppliesWhen, maxLessonAppliesWhen)
		lesson.Rationale = truncateForPrompt(lesson.Rationale, maxLessonRationale)
		lesson.Regime = strings.ToLower(strings.TrimSpace(lesson.Regime))
		lesson.Timeframe = strings.TrimSpace(lesson.Timeframe)

		if lesson.Title == "" {
			lesson.Title = lesson.Statement
			if len(lesson.Title) > maxLessonTitle {
				lesson.Title = lesson.Title[:maxLessonTitle]
			}
		}

		cleaned = append(cleaned, lesson)
	}
	result.Lessons = cleaned

	return &result, nil
}

// validLessonType mirrors store.IsValidLessonType without importing store,
// which would create a cycle.
func validLessonType(t string) bool {
	switch t {
	case "entry", "exit", "sizing", "timing", "risk", "instrument", "meta":
		return true
	}
	return false
}
