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
