package store

import (
	"fmt"
	"testing"
	"time"
	"unicode/utf8"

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

// ── Batch consolidation ─────────────────────────────────────────────────────

// promoteLesson forces a lesson active for tests that need it in circulation.
func promoteLesson(t *testing.T, s *LessonStore, traderID string, id int64) {
	t.Helper()
	if err := s.SetStatus(traderID, id, LessonActive); err != nil {
		t.Fatalf("promote: %v", err)
	}
}

// Merging must accumulate evidence, not discard it, and must leave a trail back
// from the absorbed rows.
func TestMergeAccumulatesEvidenceAndKeepsTrail(t *testing.T) {
	lessons := newLessonFixture(t)

	a, _ := lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "chase A", "Do not chase pumps."))
	_, _ = lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "chase A", "Do not chase pumps."))
	b, _ := lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "chase B", "Avoid buying extended moves."))

	if err := lessons.Merge("t1", a.ID, []int64{b.ID}, "Do not buy extended moves.", "1h move > 5%"); err != nil {
		t.Fatalf("merge: %v", err)
	}

	all, _ := lessons.List("t1", "", 10)
	var survivor, absorbed *TraderLesson
	for i := range all {
		switch all[i].ID {
		case a.ID:
			survivor = &all[i]
		case b.ID:
			absorbed = &all[i]
		}
	}
	if survivor == nil || absorbed == nil {
		t.Fatal("both rows should still exist after a merge")
	}
	if survivor.SupportCount != 3 {
		t.Fatalf("survivor support = %d, want 2+1=3", survivor.SupportCount)
	}
	if survivor.Statement != "Do not buy extended moves." {
		t.Fatalf("merged wording not applied: %q", survivor.Statement)
	}
	if absorbed.Status != LessonArchived {
		t.Fatalf("absorbed row status = %q, want archived", absorbed.Status)
	}
	if absorbed.MergedIntoID != a.ID {
		t.Fatalf("absorbed row must point at the survivor, got %d", absorbed.MergedIntoID)
	}
}

// Once refutations outweigh support the lesson must leave circulation.
func TestRefutationsRetireALesson(t *testing.T) {
	lessons := newLessonFixture(t)

	l, _ := lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "bad idea", "Always buy the dip."))
	_, _ = lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "bad idea", "Always buy the dip."))
	promoteLesson(t, lessons, "t1", l.ID)

	for i := 0; i < 2; i++ {
		if err := lessons.Refute("t1", l.ID, []int64{int64(100 + i)}); err != nil {
			t.Fatalf("refute: %v", err)
		}
	}

	if _, err := lessons.RecomputeAndEvict("t1"); err != nil {
		t.Fatalf("evict: %v", err)
	}

	all, _ := lessons.List("t1", "", 10)
	if len(all) != 1 {
		t.Fatalf("got %d lessons", len(all))
	}
	if all[0].Status != LessonArchived {
		t.Fatalf("a refuted lesson must be archived, got %q", all[0].Status)
	}
}

// Archived lessons are kept for audit and must not be re-litigated by later
// consolidation passes.
func TestConsolidationIgnoresArchivedLessons(t *testing.T) {
	lessons := newLessonFixture(t)

	l, _ := lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "old", "An old idea."))
	if err := lessons.SetStatus("t1", l.ID, LessonArchived); err != nil {
		t.Fatalf("archive: %v", err)
	}

	forReview, err := lessons.ListForConsolidation("t1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(forReview) != 0 {
		t.Fatalf("archived lessons must be excluded, got %d", len(forReview))
	}
}

// A lesson nobody has re-observed in a long time must fade out.
func TestStaleLessonsAreRetired(t *testing.T) {
	lessons := newLessonFixture(t)

	l, _ := lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "ancient", "Something from long ago."))
	_, _ = lessons.UpsertReinforce(newLesson("t1", "entry", "BTCUSDT", "ancient", "Something from long ago."))
	promoteLesson(t, lessons, "t1", l.ID)

	// Backdate well past the staleness threshold.
	oldMs := time.Now().Add(-60 * 24 * time.Hour).UnixMilli()
	if err := lessons.db.Model(&TraderLesson{}).Where("id = ?", l.ID).
		Update("last_seen_at", oldMs).Error; err != nil {
		t.Fatalf("backdate: %v", err)
	}

	report, err := lessons.RecomputeAndEvict("t1")
	if err != nil {
		t.Fatalf("evict: %v", err)
	}
	if report.Stale != 1 {
		t.Fatalf("stale count = %d, want 1 (report: %+v)", report.Stale, report)
	}
}

// The active set is capped so neither the table nor the consolidation prompt
// can grow without bound.
func TestActiveLessonsAreCapped(t *testing.T) {
	lessons := newLessonFixture(t)

	for i := 0; i < lessonMaxActive+8; i++ {
		l := newLesson("t1", "entry", "", fmt.Sprintf("idea %d", i), fmt.Sprintf("Rule number %d.", i))
		saved, err := lessons.UpsertReinforce(l)
		if err != nil {
			t.Fatalf("upsert: %v", err)
		}
		if _, err := lessons.UpsertReinforce(l); err != nil {
			t.Fatalf("reinforce: %v", err)
		}
		promoteLesson(t, lessons, "t1", saved.ID)
	}

	report, err := lessons.RecomputeAndEvict("t1")
	if err != nil {
		t.Fatalf("evict: %v", err)
	}
	if report.OverCap != 8 {
		t.Fatalf("over-cap evictions = %d, want 8 (report: %+v)", report.OverCap, report)
	}

	active, _ := lessons.List("t1", LessonActive, 200)
	if len(active) != lessonMaxActive {
		t.Fatalf("active lessons = %d, cap is %d", len(active), lessonMaxActive)
	}
}

// Candidate grouping must find near-duplicates but not merge unrelated ideas,
// otherwise the consolidation prompt either misses duplicates or grows to O(n²).
func TestGroupSimilarLessonsFindsNearDuplicates(t *testing.T) {
	input := []TraderLesson{
		{ID: 1, LessonType: "entry", Symbol: "BTCUSDT", Statement: "Do not chase extended moves without a pullback"},
		{ID: 2, LessonType: "entry", Symbol: "BTCUSDT", Statement: "Do not chase extended moves without pullback confirmation"},
		{ID: 3, LessonType: "entry", Symbol: "BTCUSDT", Statement: "Reduce size when funding is deeply negative"},
		{ID: 4, LessonType: "exit", Symbol: "BTCUSDT", Statement: "Do not chase extended moves without a pullback"},
	}

	groups := GroupSimilarLessons(input)
	if len(groups) != 1 {
		t.Fatalf("got %d groups, want 1 (groups: %+v)", len(groups), groups)
	}
	if len(groups[0]) != 2 {
		t.Fatalf("group size = %d, want the two near-identical entry lessons", len(groups[0]))
	}
	ids := map[int64]bool{groups[0][0].ID: true, groups[0][1].ID: true}
	if !ids[1] || !ids[2] {
		t.Fatalf("wrong pair grouped: %+v", groups[0])
	}
}

// Truncation must not split a rune. A Chinese strategy's chain of thought is
// fed straight into these prompts, and a mid-rune cut produces invalid UTF-8
// that PostgreSQL rejects on insert.
func TestTruncateUTF8DoesNotSplitRunes(t *testing.T) {
	// Each Chinese character is 3 bytes, so cutting at 10 lands mid-rune.
	input := "这是一段很长的中文推理内容需要被截断"

	got := truncateUTF8(input, 10)
	if !utf8.ValidString(got) {
		t.Fatalf("truncation produced invalid UTF-8: %q", got)
	}
	if len(got) > 10 {
		t.Fatalf("truncated to %d bytes, limit was 10", len(got))
	}

	// Short input must pass through untouched.
	if got := truncateUTF8("short", 100); got != "short" {
		t.Fatalf("short input was modified: %q", got)
	}
}

// FinishReflection must survive a long multibyte response rather than failing
// the update and leaving the row stuck at "pending".
func TestFinishReflectionAcceptsLongMultibyteResponse(t *testing.T) {
	lessons := newLessonFixture(t)

	reflection, err := lessons.BeginReflection(&TradeReflection{
		TraderID: "t1", PositionID: 1, ExitTime: 1000,
	})
	if err != nil || reflection == nil {
		t.Fatalf("begin: %v", err)
	}

	long := ""
	for len(long) < 12000 {
		long += "这是一段很长的中文回复内容。"
	}

	if err := lessons.FinishReflection(reflection.ID, ReflectionDone, "none", long, nil); err != nil {
		t.Fatalf("finish with long multibyte response: %v", err)
	}

	rows, _ := lessons.ListReflections("t1", 10)
	if len(rows) != 1 {
		t.Fatalf("got %d reflections", len(rows))
	}
	if rows[0].Status != ReflectionDone {
		t.Fatalf("status = %q, want done", rows[0].Status)
	}
	if !utf8.ValidString(rows[0].RawResponse) {
		t.Fatal("stored raw_response is not valid UTF-8")
	}
}
