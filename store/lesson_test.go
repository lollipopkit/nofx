package store

import (
	"fmt"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newLessonFixture(t *testing.T) *LessonStore {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	lessons := NewLessonStore(db)
	if err := lessons.initTables(); err != nil {
		t.Fatalf("init lesson tables: %v", err)
	}
	return lessons
}

func newLesson(traderID, lessonType, symbol, title, statement string) *TraderLesson {
	return &TraderLesson{
		TraderID:   traderID,
		LessonType: lessonType,
		Symbol:     symbol,
		Title:      title,
		Statement:  statement,
	}
}

// A brand-new lesson must not reach the prompt: one unlucky trade should not be
// able to change how the model trades.
func TestNewLessonStartsInShadowAndIsNotSelected(t *testing.T) {
	lessons := newLessonFixture(t)

	saved, err := lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "no chasing", "Do not chase."))
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if saved.Status != LessonShadow {
		t.Fatalf("status = %q, want %q", saved.Status, LessonShadow)
	}

	selected, err := lessons.SelectForPrompt("t1", LessonQuery{CandidateSymbols: []string{"BTCUSDT"}})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(selected) != 0 {
		t.Fatalf("shadow lessons must never be injected, got %d", len(selected))
	}
}

// Observing the same lesson again reinforces it and promotes it out of shadow.
func TestRepeatedObservationPromotesLesson(t *testing.T) {
	lessons := newLessonFixture(t)

	first, _ := lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "no chasing", "Do not chase."))
	second, err := lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "no chasing", "Do not chase."))
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}

	if second.ID != first.ID {
		t.Fatalf("duplicate created a new row (%d vs %d)", second.ID, first.ID)
	}
	if second.SupportCount != 2 {
		t.Fatalf("support count = %d, want 2", second.SupportCount)
	}
	if second.Status != LessonActive {
		t.Fatalf("status = %q, want promotion to %q", second.Status, LessonActive)
	}

	selected, err := lessons.SelectForPrompt("t1", LessonQuery{CandidateSymbols: []string{"BTCUSDT"}})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(selected) != 1 {
		t.Fatalf("promoted lesson should be selectable, got %d", len(selected))
	}
}

// Confidence must stay low while the sample is small — at n=1 a crypto outcome
// is mostly variance.
func TestLessonConfidenceIsConservativeAtSmallN(t *testing.T) {
	now := time.Now().UnixMilli()

	one := LessonConfidence(1, 0, now, now)
	three := LessonConfidence(3, 0, now, now)
	ten := LessonConfidence(10, 0, now, now)

	if one >= 0.4 {
		t.Fatalf("confidence at n=1 is %v, expected it to stay low", one)
	}
	if !(one < three && three < ten) {
		t.Fatalf("confidence must grow with evidence: %v, %v, %v", one, three, ten)
	}

	refuted := LessonConfidence(3, 3, now, now)
	if refuted >= three {
		t.Fatalf("refutations must lower confidence: %v vs %v", refuted, three)
	}
}

// A lesson that stops recurring must fade rather than persist forever.
func TestLessonConfidenceDecaysOverTime(t *testing.T) {
	now := time.Now().UnixMilli()
	dayMs := int64(24 * time.Hour / time.Millisecond)

	fresh := LessonConfidence(5, 0, now, now)
	old := LessonConfidence(5, 0, now-28*dayMs, now)

	if old >= fresh {
		t.Fatalf("stale lesson should score lower: %v vs %v", old, fresh)
	}
	// Two half-lives (28 days) should land near a quarter of the fresh score.
	if old > fresh*0.35 {
		t.Fatalf("decay too weak after 28 days: %v vs %v", old, fresh)
	}
}

// Without a per-type cap one noisy symbol fills the whole budget with variations
// on a single idea.
func TestSelectForPromptEnforcesTypeDiversity(t *testing.T) {
	lessons := newLessonFixture(t)

	for i := 0; i < 5; i++ {
		l := newLesson("t1", "entry", "BTCUSDT", fmt.Sprintf("entry lesson %d", i), fmt.Sprintf("Entry rule %d.", i))
		if _, err := lessons.UpsertReinforce(l); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		// Reinforce so it leaves shadow.
		if _, err := lessons.UpsertReinforce(l); err != nil {
			t.Fatalf("reinforce: %v", err)
		}
	}

	selected, err := lessons.SelectForPrompt("t1", LessonQuery{CandidateSymbols: []string{"BTCUSDT"}, MaxLessons: 8})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(selected) > lessonMaxActivePerType {
		t.Fatalf("selected %d lessons of one type, cap is %d", len(selected), lessonMaxActivePerType)
	}
}

// The char budget must be respected so recalled memory cannot crowd out the
// market data it is meant to qualify.
func TestSelectForPromptRespectsCharBudget(t *testing.T) {
	lessons := newLessonFixture(t)

	types := []string{"entry", "exit", "risk", "timing"}
	for _, lessonType := range types {
		l := newLesson("t1", lessonType, "", "generic "+lessonType, "A fairly long statement that consumes budget for "+lessonType)
		if _, err := lessons.UpsertReinforce(l); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		if _, err := lessons.UpsertReinforce(l); err != nil {
			t.Fatalf("reinforce: %v", err)
		}
	}

	selected, err := lessons.SelectForPrompt("t1", LessonQuery{MaxLessons: 8, MaxChars: 120})
	if err != nil {
		t.Fatalf("select: %v", err)
	}

	total := 0
	for _, lesson := range selected {
		total += len(lesson.Statement) + len(lesson.AppliesWhen) + 40
	}
	if total > 120 {
		t.Fatalf("selection used %d chars, budget was 120", total)
	}
}

// Reflection is claimed by writing a row first; the unique index is what makes
// restarts and crash loops safe.
func TestBeginReflectionIsIdempotentPerPosition(t *testing.T) {
	lessons := newLessonFixture(t)

	first, err := lessons.BeginReflection(&TradeReflection{TraderID: "t1", PositionID: 42, ExitTime: 1000})
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if first == nil {
		t.Fatal("first claim should succeed")
	}

	second, err := lessons.BeginReflection(&TradeReflection{TraderID: "t1", PositionID: 42, ExitTime: 1000})
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if second != nil {
		t.Fatal("second claim on the same position must be refused")
	}
}

func TestReflectionWatermarkTracksLatestExit(t *testing.T) {
	lessons := newLessonFixture(t)

	if wm, err := lessons.ReflectionWatermark("t1"); err != nil || wm != 0 {
		t.Fatalf("empty watermark = %v (err %v), want 0", wm, err)
	}

	for _, exit := range []int64{500, 1500, 900} {
		if _, err := lessons.BeginReflection(&TradeReflection{
			TraderID: "t1", PositionID: exit, ExitTime: exit,
		}); err != nil {
			t.Fatalf("claim: %v", err)
		}
	}

	wm, err := lessons.ReflectionWatermark("t1")
	if err != nil {
		t.Fatalf("watermark: %v", err)
	}
	if wm != 1500 {
		t.Fatalf("watermark = %d, want 1500", wm)
	}
}

// Lessons are per-trader; one trader's memory must not leak into another's.
func TestLessonsAreScopedPerTrader(t *testing.T) {
	lessons := newLessonFixture(t)

	l := newLesson("t1", "entry", "BTCUSDT", "shared title", "Do not chase.")
	if _, err := lessons.UpsertReinforce(l); err != nil {
		t.Fatalf("upsert t1: %v", err)
	}
	if _, err := lessons.UpsertReinforce(l); err != nil {
		t.Fatalf("reinforce t1: %v", err)
	}

	other := newLesson("t2", "entry", "BTCUSDT", "shared title", "Do not chase.")
	saved, err := lessons.UpsertReinforce(other)
	if err != nil {
		t.Fatalf("upsert t2: %v", err)
	}
	if saved.SupportCount != 1 {
		t.Fatalf("t2 lesson inherited t1's support count: %d", saved.SupportCount)
	}

	selected, err := lessons.SelectForPrompt("t2", LessonQuery{CandidateSymbols: []string{"BTCUSDT"}})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(selected) != 0 {
		t.Fatalf("t2 should have no active lessons yet, got %d", len(selected))
	}
}
