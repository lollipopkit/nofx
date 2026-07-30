package store

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
)

// Lesson lifecycle states.
const (
	// LessonShadow is where every machine-generated lesson starts. Shadow
	// lessons are never injected: one unlucky trade must not be able to change
	// how the model trades until the pattern has shown up more than once.
	LessonShadow   = "shadow"
	LessonActive   = "active"
	LessonArchived = "archived"
)

// Lesson provenance.
const (
	LessonSourcePerTrade = "per_trade"
	LessonSourceBatch    = "batch"
	LessonSourceManual   = "manual"
)

// Lesson categories. Kept as a closed set so the retrieval side can bucket by
// type without having to cope with whatever the model invents.
var validLessonTypes = map[string]bool{
	"entry":      true,
	"exit":       true,
	"sizing":     true,
	"timing":     true,
	"risk":       true,
	"instrument": true,
	"meta":       true,
}

// IsValidLessonType reports whether a lesson type is in the allowed set.
func IsValidLessonType(t string) bool { return validLessonTypes[strings.ToLower(strings.TrimSpace(t))] }

// Reflection statuses.
const (
	ReflectionPending     = "pending"
	ReflectionDone        = "done"
	ReflectionParseFailed = "parse_failed"
	ReflectionLLMFailed   = "llm_failed"
	ReflectionRateLimited = "skipped_rate_limited"
	ReflectionSkipped     = "skipped"
)

// Retrieval and decay tuning.
const (
	lessonHalfLifeDays     = 14.0
	lessonMaxEvidenceIDs   = 20
	lessonMaxActivePerType = 2
	lessonMaxGeneric       = 3
	lessonPromoteAtSupport = 2
	// lessonMaxActive caps what stays in circulation per trader. It bounds both
	// the table and the size of the consolidation prompt.
	lessonMaxActive = 40
)

// TraderLesson is a conclusion distilled from this account's own closed trades.
//
// The fields split into three groups on purpose:
//
//   - retrieval facets (LessonType/Symbol/Side/Timeframe/Regime) are structured
//     so selection can be done cheaply in SQL and Go, bounding prompt size;
//   - the semantic half (Statement/AppliesWhen) is natural language, left for
//     the model to match against live data. Inventing a rule DSL here would be
//     both more work and less expressive than one sentence of English;
//   - lifecycle counters drive promotion, decay and eviction, all computed in
//     Go. The model is never asked how confident to be in its own lesson.
type TraderLesson struct {
	ID         int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	TraderID   string `gorm:"column:trader_id;not null;index:idx_lessons_pick,priority:1" json:"trader_id"`
	UserID     string `gorm:"column:user_id;not null;default:''" json:"user_id"`
	StrategyID string `gorm:"column:strategy_id;not null;default:''" json:"strategy_id"`
	// Scope is always "trader" today. The column exists so lessons can later be
	// shared at strategy level without a migration.
	Scope string `gorm:"column:scope;not null;default:'trader'" json:"scope"`

	LessonType string `gorm:"column:lesson_type;not null;default:''" json:"lesson_type"`
	Symbol     string `gorm:"column:symbol;not null;default:'';index:idx_lessons_symbol" json:"symbol"` // "" = applies to any symbol
	Side       string `gorm:"column:side;not null;default:''" json:"side"`
	Timeframe  string `gorm:"column:timeframe;not null;default:''" json:"timeframe"`
	Regime     string `gorm:"column:regime;not null;default:''" json:"regime"`

	Title       string `gorm:"column:title;not null;default:''" json:"title"`
	Statement   string `gorm:"column:statement;not null" json:"statement"`
	AppliesWhen string `gorm:"column:applies_when;not null;default:''" json:"applies_when"`
	Rationale   string `gorm:"column:rationale;not null;default:''" json:"rationale"`

	Confidence   float64 `gorm:"column:confidence;default:0" json:"confidence"`
	SupportCount int     `gorm:"column:support_count;default:0" json:"support_count"`
	RefuteCount  int     `gorm:"column:refute_count;default:0" json:"refute_count"`
	EvidencePnL  float64 `gorm:"column:evidence_pnl;default:0" json:"evidence_pnl"`
	Priority     float64 `gorm:"column:priority;default:0;index:idx_lessons_pick,priority:3" json:"priority"`
	Status       string  `gorm:"column:status;not null;default:'shadow';index:idx_lessons_pick,priority:2" json:"status"`
	Source       string  `gorm:"column:source;not null;default:'per_trade'" json:"source"`
	MergedIntoID int64   `gorm:"column:merged_into_id;default:0" json:"merged_into_id"`

	EvidencePositionIDs string `gorm:"column:evidence_position_ids;not null;default:'[]'" json:"evidence_position_ids"`
	EvidenceDecisionIDs string `gorm:"column:evidence_decision_ids;not null;default:'[]'" json:"evidence_decision_ids"`
	DedupeKey           string `gorm:"column:dedupe_key;not null;default:'';uniqueIndex:idx_lessons_dedupe,priority:2" json:"dedupe_key"`
	DedupeTraderID      string `gorm:"column:dedupe_trader_id;not null;default:'';uniqueIndex:idx_lessons_dedupe,priority:1" json:"-"`

	FirstSeenAt    int64 `gorm:"column:first_seen_at;default:0" json:"first_seen_at"`
	LastSeenAt     int64 `gorm:"column:last_seen_at;default:0" json:"last_seen_at"`
	LastInjectedAt int64 `gorm:"column:last_injected_at;default:0" json:"last_injected_at"`
	InjectCount    int   `gorm:"column:inject_count;default:0" json:"inject_count"`

	CreatedAt int64 `gorm:"column:created_at" json:"created_at"`
	UpdatedAt int64 `gorm:"column:updated_at" json:"updated_at"`
}

// TableName returns the table name
func (TraderLesson) TableName() string { return "trader_lessons" }

// TradeReflection is the per-trade ledger of reflection attempts.
//
// A row is written BEFORE the LLM is called so that a crash loop cannot bill the
// same trade repeatedly and cannot stall the watermark.
type TradeReflection struct {
	ID         int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	TraderID   string `gorm:"column:trader_id;not null;uniqueIndex:idx_reflections_position,priority:1" json:"trader_id"`
	PositionID int64  `gorm:"column:position_id;not null;uniqueIndex:idx_reflections_position,priority:2" json:"position_id"`
	DecisionID int64  `gorm:"column:decision_id;not null;default:0" json:"decision_id"`
	ExitTime   int64  `gorm:"column:exit_time;not null;default:0;index:idx_reflections_exit" json:"exit_time"`

	Symbol string  `gorm:"column:symbol;not null;default:''" json:"symbol"`
	Side   string  `gorm:"column:side;not null;default:''" json:"side"`
	PnL    float64 `gorm:"column:pnl;default:0" json:"pnl"`
	PnLPct float64 `gorm:"column:pnl_pct;default:0" json:"pnl_pct"`

	Verdict     string `gorm:"column:verdict;not null;default:''" json:"verdict"`
	RawResponse string `gorm:"column:raw_response;not null;default:''" json:"raw_response"`
	LessonIDs   string `gorm:"column:lesson_ids;not null;default:'[]'" json:"lesson_ids"`
	Status      string `gorm:"column:status;not null;default:'pending'" json:"status"`

	CreatedAt int64 `gorm:"column:created_at" json:"created_at"`
	UpdatedAt int64 `gorm:"column:updated_at" json:"updated_at"`
}

// TableName returns the table name
func (TradeReflection) TableName() string { return "trade_reflections" }

// LessonStore stores distilled lessons and the reflection ledger.
type LessonStore struct {
	db *gorm.DB

	availableOnce sync.Once
	available     bool
}

// NewLessonStore creates a new LessonStore
func NewLessonStore(db *gorm.DB) *LessonStore {
	return &LessonStore{db: db}
}

func (s *LessonStore) initTables() error {
	if s.db.Dialector.Name() == "postgres" {
		// Both tables must exist before skipping. Checking only one would make a
		// partially-completed first migration permanent: isAvailable() requires
		// both, so learning would stay silently disabled with no error surfaced.
		var tableCount int64
		s.db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_name IN ('trader_lessons', 'trade_reflections')`).
			Scan(&tableCount)
		if tableCount >= 2 {
			return nil
		}
	}
	return s.db.AutoMigrate(&TraderLesson{}, &TradeReflection{})
}

func (s *LessonStore) isAvailable() bool {
	s.availableOnce.Do(func() {
		s.available = s.db.Migrator().HasTable(&TraderLesson{}) && s.db.Migrator().HasTable(&TradeReflection{})
	})
	return s.available
}

// Available reports whether the learning tables exist.
func (s *LessonStore) Available() bool { return s.isAvailable() }

// ── Confidence and priority ─────────────────────────────────────────────────

// LessonConfidence scores a lesson from its evidence.
//
// Three factors, all deliberately conservative:
//   - Laplace smoothing so a single supporting trade does not read as certainty;
//   - a maturity ramp that holds anything with fewer than three observations
//     well below 1, because at small n crypto outcomes are mostly variance;
//   - exponential time decay so a lesson that stops recurring fades out.
//
// This is computed in Go rather than asked of the model, which would otherwise
// be grading its own homework.
func LessonConfidence(support, refute int, lastSeenAt, nowMs int64) float64 {
	laplace := float64(support+1) / float64(support+refute+2)

	maturity := float64(support) / 3.0
	if maturity > 1 {
		maturity = 1
	}

	decay := 1.0
	if lastSeenAt > 0 && nowMs > lastSeenAt {
		ageDays := float64(nowMs-lastSeenAt) / float64(24*time.Hour/time.Millisecond)
		decay = math.Exp(-math.Ln2 * ageDays / lessonHalfLifeDays)
	}

	return laplace * maturity * decay
}

// ── Writing ─────────────────────────────────────────────────────────────────

// UpsertReinforce inserts a lesson or, when one with the same dedupe key already
// exists, reinforces it: support count up, evidence appended, confidence
// recomputed. This is the cheap exact-duplicate layer; semantic merging is a
// separate, later pass.
func (s *LessonStore) UpsertReinforce(lesson *TraderLesson) (*TraderLesson, error) {
	if lesson == nil {
		return nil, fmt.Errorf("lesson is nil")
	}
	if !s.isAvailable() {
		return nil, nil
	}
	if strings.TrimSpace(lesson.Statement) == "" {
		return nil, fmt.Errorf("lesson statement is empty")
	}

	nowMs := time.Now().UTC().UnixMilli()
	lesson.DedupeTraderID = lesson.TraderID
	if lesson.DedupeKey == "" {
		lesson.DedupeKey = BuildLessonDedupeKey(lesson.LessonType, lesson.Symbol, lesson.Side, lesson.Regime, lesson.Title)
	}

	var existing TraderLesson
	err := s.db.Where("dedupe_trader_id = ? AND dedupe_key = ?", lesson.TraderID, lesson.DedupeKey).First(&existing).Error
	if err == gorm.ErrRecordNotFound {
		lesson.Status = LessonShadow
		lesson.SupportCount = 1
		lesson.FirstSeenAt = nowMs
		lesson.LastSeenAt = nowMs
		lesson.CreatedAt = nowMs
		lesson.UpdatedAt = nowMs
		lesson.Confidence = LessonConfidence(1, 0, nowMs, nowMs)
		lesson.Priority = lesson.Confidence
		if err := s.db.Omit("ID").Create(lesson).Error; err != nil {
			return nil, fmt.Errorf("failed to create lesson: %w", err)
		}
		return lesson, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to look up lesson: %w", err)
	}

	existing.SupportCount++
	existing.LastSeenAt = nowMs
	existing.UpdatedAt = nowMs
	existing.EvidencePnL += lesson.EvidencePnL
	existing.EvidencePositionIDs = appendEvidenceIDs(existing.EvidencePositionIDs, lesson.EvidencePositionIDs)
	existing.EvidenceDecisionIDs = appendEvidenceIDs(existing.EvidenceDecisionIDs, lesson.EvidenceDecisionIDs)
	existing.Confidence = LessonConfidence(existing.SupportCount, existing.RefuteCount, existing.LastSeenAt, nowMs)
	existing.Priority = existing.Confidence

	// Repeated observation is what earns a lesson its way into the prompt.
	if existing.Status == LessonShadow && existing.SupportCount >= lessonPromoteAtSupport {
		existing.Status = LessonActive
	}

	// Only replace the wording when the new phrasing is clearly tighter, so
	// re-observations do not make the text drift with every hit.
	if len(lesson.Statement) > 0 && len(lesson.Statement) < len(existing.Statement)-20 {
		existing.Statement = lesson.Statement
	}

	if err := s.db.Save(&existing).Error; err != nil {
		return nil, fmt.Errorf("failed to reinforce lesson: %w", err)
	}
	return &existing, nil
}

// BuildLessonDedupeKey derives the exact-duplicate key for a lesson.
func BuildLessonDedupeKey(lessonType, symbol, side, regime, title string) string {
	slug := strings.ToLower(strings.TrimSpace(title))
	slug = strings.Join(strings.Fields(slug), "-")
	if len(slug) > 60 {
		slug = slug[:60]
	}
	return strings.ToLower(strings.Join([]string{
		strings.TrimSpace(lessonType),
		strings.TrimSpace(symbol),
		strings.TrimSpace(side),
		strings.TrimSpace(regime),
		slug,
	}, "|"))
}

func appendEvidenceIDs(existingJSON, incomingJSON string) string {
	var existing, incoming []int64
	_ = json.Unmarshal([]byte(existingJSON), &existing)
	_ = json.Unmarshal([]byte(incomingJSON), &incoming)

	seen := make(map[int64]bool, len(existing))
	for _, id := range existing {
		seen[id] = true
	}
	for _, id := range incoming {
		if !seen[id] {
			existing = append(existing, id)
			seen[id] = true
		}
	}
	// Keep the most recent evidence; the list is provenance, not an audit log.
	if len(existing) > lessonMaxEvidenceIDs {
		existing = existing[len(existing)-lessonMaxEvidenceIDs:]
	}
	out, err := json.Marshal(existing)
	if err != nil {
		return existingJSON
	}
	return string(out)
}

// SetStatus changes a lesson's lifecycle state (manual promote/archive).
func (s *LessonStore) SetStatus(traderID string, id int64, status string) error {
	if !s.isAvailable() {
		return nil
	}
	return s.db.Model(&TraderLesson{}).
		Where("id = ? AND trader_id = ?", id, traderID).
		Updates(map[string]interface{}{
			"status":     status,
			"updated_at": time.Now().UTC().UnixMilli(),
		}).Error
}

// ── Batch consolidation ─────────────────────────────────────────────────────

// ListForConsolidation returns the lessons a batch pass may act on: everything
// still in circulation or on probation. Archived rows are excluded — they are
// kept for audit, not for re-litigation.
func (s *LessonStore) ListForConsolidation(traderID string) ([]TraderLesson, error) {
	if !s.isAvailable() {
		return nil, nil
	}
	var lessons []TraderLesson
	err := s.db.Where("trader_id = ? AND status IN ?", traderID, []string{LessonActive, LessonShadow}).
		Order("id ASC").
		Find(&lessons).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list lessons for consolidation: %w", err)
	}
	return lessons, nil
}

// Merge folds absorbed lessons into a survivor.
//
// Absorbed rows are archived rather than deleted and point at the survivor, so
// the evidence trail behind a merged lesson stays walkable.
func (s *LessonStore) Merge(traderID string, keepID int64, absorbIDs []int64, statement, appliesWhen string) error {
	if !s.isAvailable() || keepID == 0 || len(absorbIDs) == 0 {
		return nil
	}

	var keep TraderLesson
	if err := s.db.Where("id = ? AND trader_id = ?", keepID, traderID).First(&keep).Error; err != nil {
		return fmt.Errorf("failed to load survivor lesson %d: %w", keepID, err)
	}

	var absorbed []TraderLesson
	if err := s.db.Where("id IN ? AND trader_id = ? AND id != ?", absorbIDs, traderID, keepID).
		Find(&absorbed).Error; err != nil {
		return fmt.Errorf("failed to load absorbed lessons: %w", err)
	}
	if len(absorbed) == 0 {
		return nil
	}

	nowMs := time.Now().UTC().UnixMilli()
	for _, other := range absorbed {
		keep.SupportCount += other.SupportCount
		keep.RefuteCount += other.RefuteCount
		keep.EvidencePnL += other.EvidencePnL
		keep.EvidencePositionIDs = appendEvidenceIDs(keep.EvidencePositionIDs, other.EvidencePositionIDs)
		keep.EvidenceDecisionIDs = appendEvidenceIDs(keep.EvidenceDecisionIDs, other.EvidenceDecisionIDs)
		if other.LastSeenAt > keep.LastSeenAt {
			keep.LastSeenAt = other.LastSeenAt
		}
		if other.FirstSeenAt > 0 && (keep.FirstSeenAt == 0 || other.FirstSeenAt < keep.FirstSeenAt) {
			keep.FirstSeenAt = other.FirstSeenAt
		}
	}

	if strings.TrimSpace(statement) != "" {
		keep.Statement = statement
	}
	if strings.TrimSpace(appliesWhen) != "" {
		keep.AppliesWhen = appliesWhen
	}
	keep.Confidence = LessonConfidence(keep.SupportCount, keep.RefuteCount, keep.LastSeenAt, nowMs)
	keep.Priority = keep.Confidence
	keep.UpdatedAt = nowMs
	if keep.Status == LessonShadow && keep.SupportCount >= lessonPromoteAtSupport {
		keep.Status = LessonActive
	}

	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&keep).Error; err != nil {
			return err
		}
		absorbedIDs := make([]int64, 0, len(absorbed))
		for _, other := range absorbed {
			absorbedIDs = append(absorbedIDs, other.ID)
		}
		return tx.Model(&TraderLesson{}).
			Where("id IN ? AND trader_id = ?", absorbedIDs, traderID).
			Updates(map[string]interface{}{
				"status":         LessonArchived,
				"merged_into_id": keepID,
				"updated_at":     nowMs,
			}).Error
	})
}

// Refute records evidence against a lesson. Refutations lower confidence and,
// once they outweigh support, retire it.
func (s *LessonStore) Refute(traderID string, id int64, positionIDs []int64) error {
	if !s.isAvailable() || id == 0 {
		return nil
	}
	var lesson TraderLesson
	if err := s.db.Where("id = ? AND trader_id = ?", id, traderID).First(&lesson).Error; err != nil {
		return fmt.Errorf("failed to load lesson %d: %w", id, err)
	}

	nowMs := time.Now().UTC().UnixMilli()
	lesson.RefuteCount++
	if len(positionIDs) > 0 {
		encoded, err := json.Marshal(positionIDs)
		if err == nil {
			lesson.EvidencePositionIDs = appendEvidenceIDs(lesson.EvidencePositionIDs, string(encoded))
		}
	}
	lesson.Confidence = LessonConfidence(lesson.SupportCount, lesson.RefuteCount, lesson.LastSeenAt, nowMs)
	lesson.Priority = lesson.Confidence
	lesson.UpdatedAt = nowMs
	return s.db.Save(&lesson).Error
}

// EvictionReport summarises what a consolidation pass retired.
type EvictionReport struct {
	Weak    int `json:"weak"`
	Refuted int `json:"refuted"`
	Stale   int `json:"stale"`
	OverCap int `json:"over_cap"`
}

// RecomputeAndEvict refreshes every lesson's score and retires the ones that no
// longer earn their place.
//
// All of it is deterministic Go: the model proposes merges and refutations, but
// what survives is decided here. Retirement archives rather than deletes.
func (s *LessonStore) RecomputeAndEvict(traderID string) (*EvictionReport, error) {
	report := &EvictionReport{}
	if !s.isAvailable() {
		return report, nil
	}

	lessons, err := s.ListForConsolidation(traderID)
	if err != nil {
		return nil, err
	}

	nowMs := time.Now().UTC().UnixMilli()
	dayMs := int64(24 * time.Hour / time.Millisecond)
	survivors := make([]TraderLesson, 0, len(lessons))

	for i := range lessons {
		lesson := lessons[i]
		lesson.Confidence = LessonConfidence(lesson.SupportCount, lesson.RefuteCount, lesson.LastSeenAt, nowMs)
		lesson.Priority = lesson.Confidence
		lesson.UpdatedAt = nowMs

		age := nowMs - lesson.LastSeenAt
		switch {
		case lesson.RefuteCount >= lesson.SupportCount && lesson.RefuteCount >= 2:
			lesson.Status = LessonArchived
			report.Refuted++
		case lesson.Confidence < 0.25 && lesson.SupportCount <= 1 && age > 7*dayMs:
			lesson.Status = LessonArchived
			report.Weak++
		case age > 45*dayMs:
			lesson.Status = LessonArchived
			report.Stale++
		default:
			survivors = append(survivors, lesson)
		}

		if err := s.db.Save(&lesson).Error; err != nil {
			return nil, fmt.Errorf("failed to update lesson %d: %w", lesson.ID, err)
		}
	}

	// Hard cap on what stays in circulation. This bounds both the table and the
	// size of the next consolidation prompt.
	active := make([]TraderLesson, 0, len(survivors))
	for _, lesson := range survivors {
		if lesson.Status == LessonActive {
			active = append(active, lesson)
		}
	}
	if len(active) > lessonMaxActive {
		sort.SliceStable(active, func(i, j int) bool { return active[i].Priority < active[j].Priority })
		excess := active[:len(active)-lessonMaxActive]
		ids := make([]int64, 0, len(excess))
		for _, lesson := range excess {
			ids = append(ids, lesson.ID)
		}
		if err := s.db.Model(&TraderLesson{}).
			Where("id IN ?", ids).
			Updates(map[string]interface{}{"status": LessonArchived, "updated_at": nowMs}).Error; err != nil {
			return nil, fmt.Errorf("failed to evict over-cap lessons: %w", err)
		}
		report.OverCap = len(ids)
	}

	return report, nil
}

// GroupSimilarLessons buckets lessons that plausibly say the same thing.
//
// Candidate grouping is done here, not by the model: feeding every pair to an
// LLM would make the consolidation prompt grow with the square of the lesson
// count. Only the suspicious groups are worth an LLM opinion.
func GroupSimilarLessons(lessons []TraderLesson) [][]TraderLesson {
	buckets := map[string][]TraderLesson{}
	for _, lesson := range lessons {
		key := strings.ToLower(lesson.LessonType + "|" + lesson.Symbol + "|" + lesson.Side)
		buckets[key] = append(buckets[key], lesson)
	}

	keys := make([]string, 0, len(buckets))
	for key := range buckets {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	groups := [][]TraderLesson{}
	for _, key := range keys {
		bucket := buckets[key]
		if len(bucket) < 2 {
			continue
		}
		used := make([]bool, len(bucket))
		for i := range bucket {
			if used[i] {
				continue
			}
			group := []TraderLesson{bucket[i]}
			used[i] = true
			for j := i + 1; j < len(bucket); j++ {
				if used[j] {
					continue
				}
				if jaccardSimilarity(bucket[i].Statement, bucket[j].Statement) >= 0.5 {
					group = append(group, bucket[j])
					used[j] = true
				}
			}
			if len(group) > 1 {
				groups = append(groups, group)
			}
		}
	}
	return groups
}

// jaccardSimilarity compares two statements as word sets.
func jaccardSimilarity(a, b string) float64 {
	setA := wordSet(a)
	setB := wordSet(b)
	if len(setA) == 0 || len(setB) == 0 {
		return 0
	}
	intersection := 0
	for word := range setA {
		if setB[word] {
			intersection++
		}
	}
	union := len(setA) + len(setB) - intersection
	if union == 0 {
		return 0
	}
	return float64(intersection) / float64(union)
}

// truncateUTF8 shortens text to at most max bytes without splitting a rune.
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.Fields(strings.ToLower(s)) {
		word = strings.Trim(word, ".,;:!?\"'()[]")
		if len(word) > 2 {
			out[word] = true
		}
	}
	return out
}

// ── Retrieval ───────────────────────────────────────────────────────────────

// LessonQuery describes what the current cycle is looking at.
type LessonQuery struct {
	CandidateSymbols []string
	PositionSymbols  []string
	PositionSides    []string
	Regime           string
	MaxLessons       int
	MaxChars         int
}

// SelectForPrompt picks the lessons worth showing this cycle.
//
// Scoring is pure Go and deterministic so it can be unit tested and reasoned
// about; the model is not asked to rank its own memory. Only active lessons are
// eligible — shadow ones are still on probation.
func (s *LessonStore) SelectForPrompt(traderID string, q LessonQuery) ([]TraderLesson, error) {
	if !s.isAvailable() {
		return nil, nil
	}
	if q.MaxLessons <= 0 {
		q.MaxLessons = 8
	}
	if q.MaxChars <= 0 {
		q.MaxChars = 1200
	}

	var candidates []TraderLesson
	err := s.db.Where("trader_id = ? AND status = ?", traderID, LessonActive).
		Order("priority DESC").
		Limit(200).
		Find(&candidates).Error
	if err != nil {
		return nil, fmt.Errorf("failed to load lessons: %w", err)
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	symbolSet := toUpperSet(q.CandidateSymbols)
	for _, sym := range q.PositionSymbols {
		symbolSet[strings.ToUpper(strings.TrimSpace(sym))] = true
	}
	sideSet := toUpperSet(q.PositionSides)

	nowMs := time.Now().UTC().UnixMilli()
	type scored struct {
		lesson TraderLesson
		score  float64
	}
	ranked := make([]scored, 0, len(candidates))
	for _, lesson := range candidates {
		relevance := 0.15
		switch {
		case lesson.Symbol == "":
			relevance = 0.6
		case symbolSet[strings.ToUpper(lesson.Symbol)]:
			relevance = 1.0
		}
		if lesson.Side != "" && sideSet[strings.ToUpper(lesson.Side)] {
			relevance += 0.3
		}
		if lesson.Regime != "" && q.Regime != "" && strings.EqualFold(lesson.Regime, q.Regime) {
			relevance += 0.2
		}

		freshness := LessonConfidence(lesson.SupportCount, lesson.RefuteCount, lesson.LastSeenAt, nowMs)
		ranked = append(ranked, scored{lesson: lesson, score: freshness * relevance})
	}

	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })

	// Diversity guard: without per-type buckets a single noisy symbol can fill
	// the entire budget with variations on one idea.
	perType := map[string]int{}
	genericUsed := 0
	chars := 0
	selected := make([]TraderLesson, 0, q.MaxLessons)
	for _, item := range ranked {
		if len(selected) >= q.MaxLessons {
			break
		}
		if perType[item.lesson.LessonType] >= lessonMaxActivePerType {
			continue
		}
		if item.lesson.Symbol == "" {
			if genericUsed >= lessonMaxGeneric {
				continue
			}
		}
		cost := len(item.lesson.Statement) + len(item.lesson.AppliesWhen) + 40
		if chars+cost > q.MaxChars {
			continue
		}

		perType[item.lesson.LessonType]++
		if item.lesson.Symbol == "" {
			genericUsed++
		}
		chars += cost
		selected = append(selected, item.lesson)
	}

	return selected, nil
}

func toUpperSet(values []string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, v := range values {
		v = strings.ToUpper(strings.TrimSpace(v))
		if v != "" {
			out[v] = true
		}
	}
	return out
}

// MarkInjected records that these lessons were shown to the model.
func (s *LessonStore) MarkInjected(ids []int64) error {
	if !s.isAvailable() || len(ids) == 0 {
		return nil
	}
	return s.db.Model(&TraderLesson{}).
		Where("id IN ?", ids).
		Updates(map[string]interface{}{
			"last_injected_at": time.Now().UTC().UnixMilli(),
			"inject_count":     gorm.Expr("inject_count + 1"),
		}).Error
}

// List returns lessons for the UI/API.
func (s *LessonStore) List(traderID, status string, limit int) ([]TraderLesson, error) {
	if !s.isAvailable() {
		return nil, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	query := s.db.Where("trader_id = ?", traderID)
	if status != "" {
		query = query.Where("status = ?", status)
	}
	var lessons []TraderLesson
	if err := query.Order("priority DESC, id DESC").Limit(limit).Find(&lessons).Error; err != nil {
		return nil, fmt.Errorf("failed to list lessons: %w", err)
	}
	return lessons, nil
}

// ── Reflection ledger ───────────────────────────────────────────────────────

// ReflectionWatermark returns the exit time of the most recently reflected
// trade. Polling this beats hooking every close site: closes are written from
// nine exchange packages plus two shared paths, most of which have no trader
// context to hook into.
func (s *LessonStore) ReflectionWatermark(traderID string) (int64, error) {
	if !s.isAvailable() {
		return 0, nil
	}
	var watermark *int64
	err := s.db.Model(&TradeReflection{}).
		Where("trader_id = ?", traderID).
		Select("MAX(exit_time)").
		Scan(&watermark).Error
	if err != nil {
		return 0, fmt.Errorf("failed to read reflection watermark: %w", err)
	}
	if watermark == nil {
		return 0, nil
	}
	return *watermark, nil
}

// BeginReflection claims a trade for reflection. Returns nil if it was already
// claimed — the unique index makes this safe against races and restarts.
func (s *LessonStore) BeginReflection(r *TradeReflection) (*TradeReflection, error) {
	if !s.isAvailable() || r == nil {
		return nil, nil
	}
	nowMs := time.Now().UTC().UnixMilli()
	r.Status = ReflectionPending
	r.CreatedAt = nowMs
	r.UpdatedAt = nowMs
	if r.LessonIDs == "" {
		r.LessonIDs = "[]"
	}

	if err := s.db.Omit("ID").Create(r).Error; err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") || strings.Contains(err.Error(), "duplicate key") {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to begin reflection: %w", err)
	}
	return r, nil
}

// FinishReflection records the outcome of a reflection attempt.
func (s *LessonStore) FinishReflection(id int64, status, verdict, rawResponse string, lessonIDs []int64) error {
	if !s.isAvailable() || id == 0 {
		return nil
	}
	idsJSON, err := json.Marshal(lessonIDs)
	if err != nil {
		idsJSON = []byte("[]")
	}
	// Rune-aware: raw responses routinely exceed this and routinely contain
	// multibyte characters. A mid-rune cut makes the UPDATE fail on PostgreSQL,
	// and every caller discards this error, which would leave the row stuck at
	// "pending" — the state the UI reads as still in flight.
	rawResponse = truncateUTF8(rawResponse, 8000)
	return s.db.Model(&TradeReflection{}).
		Where("id = ?", id).
		Updates(map[string]interface{}{
			"status":       status,
			"verdict":      verdict,
			"raw_response": rawResponse,
			"lesson_ids":   string(idsJSON),
			"updated_at":   time.Now().UTC().UnixMilli(),
		}).Error
}

// CountReflectionsSince counts reflection attempts in a window, for rate limiting.
func (s *LessonStore) CountReflectionsSince(traderID string, sinceMs int64) (int64, error) {
	if !s.isAvailable() {
		return 0, nil
	}
	var count int64
	err := s.db.Model(&TradeReflection{}).
		Where("trader_id = ? AND created_at >= ?", traderID, sinceMs).
		Count(&count).Error
	if err != nil {
		return 0, fmt.Errorf("failed to count reflections: %w", err)
	}
	return count, nil
}

// ListReflections returns the reflection ledger for the UI/API.
func (s *LessonStore) ListReflections(traderID string, limit int) ([]TradeReflection, error) {
	if !s.isAvailable() {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var reflections []TradeReflection
	err := s.db.Where("trader_id = ?", traderID).
		Order("exit_time DESC").
		Limit(limit).
		Find(&reflections).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list reflections: %w", err)
	}
	return reflections, nil
}
