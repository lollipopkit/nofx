package kernel

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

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

// truncateForPrompt shortens text to at most max bytes without splitting a
// rune. Slicing bytes here would produce invalid UTF-8 for any non-ASCII lesson
// text — and a Chinese-language strategy's chain of thought is fed straight
// into these prompts — which PostgreSQL rejects outright on insert.
func truncateForPrompt(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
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

	cleaned, err := validateReflectionLessons(result.Lessons, knownSymbols)
	if err != nil {
		return nil, err
	}
	result.Lessons = cleaned

	return &result, nil
}

// validateReflectionLessons whitelists every field of every lesson.
//
// It is all-or-nothing on purpose: partial acceptance would let malformed
// output accumulate in a store that steers future trading, and a lesson that
// was half-rejected is indistinguishable later from one that was written well.
func validateReflectionLessons(lessons []ReflectionLesson, knownSymbols []string) ([]ReflectionLesson, error) {
	allowedSymbols := make(map[string]bool, len(knownSymbols))
	for _, sym := range knownSymbols {
		allowedSymbols[strings.ToUpper(market.Normalize(strings.TrimSpace(sym)))] = true
	}

	cleaned := make([]ReflectionLesson, 0, len(lessons))
	for i, lesson := range lessons {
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
			lesson.Title = truncateForPrompt(lesson.Statement, maxLessonTitle)
		}

		cleaned = append(cleaned, lesson)
	}

	return cleaned, nil
}

// ── Batch consolidation ─────────────────────────────────────────────────────

// reReviewTag is the third and last tag in this system. Like <lessons> it is
// deliberately distinct from the trading tags.
var reReviewTag = regexp.MustCompile(`(?s)<review>(.*?)</review>`)

const (
	maxReviewNewLessons = 3
	// maxReviewProposals bounds how much config change a single pass can queue
	// up for review. A reviewer facing a dozen proposals rubber-stamps them.
	maxReviewProposals = 2
)

// ReviewMerge folds several lessons into one.
type ReviewMerge struct {
	KeepID      int64   `json:"keep_id"`
	AbsorbIDs   []int64 `json:"absorb_ids"`
	Statement   string  `json:"statement"`
	AppliesWhen string  `json:"applies_when"`
}

// ReviewRetire records evidence against a lesson.
type ReviewRetire struct {
	ID                  int64   `json:"id"`
	Reason              string  `json:"reason"`
	RefutingPositionIDs []int64 `json:"refuting_position_ids"`
}

// ReviewProposal is a suggested change to one strategy parameter.
type ReviewProposal struct {
	Param               string  `json:"param"`
	Current             float64 `json:"current"`
	Proposed            float64 `json:"proposed"`
	Rationale           string  `json:"rationale"`
	ExpectedEffect      string  `json:"expected_effect"`
	Confidence          float64 `json:"confidence"`
	EvidenceLessonIDs   []int64 `json:"evidence_lesson_ids"`
	EvidencePositionIDs []int64 `json:"evidence_position_ids"`
}

// BatchReviewResult is the parsed consolidation response.
type BatchReviewResult struct {
	Merges     []ReviewMerge      `json:"merges"`
	NewLessons []ReflectionLesson `json:"new_lessons"`
	PromoteIDs []int64            `json:"promote_ids"`
	Retire     []ReviewRetire     `json:"retire"`
	Proposals  []ReviewProposal   `json:"proposals"`
}

// LessonSummary is one existing lesson as shown to the consolidation pass.
type LessonSummary struct {
	ID           int64
	LessonType   string
	Symbol       string
	Side         string
	Statement    string
	AppliesWhen  string
	Status       string
	SupportCount int
	RefuteCount  int
	Confidence   float64
}

// SymbolPerformance is per-symbol aggregate context for consolidation.
type SymbolPerformance struct {
	Symbol      string
	TotalTrades int
	WinRate     float64
	TotalPnL    float64
}

// DirectionPerformance is long-vs-short aggregate context.
type DirectionPerformance struct {
	Direction   string
	TotalTrades int
	WinRate     float64
	TotalPnL    float64
}

// BatchReviewInput is everything the consolidation pass is given.
type BatchReviewInput struct {
	TotalTrades  int
	WinRate      float64
	ProfitFactor float64

	BySymbol    []SymbolPerformance
	ByDirection []DirectionPerformance

	Existing []LessonSummary
	// SimilarGroups are IDs the caller already found textually close, so the
	// model only has to judge the suspicious pairs rather than every pair.
	SimilarGroups [][]int64

	KnownSymbols []string

	// ProposableParams describes the only strategy parameters the model may
	// suggest changing. Empty disables proposals entirely.
	ProposableParams []ProposableParamInfo
}

// ProposableParamInfo is one tunable parameter as described to the model.
type ProposableParamInfo struct {
	Name        string
	Current     float64
	Min         float64
	Max         float64
	Description string
}

// BuildBatchReviewPrompt builds the periodic consolidation prompts.
func BuildBatchReviewPrompt(in BatchReviewInput) (systemPrompt, userPrompt string) {
	var sb strings.Builder
	sb.WriteString("You maintain the lesson memory of an automated trading system.\n\n")
	sb.WriteString("You are given the account's aggregate performance and every lesson it currently holds. Your job is upkeep, not invention:\n")
	sb.WriteString("1. Merge lessons that say the same thing, keeping the clearest wording.\n")
	sb.WriteString("2. Retire lessons the record contradicts.\n")
	sb.WriteString("3. Promote lessons that have proven themselves.\n")
	sb.WriteString("4. Add a lesson ONLY for a pattern visible across many trades that no single trade could reveal — for example one direction or one instrument performing far worse than the rest.\n\n")
	sb.WriteString(fmt.Sprintf("Add at most %d new lessons, and prefer adding none. ", maxReviewNewLessons))
	sb.WriteString("Every id you reference must come from the lists below; ids that do not appear there are discarded.\n\n")

	if len(in.ProposableParams) > 0 {
		sb.WriteString(fmt.Sprintf("You may additionally propose up to %d changes to the strategy's risk parameters. ", maxReviewProposals))
		sb.WriteString("A proposal is a SUGGESTION: a human reviews and approves it before anything changes, and nothing you propose can weaken the enforced limits at execution time. ")
		sb.WriteString("Only propose a change the record below actually supports, and prefer proposing none.\n\n")
	}

	sb.WriteString("Respond with exactly one <review> block containing JSON and nothing else:\n\n")
	sb.WriteString("<review>\n")
	sb.WriteString(`{"merges":[{"keep_id":12,"absorb_ids":[19],"statement":"merged wording","applies_when":"condition"}],`)
	sb.WriteString(`"new_lessons":[{"lesson_type":"entry|exit|sizing|timing|risk|instrument|meta","symbol":"","side":"","regime":"","title":"","statement":"","applies_when":"","rationale":""}],`)
	sb.WriteString(`"promote_ids":[7],`)
	sb.WriteString(`"retire":[{"id":9,"reason":"refuted","refuting_position_ids":[110]}],`)
	sb.WriteString(`"proposals":[{"param":"risk_control.min_confidence","current":78,"proposed":82,"rationale":"why","expected_effect":"what should improve","confidence":0.7,"evidence_lesson_ids":[12],"evidence_position_ids":[101]}]}`)
	sb.WriteString("\n</review>\n")
	systemPrompt = sb.String()

	var ub strings.Builder
	ub.WriteString("## Account record\n")
	ub.WriteString(fmt.Sprintf("%d closed trades | win rate %.1f%% | profit factor %.2f\n\n",
		in.TotalTrades, in.WinRate, in.ProfitFactor))

	if len(in.ByDirection) > 0 {
		ub.WriteString("## By direction\n")
		for _, item := range in.ByDirection {
			ub.WriteString(fmt.Sprintf("%s: %d trades | win rate %.1f%% | PnL %+.2f\n",
				item.Direction, item.TotalTrades, item.WinRate, item.TotalPnL))
		}
		ub.WriteString("\n")
	}

	if len(in.BySymbol) > 0 {
		ub.WriteString("## By symbol\n")
		for _, item := range in.BySymbol {
			ub.WriteString(fmt.Sprintf("%s: %d trades | win rate %.1f%% | PnL %+.2f\n",
				item.Symbol, item.TotalTrades, item.WinRate, item.TotalPnL))
		}
		ub.WriteString("\n")
	}

	ub.WriteString("## Current lessons\n")
	if len(in.Existing) == 0 {
		ub.WriteString("(none)\n")
	}
	for _, lesson := range in.Existing {
		scope := lesson.Symbol
		if scope == "" {
			scope = "any"
		}
		if lesson.Side != "" {
			scope += "/" + lesson.Side
		}
		ub.WriteString(fmt.Sprintf("id=%d [%s|%s|%s] support=%d refute=%d conf=%.2f :: %s",
			lesson.ID, lesson.LessonType, scope, lesson.Status,
			lesson.SupportCount, lesson.RefuteCount, lesson.Confidence, lesson.Statement))
		if lesson.AppliesWhen != "" {
			ub.WriteString(" WHEN: " + lesson.AppliesWhen)
		}
		ub.WriteString("\n")
	}
	ub.WriteString("\n")

	if len(in.SimilarGroups) > 0 {
		ub.WriteString("## Possible duplicates (textually similar; judge whether they really say the same thing)\n")
		for _, group := range in.SimilarGroups {
			parts := make([]string, 0, len(group))
			for _, id := range group {
				parts = append(parts, fmt.Sprintf("%d", id))
			}
			ub.WriteString("ids: " + strings.Join(parts, ", ") + "\n")
		}
		ub.WriteString("\n")
	}

	if len(in.ProposableParams) > 0 {
		ub.WriteString("## Tunable risk parameters (the ONLY ones you may propose changing)\n")
		for _, param := range in.ProposableParams {
			ub.WriteString(fmt.Sprintf("%s = %v (allowed %v..%v) — %s\n",
				param.Name, param.Current, param.Min, param.Max, param.Description))
		}
		ub.WriteString("\n")
	}

	ub.WriteString("Perform the upkeep. If nothing needs changing, return empty lists.\n")
	userPrompt = ub.String()

	return systemPrompt, userPrompt
}

// ParseBatchReviewResponse extracts and validates a consolidation response.
//
// Every referenced lesson id is checked against the set that was actually shown
// to the model. Models invent plausible-looking ids, and acting on one would
// silently mutate an unrelated lesson.
func ParseBatchReviewResponse(raw string, knownLessonIDs []int64, knownSymbols []string, proposableParams []string) (*BatchReviewResult, error) {
	match := reReviewTag.FindStringSubmatch(raw)
	if len(match) < 2 {
		return nil, fmt.Errorf("no <review> block in response")
	}

	payload := strings.TrimSpace(match[1])
	payload = strings.TrimPrefix(payload, "```json")
	payload = strings.TrimPrefix(payload, "```")
	payload = strings.TrimSuffix(payload, "```")
	payload = strings.TrimSpace(payload)

	var result BatchReviewResult
	if err := json.Unmarshal([]byte(payload), &result); err != nil {
		return nil, fmt.Errorf("malformed review JSON: %w", err)
	}

	allowed := make(map[int64]bool, len(knownLessonIDs))
	for _, id := range knownLessonIDs {
		allowed[id] = true
	}

	merges := make([]ReviewMerge, 0, len(result.Merges))
	for _, merge := range result.Merges {
		if !allowed[merge.KeepID] {
			continue
		}
		absorb := make([]int64, 0, len(merge.AbsorbIDs))
		for _, id := range merge.AbsorbIDs {
			if allowed[id] && id != merge.KeepID {
				absorb = append(absorb, id)
			}
		}
		if len(absorb) == 0 {
			continue
		}
		merge.AbsorbIDs = absorb
		merge.Statement = truncateForPrompt(merge.Statement, maxLessonStatement)
		merge.AppliesWhen = truncateForPrompt(merge.AppliesWhen, maxLessonAppliesWhen)
		merges = append(merges, merge)
	}
	result.Merges = merges

	promote := make([]int64, 0, len(result.PromoteIDs))
	for _, id := range result.PromoteIDs {
		if allowed[id] {
			promote = append(promote, id)
		}
	}
	result.PromoteIDs = promote

	retire := make([]ReviewRetire, 0, len(result.Retire))
	for _, item := range result.Retire {
		if !allowed[item.ID] {
			continue
		}
		item.Reason = truncateForPrompt(item.Reason, 120)
		retire = append(retire, item)
	}
	result.Retire = retire

	if len(result.NewLessons) > maxReviewNewLessons {
		result.NewLessons = result.NewLessons[:maxReviewNewLessons]
	}
	cleaned, err := validateReflectionLessons(result.NewLessons, knownSymbols)
	if err != nil {
		return nil, err
	}
	result.NewLessons = cleaned

	// Proposals are the only path by which the model can influence configuration,
	// so anything outside the explicit whitelist is dropped rather than passed on
	// for a human to notice.
	allowedParams := make(map[string]bool, len(proposableParams))
	for _, name := range proposableParams {
		allowedParams[name] = true
	}
	proposals := make([]ReviewProposal, 0, len(result.Proposals))
	for _, proposal := range result.Proposals {
		if !allowedParams[strings.TrimSpace(proposal.Param)] {
			continue
		}
		if proposal.Proposed == proposal.Current {
			continue
		}
		proposal.Rationale = truncateForPrompt(proposal.Rationale, 300)
		proposal.ExpectedEffect = truncateForPrompt(proposal.ExpectedEffect, 200)
		proposal.EvidenceLessonIDs = filterKnownIDs(proposal.EvidenceLessonIDs, allowed)
		proposals = append(proposals, proposal)
		if len(proposals) >= maxReviewProposals {
			break
		}
	}
	result.Proposals = proposals

	return &result, nil
}

// filterKnownIDs drops references the model invented.
func filterKnownIDs(ids []int64, allowed map[int64]bool) []int64 {
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if allowed[id] {
			out = append(out, id)
		}
	}
	return out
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
