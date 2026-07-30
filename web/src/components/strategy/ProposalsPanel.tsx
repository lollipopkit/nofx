import { useCallback, useEffect, useState } from 'react'
import { ClipboardCheck, Check, X, AlertTriangle } from 'lucide-react'
import type { Language } from '../../i18n/translations'
import { t } from '../../i18n/translations'
import type { StrategyProposal } from '../../types'
import { proposalApi } from '../../lib/api/proposals'
import { useConfirmDialog } from '../common/ConfirmDialog'
import { notify } from '../../lib/notify'

interface ProposalsPanelProps {
  traderId?: string
  language: Language
}

export function ProposalsPanel({ traderId, language }: ProposalsPanelProps) {
  const [proposals, setProposals] = useState<StrategyProposal[]>([])
  const [busyId, setBusyId] = useState<number | null>(null)
  const [loading, setLoading] = useState(true)
  const { confirm } = useConfirmDialog()

  const load = useCallback(async () => {
    try {
      setProposals(await proposalApi.getProposals({ status: 'pending', traderId }))
    } catch {
      // A missing proposals endpoint or an empty queue are both non-events.
      setProposals([])
    } finally {
      setLoading(false)
    }
  }, [traderId])

  useEffect(() => {
    void load()
  }, [load])

  const approve = async (proposal: StrategyProposal) => {
    // Loosening a risk limit gets an extra, explicit confirmation. Tightening
    // one does not — the friction should sit where the danger is.
    if (proposal.risk_direction === 'up') {
      const ok = await confirm({
        title: t('proposals.confirmRiskTitle', language),
        message: t('proposals.confirmRiskBody', language, {
          param: proposal.param,
          from: proposal.current_value,
          to: proposal.proposed_value,
        }),
        okText: t('proposals.approve', language),
      })
      if (!ok) return
    }

    setBusyId(proposal.id)
    try {
      await proposalApi.approveProposal(proposal.id)
      notify.success(t('proposals.approved', language))
      await load()
    } catch (err) {
      notify.error(err instanceof Error ? err.message : t('proposals.approveFailed', language))
    } finally {
      setBusyId(null)
    }
  }

  const reject = async (proposal: StrategyProposal) => {
    setBusyId(proposal.id)
    try {
      await proposalApi.rejectProposal(proposal.id)
      await load()
    } catch (err) {
      notify.error(err instanceof Error ? err.message : t('proposals.rejectFailed', language))
    } finally {
      setBusyId(null)
    }
  }

  if (loading || proposals.length === 0) return null

  return (
    <div className="rounded-lg border border-nofx-gold/25 bg-nofx-gold/5 p-4">
      <div className="mb-3 flex items-center gap-2 text-sm font-semibold text-nofx-text">
        <ClipboardCheck className="h-4 w-4 text-nofx-gold" />
        {t('proposals.title', language)}
        <span className="rounded bg-nofx-gold/15 px-1.5 py-0.5 text-[10px] text-nofx-gold">
          {proposals.length}
        </span>
      </div>

      <p className="mb-3 text-xs text-nofx-text-muted">
        {t('proposals.explainer', language)}
      </p>

      <div className="space-y-3">
        {proposals.map((proposal) => (
          <div
            key={proposal.id}
            className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper p-3"
          >
            <div className="flex flex-wrap items-center gap-2 font-mono text-xs">
              <span className="text-nofx-text">{proposal.param}</span>
              <span className="text-nofx-text-muted">{proposal.current_value}</span>
              <span className="text-nofx-text-muted">→</span>
              <span
                className={
                  proposal.risk_direction === 'up'
                    ? 'font-semibold text-nofx-danger'
                    : 'font-semibold text-nofx-success'
                }
              >
                {proposal.proposed_value}
              </span>
              {proposal.risk_direction === 'up' ? (
                <span className="inline-flex items-center gap-1 rounded bg-nofx-danger/10 px-1.5 py-0.5 text-[10px] text-nofx-danger">
                  <AlertTriangle className="h-3 w-3" />
                  {t('proposals.increasesRisk', language)}
                </span>
              ) : null}
            </div>

            {proposal.clamped_from ? (
              <div className="mt-1 text-[11px] text-nofx-text-muted">
                {t('proposals.clamped', language, { original: proposal.clamped_from })}
              </div>
            ) : null}

            {proposal.rationale ? (
              <div className="mt-2 text-xs text-nofx-text">{proposal.rationale}</div>
            ) : null}
            {proposal.expected_effect ? (
              <div className="mt-1 text-xs text-nofx-text-muted">
                {t('proposals.expected', language)}: {proposal.expected_effect}
              </div>
            ) : null}

            <div className="mt-3 flex gap-2">
              <button
                type="button"
                disabled={busyId === proposal.id}
                onClick={() => void approve(proposal)}
                className="inline-flex items-center gap-1 rounded border border-nofx-success/25 bg-nofx-success/10 px-2 py-1 text-[11px] text-nofx-success disabled:opacity-50"
              >
                <Check className="h-3 w-3" />
                {t('proposals.approve', language)}
              </button>
              <button
                type="button"
                disabled={busyId === proposal.id}
                onClick={() => void reject(proposal)}
                className="inline-flex items-center gap-1 rounded border border-[rgba(26,24,19,0.14)] px-2 py-1 text-[11px] text-nofx-text-muted disabled:opacity-50"
              >
                <X className="h-3 w-3" />
                {t('proposals.reject', language)}
              </button>
            </div>
          </div>
        ))}
      </div>
    </div>
  )
}
