import { useCallback, useEffect, useState } from 'react'
import { Brain, ChevronDown, ChevronUp, Eye, EyeOff, Archive } from 'lucide-react'
import type { Language } from '../../i18n/translations'
import { t } from '../../i18n/translations'
import type { TraderLesson, TradeReflection } from '../../types'
import { learningApi } from '../../lib/api/learning'

interface LessonsPanelProps {
  traderId: string
  language: Language
}

// Reflection statuses that mean the attempt did not produce anything. A run of
// these is the signal that the reflection prompt or the model is misbehaving,
// so they are surfaced rather than hidden.
const failedReflectionStatuses = new Set(['parse_failed', 'llm_failed'])

export function LessonsPanel({ traderId, language }: LessonsPanelProps) {
  const [lessons, setLessons] = useState<TraderLesson[]>([])
  const [reflections, setReflections] = useState<TradeReflection[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [expanded, setExpanded] = useState(false)
  const [busyId, setBusyId] = useState<number | null>(null)

  const load = useCallback(async () => {
    if (!traderId) return
    try {
      const [nextLessons, nextReflections] = await Promise.all([
        learningApi.getLessons(traderId, { limit: 50 }),
        learningApi.getReflections(traderId, 20),
      ])
      setLessons(nextLessons)
      setReflections(nextReflections)
      setError(null)
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Unknown error')
    } finally {
      setLoading(false)
    }
  }, [traderId])

  useEffect(() => {
    void load()
  }, [load])

  const setStatus = async (
    lesson: TraderLesson,
    status: 'active' | 'shadow' | 'archived'
  ) => {
    setBusyId(lesson.id)
    try {
      await learningApi.updateLessonStatus(traderId, lesson.id, status)
      await load()
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Unknown error')
    } finally {
      setBusyId(null)
    }
  }

  const active = lessons.filter((lesson) => lesson.status === 'active')
  const shadow = lessons.filter((lesson) => lesson.status === 'shadow')
  const failedCount = reflections.filter((item) =>
    failedReflectionStatuses.has(item.status)
  ).length

  if (loading) return null

  // Nothing learned and nothing attempted: stay out of the way entirely.
  if (lessons.length === 0 && reflections.length === 0 && !error) return null

  return (
    <div className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-lighter p-4">
      <button
        type="button"
        onClick={() => setExpanded((prev) => !prev)}
        className="flex w-full items-center justify-between gap-3 text-left"
      >
        <span className="flex items-center gap-2 text-sm font-semibold text-nofx-text">
          <Brain className="h-4 w-4 text-nofx-gold" />
          {t('learning.title', language)}
          <span className="text-xs font-normal text-nofx-text-muted">
            {t('learning.counts', language, {
              active: active.length,
              shadow: shadow.length,
            })}
          </span>
        </span>
        {expanded ? (
          <ChevronUp className="h-4 w-4 text-nofx-text-muted" />
        ) : (
          <ChevronDown className="h-4 w-4 text-nofx-text-muted" />
        )}
      </button>

      {error ? (
        <div className="mt-3 rounded border border-nofx-danger/25 bg-nofx-danger/10 px-3 py-2 text-xs text-nofx-danger">
          {error}
        </div>
      ) : null}

      {expanded ? (
        <div className="mt-4 space-y-4">
          <p className="text-xs text-nofx-text-muted">
            {t('learning.explainer', language)}
          </p>

          {lessons.length === 0 ? (
            <div className="rounded border border-dashed border-[rgba(26,24,19,0.14)] px-3 py-4 text-center text-xs text-nofx-text-muted">
              {t('learning.noLessons', language)}
            </div>
          ) : (
            <div className="space-y-2">
              {lessons
                .filter((lesson) => lesson.status !== 'archived')
                .map((lesson) => (
                  <div
                    key={lesson.id}
                    className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper p-3"
                  >
                    <div className="flex flex-wrap items-center gap-2 text-[10px] font-mono uppercase tracking-wider">
                      <span className="rounded border border-nofx-gold/25 bg-nofx-gold/10 px-1.5 py-0.5 text-nofx-gold">
                        {lesson.lesson_type}
                      </span>
                      <span className="text-nofx-text-muted">
                        {lesson.symbol || t('learning.anySymbol', language)}
                        {lesson.side ? ` · ${lesson.side}` : ''}
                      </span>
                      <span
                        className={`rounded px-1.5 py-0.5 ${
                          lesson.status === 'active'
                            ? 'bg-nofx-success/10 text-nofx-success'
                            : 'bg-nofx-text-muted/10 text-nofx-text-muted'
                        }`}
                      >
                        {lesson.status === 'active'
                          ? t('learning.statusActive', language)
                          : t('learning.statusShadow', language)}
                      </span>
                      <span className="text-nofx-text-muted">
                        {t('learning.evidence', language, {
                          confidence: lesson.confidence.toFixed(2),
                          n: lesson.support_count,
                        })}
                      </span>
                    </div>

                    <div className="mt-2 text-sm text-nofx-text">{lesson.statement}</div>
                    {lesson.applies_when ? (
                      <div className="mt-1 text-xs text-nofx-text-muted">
                        {t('learning.appliesWhen', language)}: {lesson.applies_when}
                      </div>
                    ) : null}

                    <div className="mt-2 flex gap-2">
                      {lesson.status === 'shadow' ? (
                        <button
                          type="button"
                          disabled={busyId === lesson.id}
                          onClick={() => void setStatus(lesson, 'active')}
                          className="inline-flex items-center gap-1 rounded border border-nofx-success/25 bg-nofx-success/10 px-2 py-1 text-[10px] text-nofx-success disabled:opacity-50"
                        >
                          <Eye className="h-3 w-3" />
                          {t('learning.promote', language)}
                        </button>
                      ) : (
                        <button
                          type="button"
                          disabled={busyId === lesson.id}
                          onClick={() => void setStatus(lesson, 'shadow')}
                          className="inline-flex items-center gap-1 rounded border border-[rgba(26,24,19,0.14)] px-2 py-1 text-[10px] text-nofx-text-muted disabled:opacity-50"
                        >
                          <EyeOff className="h-3 w-3" />
                          {t('learning.demote', language)}
                        </button>
                      )}
                      <button
                        type="button"
                        disabled={busyId === lesson.id}
                        onClick={() => void setStatus(lesson, 'archived')}
                        className="inline-flex items-center gap-1 rounded border border-[rgba(26,24,19,0.14)] px-2 py-1 text-[10px] text-nofx-text-muted disabled:opacity-50"
                      >
                        <Archive className="h-3 w-3" />
                        {t('learning.archive', language)}
                      </button>
                    </div>
                  </div>
                ))}
            </div>
          )}

          {reflections.length > 0 ? (
            <div>
              <div className="mb-2 flex items-center gap-2 text-xs font-semibold text-nofx-text">
                {t('learning.reflectionLog', language)}
                {failedCount > 0 ? (
                  <span className="rounded bg-nofx-danger/10 px-1.5 py-0.5 text-[10px] text-nofx-danger">
                    {t('learning.failedCount', language, { count: failedCount })}
                  </span>
                ) : null}
              </div>
              <div className="space-y-1">
                {reflections.slice(0, 10).map((item) => (
                  <div
                    key={item.id}
                    className="flex flex-wrap items-center gap-2 rounded border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper px-2 py-1.5 text-[11px] font-mono"
                  >
                    <span className="text-nofx-text">{item.symbol || '—'}</span>
                    <span
                      className={
                        item.pnl >= 0 ? 'text-nofx-success' : 'text-nofx-danger'
                      }
                    >
                      {item.pnl >= 0 ? '+' : ''}
                      {item.pnl.toFixed(2)}
                    </span>
                    <span className="text-nofx-text-muted">{item.verdict || '—'}</span>
                    <span
                      className={`ml-auto ${
                        failedReflectionStatuses.has(item.status)
                          ? 'text-nofx-danger'
                          : 'text-nofx-text-muted'
                      }`}
                    >
                      {item.status}
                    </span>
                  </div>
                ))}
              </div>
            </div>
          ) : null}
        </div>
      ) : null}
    </div>
  )
}
