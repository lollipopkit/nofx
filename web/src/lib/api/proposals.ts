import type { StrategyProposal } from '../../types'
import { API_BASE, httpClient } from './helpers'

export const proposalApi = {
  async getProposals(
    options: { status?: string; traderId?: string; limit?: number } = {}
  ): Promise<StrategyProposal[]> {
    const params = new URLSearchParams()
    if (options.status) params.set('status', options.status)
    if (options.traderId) params.set('trader_id', options.traderId)
    if (options.limit) params.set('limit', String(options.limit))

    const query = params.toString()
    const result = await httpClient.get<{ proposals: StrategyProposal[] }>(
      `${API_BASE}/proposals${query ? `?${query}` : ''}`
    )
    if (!result.success) throw new Error('Failed to fetch proposals')
    const proposals = result.data?.proposals
    return Array.isArray(proposals) ? proposals : []
  },

  // Applying can legitimately fail with 409 when the strategy changed after the
  // proposal was made, so the server's message is surfaced rather than replaced.
  async approveProposal(proposalId: number): Promise<void> {
    const result = await httpClient.post<{ ok: boolean; error?: string }>(
      `${API_BASE}/proposals/${proposalId}/approve`,
      {}
    )
    if (!result.success) {
      throw new Error(result.data?.error || 'Failed to approve proposal')
    }
  },

  async rejectProposal(proposalId: number, note = ''): Promise<void> {
    const result = await httpClient.post(`${API_BASE}/proposals/${proposalId}/reject`, { note })
    if (!result.success) throw new Error('Failed to reject proposal')
  },
}
