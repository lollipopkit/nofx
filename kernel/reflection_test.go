package kernel

import (
	"strings"
	"testing"
)

func wrapLessons(body string) string {
	return "some preamble\n<lessons>\n" + body + "\n</lessons>\ntrailing"
}

func TestParseLessonsResponseAcceptsValidPayload(t *testing.T) {
	raw := wrapLessons(`{"verdict":"loss_avoidable","lessons":[
		{"lesson_type":"entry","symbol":"BTCUSDT","side":"long","regime":"range",
		 "title":"Do not chase extended moves",
		 "statement":"Do not open long after a >5% 1h move without a pullback.",
		 "applies_when":"price_change_1h > 5% and RSI7 > 70","rationale":"mean reversion"}]}`)

	result, err := ParseLessonsResponse(raw, []string{"BTCUSDT"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if result.Verdict != "loss_avoidable" {
		t.Fatalf("verdict = %q", result.Verdict)
	}
	if len(result.Lessons) != 1 {
		t.Fatalf("got %d lessons, want 1", len(result.Lessons))
	}
	if result.Lessons[0].Symbol != "BTCUSDT" || result.Lessons[0].Side != "long" {
		t.Fatalf("unexpected lesson facets: %+v", result.Lessons[0])
	}
}

// "This trade taught nothing" must be expressible, otherwise every trade
// produces a lesson and the store fills with noise.
func TestParseLessonsResponseAcceptsEmptyLessons(t *testing.T) {
	result, err := ParseLessonsResponse(wrapLessons(`{"verdict":"loss_variance","lessons":[]}`), nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(result.Lessons) != 0 {
		t.Fatalf("expected no lessons, got %d", len(result.Lessons))
	}
}

// A hallucinated ticker must not be able to enter the lesson store.
func TestParseLessonsResponseRejectsUnknownSymbol(t *testing.T) {
	raw := wrapLessons(`{"verdict":"none","lessons":[
		{"lesson_type":"entry","symbol":"FAKECOIN","statement":"buy it"}]}`)

	if _, err := ParseLessonsResponse(raw, []string{"BTCUSDT"}); err == nil {
		t.Fatal("expected unknown symbol to be rejected")
	}
}

func TestParseLessonsResponseRejectsInvalidLessonType(t *testing.T) {
	raw := wrapLessons(`{"verdict":"none","lessons":[
		{"lesson_type":"vibes","statement":"trust the vibes"}]}`)

	if _, err := ParseLessonsResponse(raw, nil); err == nil {
		t.Fatal("expected invalid lesson_type to be rejected")
	}
}

func TestParseLessonsResponseRejectsInvalidVerdict(t *testing.T) {
	if _, err := ParseLessonsResponse(wrapLessons(`{"verdict":"amazing","lessons":[]}`), nil); err == nil {
		t.Fatal("expected invalid verdict to be rejected")
	}
}

// Validation is all-or-nothing: one bad lesson discards the batch rather than
// letting half-valid data accumulate in something that steers future trading.
func TestParseLessonsResponseIsAllOrNothing(t *testing.T) {
	raw := wrapLessons(`{"verdict":"none","lessons":[
		{"lesson_type":"entry","statement":"a good one"},
		{"lesson_type":"nonsense","statement":"a bad one"}]}`)

	if _, err := ParseLessonsResponse(raw, nil); err == nil {
		t.Fatal("expected the whole response to be rejected")
	}
}

func TestParseLessonsResponseRequiresLessonsTag(t *testing.T) {
	if _, err := ParseLessonsResponse(`{"verdict":"none","lessons":[]}`, nil); err == nil {
		t.Fatal("expected a response without the <lessons> tag to be rejected")
	}
}

// The reflection tag must stay distinct from the trading tags: a reflection
// response must never be parseable as a trading decision.
func TestReflectionTagIsDistinctFromDecisionTags(t *testing.T) {
	raw := wrapLessons(`{"verdict":"none","lessons":[]}`)

	if decisions, err := extractDecisions(raw); err == nil && len(decisions) > 0 {
		for _, d := range decisions {
			if d.Action != "wait" {
				t.Fatalf("reflection output parsed as a live trading action: %+v", d)
			}
		}
	}
}

func TestParseLessonsResponseTruncatesOverlongFields(t *testing.T) {
	long := strings.Repeat("x", 900)
	raw := wrapLessons(`{"verdict":"none","lessons":[
		{"lesson_type":"risk","statement":"` + long + `"}]}`)

	result, err := ParseLessonsResponse(raw, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(result.Lessons[0].Statement) > maxLessonStatement+3 {
		t.Fatalf("statement not truncated: %d chars", len(result.Lessons[0].Statement))
	}
}

func TestBuildTradeReflectionPromptLabelsReturnBasis(t *testing.T) {
	_, userPrompt := BuildTradeReflectionPrompt(TradeReflectionInput{
		Symbol:       "BTCUSDT",
		Side:         "LONG",
		EntryPrice:   100,
		ExitPrice:    110,
		Leverage:     10,
		RealizedPnL:  50,
		PnLPctMargin: 100,
		CoTTrace:     "thought about it",
	})

	// Two different percentage conventions exist in this codebase; the prompt
	// must say which one this is.
	if !strings.Contains(userPrompt, "return on margin") {
		t.Fatalf("prompt must state the return basis:\n%s", userPrompt)
	}
	if !strings.Contains(userPrompt, "thought about it") {
		t.Fatal("prompt must include the original reasoning")
	}
}

// ── Batch consolidation ─────────────────────────────────────────────────────

func wrapReview(body string) string {
	return "preamble\n<review>\n" + body + "\n</review>\ntrailing"
}

// Models invent plausible-looking ids. Acting on one would silently mutate an
// unrelated lesson, so every reference is checked against what was actually
// shown.
func TestParseBatchReviewDropsHallucinatedIDs(t *testing.T) {
	raw := wrapReview(`{"merges":[{"keep_id":999,"absorb_ids":[1]}],
		"promote_ids":[1,424242],
		"retire":[{"id":7777,"reason":"refuted"}],
		"new_lessons":[]}`)

	result, err := ParseBatchReviewResponse(raw, []int64{1, 2, 3}, nil, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(result.Merges) != 0 {
		t.Fatalf("merge onto an unknown survivor must be dropped, got %+v", result.Merges)
	}
	if len(result.PromoteIDs) != 1 || result.PromoteIDs[0] != 1 {
		t.Fatalf("promote ids = %v, want only the known id 1", result.PromoteIDs)
	}
	if len(result.Retire) != 0 {
		t.Fatalf("retiring an unknown lesson must be dropped, got %+v", result.Retire)
	}
}

func TestParseBatchReviewKeepsValidMerge(t *testing.T) {
	raw := wrapReview(`{"merges":[{"keep_id":1,"absorb_ids":[2,3,999],"statement":"merged"}],
		"promote_ids":[],"retire":[],"new_lessons":[]}`)

	result, err := ParseBatchReviewResponse(raw, []int64{1, 2, 3}, nil, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(result.Merges) != 1 {
		t.Fatalf("got %d merges, want 1", len(result.Merges))
	}
	if len(result.Merges[0].AbsorbIDs) != 2 {
		t.Fatalf("absorb ids = %v, want the two known ones", result.Merges[0].AbsorbIDs)
	}
}

// A lesson cannot absorb itself; that would zero out its own evidence.
func TestParseBatchReviewRejectsSelfMerge(t *testing.T) {
	raw := wrapReview(`{"merges":[{"keep_id":1,"absorb_ids":[1]}],"promote_ids":[],"retire":[],"new_lessons":[]}`)

	result, err := ParseBatchReviewResponse(raw, []int64{1}, nil, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(result.Merges) != 0 {
		t.Fatalf("self-merge must be dropped, got %+v", result.Merges)
	}
}

// New lessons from the batch pass go through the same whitelist as per-trade
// ones — the consolidation path is not a way around validation.
func TestParseBatchReviewValidatesNewLessons(t *testing.T) {
	raw := wrapReview(`{"merges":[],"promote_ids":[],"retire":[],
		"new_lessons":[{"lesson_type":"nonsense","statement":"whatever"}]}`)

	if _, err := ParseBatchReviewResponse(raw, nil, nil, nil); err == nil {
		t.Fatal("invalid lesson_type from the batch pass must be rejected")
	}
}

func TestParseBatchReviewCapsNewLessons(t *testing.T) {
	raw := wrapReview(`{"merges":[],"promote_ids":[],"retire":[],
		"new_lessons":[
		 {"lesson_type":"entry","statement":"one"},
		 {"lesson_type":"exit","statement":"two"},
		 {"lesson_type":"risk","statement":"three"},
		 {"lesson_type":"timing","statement":"four"},
		 {"lesson_type":"meta","statement":"five"}]}`)

	result, err := ParseBatchReviewResponse(raw, nil, nil, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(result.NewLessons) > maxReviewNewLessons {
		t.Fatalf("got %d new lessons, cap is %d", len(result.NewLessons), maxReviewNewLessons)
	}
}

func TestParseBatchReviewRequiresReviewTag(t *testing.T) {
	if _, err := ParseBatchReviewResponse(`{"merges":[]}`, nil, nil, nil); err == nil {
		t.Fatal("a response without the <review> tag must be rejected")
	}
}

// Proposals are the only way the model can influence configuration, so a
// parameter outside the whitelist must be dropped at the parser rather than
// left for a human to notice.
func TestParseBatchReviewDropsNonWhitelistedProposals(t *testing.T) {
	raw := wrapReview(`{"merges":[],"promote_ids":[],"retire":[],"new_lessons":[],
		"proposals":[
		 {"param":"custom_prompt","current":0,"proposed":1,"rationale":"x"},
		 {"param":"risk_control.min_confidence","current":78,"proposed":82,"rationale":"y"}]}`)

	result, err := ParseBatchReviewResponse(raw, nil, nil, []string{"risk_control.min_confidence"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(result.Proposals) != 1 {
		t.Fatalf("got %d proposals, want only the whitelisted one", len(result.Proposals))
	}
	if result.Proposals[0].Param != "risk_control.min_confidence" {
		t.Fatalf("wrong proposal survived: %+v", result.Proposals[0])
	}
}

// With proposals disabled the model must not be able to queue any.
func TestParseBatchReviewDropsAllProposalsWhenDisabled(t *testing.T) {
	raw := wrapReview(`{"merges":[],"promote_ids":[],"retire":[],"new_lessons":[],
		"proposals":[{"param":"risk_control.min_confidence","current":78,"proposed":82}]}`)

	result, err := ParseBatchReviewResponse(raw, nil, nil, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(result.Proposals) != 0 {
		t.Fatalf("proposals must be dropped when none are allowed, got %d", len(result.Proposals))
	}
}

func TestParseBatchReviewCapsProposals(t *testing.T) {
	raw := wrapReview(`{"merges":[],"promote_ids":[],"retire":[],"new_lessons":[],
		"proposals":[
		 {"param":"a","current":1,"proposed":2},
		 {"param":"b","current":1,"proposed":2},
		 {"param":"c","current":1,"proposed":2},
		 {"param":"d","current":1,"proposed":2}]}`)

	result, err := ParseBatchReviewResponse(raw, nil, nil, []string{"a", "b", "c", "d"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(result.Proposals) > maxReviewProposals {
		t.Fatalf("got %d proposals, cap is %d", len(result.Proposals), maxReviewProposals)
	}
}

// A no-op proposal is noise in the review queue.
func TestParseBatchReviewDropsNoOpProposals(t *testing.T) {
	raw := wrapReview(`{"merges":[],"promote_ids":[],"retire":[],"new_lessons":[],
		"proposals":[{"param":"a","current":5,"proposed":5}]}`)

	result, err := ParseBatchReviewResponse(raw, nil, nil, []string{"a"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(result.Proposals) != 0 {
		t.Fatalf("a proposal that changes nothing must be dropped, got %d", len(result.Proposals))
	}
}
