import type { TraderLesson, TradeReflection } from '../../types'
import { API_BASE, httpClient } from './helpers'

export const learningApi = {
  async getLessons(
    traderId: string,
    options: { status?: string; limit?: number } = {}
  ): Promise<TraderLesson[]> {
    const params = new URLSearchParams({ trader_id: traderId })
    if (options.status) params.set('status', options.status)
    if (options.limit) params.set('limit', String(options.limit))

    const result = await httpClient.get<{ lessons: TraderLesson[] }>(
      `${API_BASE}/lessons?${params.toString()}`
    )
    if (!result.success) throw new Error('Failed to fetch lessons')
    const lessons = result.data?.lessons
    return Array.isArray(lessons) ? lessons : []
  },

  // Promote a lesson into circulation before it has accumulated enough evidence
  // on its own, or pull one out when it is plainly wrong.
  async updateLessonStatus(
    traderId: string,
    lessonId: number,
    status: 'active' | 'shadow' | 'archived'
  ): Promise<void> {
    const result = await httpClient.patch(
      `${API_BASE}/lessons/${lessonId}?trader_id=${encodeURIComponent(traderId)}`,
      { status }
    )
    if (!result.success) throw new Error('Failed to update lesson')
  },

  async getReflections(traderId: string, limit = 20): Promise<TradeReflection[]> {
    const result = await httpClient.get<{ reflections: TradeReflection[] }>(
      `${API_BASE}/reflections?trader_id=${encodeURIComponent(traderId)}&limit=${limit}`
    )
    if (!result.success) throw new Error('Failed to fetch reflections')
    const reflections = result.data?.reflections
    return Array.isArray(reflections) ? reflections : []
  },
}
