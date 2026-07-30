import { useCallback, useEffect, useMemo, useState } from 'react'
import { pick, t } from '../i18n/translations'
import { useNavigate } from 'react-router-dom'
import {
  Bot,
  Check,
  Loader2,
  Plus,
  RefreshCw,
  Save,
  Shield,
  Sparkles,
  Trash2,
} from 'lucide-react'
import { useAuth } from '../contexts/AuthContext'
import { useLanguage } from '../contexts/LanguageContext'
import { DeepVoidBackground } from '../components/common/DeepVoidBackground'
import { api } from '../lib/api'
import { confirmToast, notify } from '../lib/notify'
import type {
  AIStrategyConfig,
  CoinSourceConfig,
  IndicatorConfig,
  RiskControlConfig,
  Strategy,
  StrategyConfig,
} from '../types'
import type { AIModel, Exchange } from '../types'
import type { MarketSymbol } from '../lib/api/data'
import { buildDashboardPath } from '../router/paths'

const API_BASE = import.meta.env.VITE_API_BASE || ''

const timeframeOptions = ['5m', '15m', '30m', '1h', '4h', '1d']
const barCountOptions = [20, 30, 50]
const topNOptions = [5, 6, 7, 8, 9, 10]
const confidenceOptions = [65, 75, 82]

function modelHasCredential(model: AIModel) {
  return Boolean(model.has_api_key || model.apiKey)
}

function pickTradingModel(models: AIModel[]) {
  return models.find((model) => model.enabled && modelHasCredential(model)) || null
}

function isHyperliquidExchange(exchange: Exchange) {
  return exchange.exchange_type === 'hyperliquid'
}

function hyperliquidWalletAddress(exchange: Exchange) {
  return exchange.hyperliquidWalletAddr || ''
}

function pickTradingExchange(exchanges: Exchange[]) {
  return (
    exchanges.find(
      (exchange) =>
        isHyperliquidExchange(exchange) &&
        exchange.enabled &&
        modelHasExchangeKey(exchange) &&
        Boolean(exchange.hyperliquidBuilderApproved) &&
        hyperliquidWalletAddress(exchange).trim() !== ''
    ) || null
  )
}

function modelHasExchangeKey(exchange: Exchange) {
  return Boolean(exchange.has_api_key || exchange.apiKey)
}

type Profile = 'careful' | 'balanced' | 'active'

const profileOptions: Array<{
  value: Profile
  zh: string
  en: string
  id: string
  zhNote: string
  enNote: string
  idNote: string
  maxPositions: number
  leverage: number
  confidence: number
  topN: number
  timeframe: string
  bars: number
  margin: number
  promptZh: string
  promptEn: string
  promptId: string
}> = [
  {
    value: 'careful',
    zh: '谨慎',
    en: 'Careful',
    id: 'Hati-hati',
    zhNote: '更少交易，只在信号一致时入场',
    enNote: 'Fewer trades, only aligned signals',
    idNote: 'Lebih sedikit transaksi, hanya saat sinyal selaras',
    maxPositions: 1,
    leverage: 10,
    confidence: 82,
    topN: 5,
    timeframe: '1h',
    bars: 30,
    margin: 1.0,
    promptZh:
      '谨慎模式：仅当趋势、动量与原始K线在多个周期上保持一致时才开仓；出现冲突时观望。',
    promptEn:
      'Careful mode: open only when trend, momentum and raw candles agree across timeframes; wait on conflicts.',
    promptId:
      'Mode hati-hati: buka posisi hanya saat tren, momentum, dan candle mentah selaras di berbagai timeframe; tunggu saat ada konflik.',
  },
  {
    value: 'balanced',
    zh: '均衡',
    en: 'Balanced',
    id: 'Seimbang',
    zhNote: '机会与风险的推荐平衡',
    enNote: 'Recommended balance of opportunity and risk',
    idNote: 'Keseimbangan rekomendasi antara peluang dan risiko',
    maxPositions: 2,
    leverage: 10,
    confidence: 75,
    topN: 5,
    timeframe: '15m',
    bars: 30,
    margin: 1.0,
    promptZh:
      '均衡模式：当原始K线与指标一致时，优先选择成交量最高的候选币；止损止盈依据近期价格结构设置。',
    promptEn:
      'Balanced mode: prioritize the top-volume candidates when raw candles and indicators agree; size stops and targets off recent structure.',
    promptId:
      'Mode seimbang: prioritaskan kandidat dengan volume tertinggi saat candle mentah dan indikator selaras; tentukan stop dan target berdasarkan struktur harga terkini.',
  },
  {
    value: 'active',
    zh: '激进',
    en: 'Active',
    id: 'Agresif',
    zhNote: '更快捕捉趋势，持仓更多',
    enNote: 'Faster trend capture with more positions',
    idNote: 'Menangkap tren lebih cepat dengan lebih banyak posisi',
    maxPositions: 3,
    leverage: 10,
    confidence: 68,
    topN: 8,
    timeframe: '5m',
    bars: 50,
    margin: 1.0,
    promptZh:
      '激进模式：更快跟随强动量，但需要多项指标确认，并始终设置明确止损。',
    promptEn:
      'Active mode: follow strong momentum faster, but require multi-indicator confirmation and always set explicit stops.',
    promptId:
      'Mode agresif: ikuti momentum kuat lebih cepat, tetapi perlu konfirmasi multi-indikator dan selalu tetapkan stop yang jelas.',
  },
]

function getAIConfig(config: StrategyConfig): AIStrategyConfig | null {
  if (config.ai_config) return config.ai_config
  if (config.coin_source && config.indicators && config.risk_control) {
    return {
      coin_source: config.coin_source,
      indicators: config.indicators,
      risk_control: config.risk_control,
      prompt_sections: config.prompt_sections,
      custom_prompt: config.custom_prompt,
    }
  }
  return null
}

function defaultCoinSource(
  source?: Partial<CoinSourceConfig>
): CoinSourceConfig {
  const staticCoins = source?.static_coins || []
  const minHyperMainLimit =
    staticCoins.length > 0 ? Math.min(staticCoins.length, 10) : 10
  const hyperMainLimit = Math.min(
    Math.max(source?.hyper_main_limit || minHyperMainLimit, minHyperMainLimit),
    10
  )
  // Respect an explicit source_type (e.g. 'static' for CEX users); only
  // default to the top-Hyperliquid-volume auto source when none was set.
  const sourceType = source?.source_type || 'hyper_main'
  return {
    source_type: sourceType,
    static_coins: staticCoins,
    excluded_coins: [],
    use_ai500: false,
    ai500_limit: 0,
    use_oi_top: false,
    oi_top_limit: 0,
    use_oi_low: false,
    oi_low_limit: 0,
    use_hyper_all: false,
    use_hyper_main: sourceType === 'hyper_main',
    hyper_main_limit: hyperMainLimit,
    hyper_rank_category: source?.hyper_rank_category || 'all',
    hyper_rank_direction: 'gainers',
    hyper_rank_limit: 0,
  }
}

function defaultIndicators(
  indicators?: Partial<IndicatorConfig>
): IndicatorConfig {
  const klines = indicators?.klines || {
    primary_timeframe: '15m',
    primary_count: 30,
    enable_multi_timeframe: false,
  }

  return {
    klines: {
      primary_timeframe: klines.primary_timeframe || '15m',
      primary_count: klines.primary_count || 30,
      longer_timeframe: '',
      longer_count: 0,
      enable_multi_timeframe: false,
      selected_timeframes: [klines.primary_timeframe || '15m'],
    },
    enable_raw_klines: true,
    enable_ema: false,
    enable_macd: false,
    enable_rsi: false,
    enable_atr: false,
    enable_boll: false,
    enable_volume: false,
    enable_oi: false,
    enable_funding_rate: false,
    nofxos_api_key: '',
    enable_quant_data: false,
    enable_quant_oi: false,
    enable_quant_netflow: false,
    enable_oi_ranking: false,
    enable_netflow_ranking: false,
    enable_price_ranking: false,
  }
}

function defaultRisk(risk?: Partial<RiskControlConfig>): RiskControlConfig {
  const leverage =
    risk?.altcoin_max_leverage || risk?.btc_eth_max_leverage || 10
  return {
    max_positions: risk?.max_positions || 2,
    btc_eth_max_leverage: leverage,
    altcoin_max_leverage: leverage,
    btc_eth_max_position_value_ratio:
      risk?.btc_eth_max_position_value_ratio || 10,
    altcoin_max_position_value_ratio:
      risk?.altcoin_max_position_value_ratio || 10,
    max_margin_usage: risk?.max_margin_usage || 1.0,
    min_position_size: risk?.min_position_size || 12,
    min_risk_reward_ratio: risk?.min_risk_reward_ratio || 3,
    min_confidence: risk?.min_confidence || 78,
  }
}

function simplifyConfig(
  config: StrategyConfig | null | undefined
): StrategyConfig {
  const ai = config ? getAIConfig(config) : null
  return {
    strategy_type: 'ai_trading',
    language: config?.language || 'zh',
    ai_config: {
      coin_source: defaultCoinSource(ai?.coin_source),
      indicators: defaultIndicators(ai?.indicators),
      risk_control: defaultRisk(ai?.risk_control),
      custom_prompt: ai?.custom_prompt || '',
      prompt_sections: ai?.prompt_sections,
    },
    grid_config: null,
    publish_config: config?.publish_config,
  }
}

function normalizeSymbol(symbol: string) {
  return symbol
    .trim()
    .toUpperCase()
    .replace(/^XYZ:/, '')
    .replace(/-USDC$/, '')
}

function profileFromRisk(risk: RiskControlConfig | null | undefined): Profile {
  if (!risk) return 'balanced'
  if (risk.min_confidence >= 80 || risk.max_positions <= 1) return 'careful'
  if (risk.altcoin_max_leverage >= 5 || risk.max_positions >= 3) return 'active'
  return 'balanced'
}

function formatChange(value?: number) {
  if (typeof value !== 'number' || Number.isNaN(value)) return ''
  const sign = value > 0 ? '+' : ''
  return `${sign}${value.toFixed(2)}%`
}


export function StrategyStudioPage() {
  const { token } = useAuth()
  const { language } = useLanguage()
  const navigate = useNavigate()
  const [strategies, setStrategies] = useState<Strategy[]>([])
  const [selectedStrategy, setSelectedStrategy] = useState<Strategy | null>(
    null
  )
  const [editingConfig, setEditingConfig] = useState<StrategyConfig | null>(
    null
  )
  const [symbols, setSymbols] = useState<MarketSymbol[]>([])
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [symbolsLoading, setSymbolsLoading] = useState(false)
  const [symbolsError, setSymbolsError] = useState('')
  const [hasChanges, setHasChanges] = useState(false)

  const aiConfig = editingConfig?.ai_config || null
  const coinSource = aiConfig?.coin_source
  const indicators = aiConfig?.indicators
  const risk = aiConfig?.risk_control
  const selectedSymbols = coinSource?.static_coins || []
  const sourceType = coinSource?.source_type || 'hyper_main'
  const activeProfile = profileFromRisk(risk)

  const visibleSymbols = useMemo(() => {
    const tradefi = symbols.filter((item) => item.category !== 'crypto')
    return [...tradefi].sort(
      (a, b) => (b.volume_24h || 0) - (a.volume_24h || 0)
    )
  }, [symbols])

  const selectedSet = useMemo(
    () => new Set(selectedSymbols.map(normalizeSymbol)),
    [selectedSymbols]
  )

  const loadStrategies = useCallback(
    async (preferredStrategyId?: string) => {
      if (!token) return
      setLoading(true)
      try {
        const result = await api.getStrategies()
        setStrategies(result)
        const next =
          (preferredStrategyId
            ? result.find((item) => item.id === preferredStrategyId)
            : null) ||
          result.find((item) => item.is_active) ||
          result[0] ||
          null
        setSelectedStrategy(next)
        setEditingConfig(next ? simplifyConfig(next.config) : null)
        setHasChanges(false)
      } catch (err) {
        notify.error(
          err instanceof Error ? err.message : 'Failed to load strategies'
        )
      } finally {
        setLoading(false)
      }
    },
    [token]
  )

  const loadSymbols = useCallback(async () => {
    setSymbolsLoading(true)
    setSymbolsError('')
    try {
      const result = await api.getSymbols('hyperliquid-xyz')
      setSymbols(result.symbols || [])
    } catch (err) {
      setSymbolsError(
        err instanceof Error ? err.message : 'Symbol list unavailable'
      )
    } finally {
      setSymbolsLoading(false)
    }
  }, [])

  useEffect(() => {
    void loadStrategies()
    void loadSymbols()
  }, [loadStrategies, loadSymbols])

  const patchAI = (patch: Partial<AIStrategyConfig>) => {
    setEditingConfig((prev) => {
      const base = simplifyConfig(prev)
      return {
        ...base,
        language: language as 'zh' | 'en',
        ai_config: {
          ...base.ai_config!,
          ...patch,
        },
      }
    })
    setHasChanges(true)
  }

  const patchCoinSource = (patch: Partial<CoinSourceConfig>) => {
    patchAI({
      coin_source: defaultCoinSource({
        ...coinSource,
        ...patch,
      }),
    })
  }

  const patchIndicators = (patch: Partial<IndicatorConfig>) => {
    patchAI({
      indicators: defaultIndicators({
        ...indicators,
        ...patch,
      }),
    })
  }

  const patchRisk = (patch: Partial<RiskControlConfig>) => {
    patchAI({
      risk_control: defaultRisk({
        ...risk,
        ...patch,
      }),
    })
  }

  const createStrategy = async () => {
    if (!token) return
    try {
      const response = await fetch(
        `${API_BASE}/api/strategies/default-config?lang=${language}`,
        { headers: { Authorization: `Bearer ${token}` } }
      )
      const defaultConfig = response.ok
        ? simplifyConfig(await response.json())
        : simplifyConfig(null)
      defaultConfig.language = language as 'zh' | 'en'
      defaultConfig.ai_config = {
        ...defaultConfig.ai_config!,
        coin_source: defaultCoinSource({
          ...defaultConfig.ai_config?.coin_source,
          static_coins: [],
          hyper_rank_category: 'all',
          source_type: 'hyper_main',
          hyper_main_limit: 10,
        }),
        indicators: defaultIndicators({
          ...defaultConfig.ai_config?.indicators,
          klines: {
            primary_timeframe: '15m',
            primary_count: 30,
            enable_multi_timeframe: false,
            selected_timeframes: ['15m'],
          },
        }),
        risk_control: defaultRisk({
          ...defaultConfig.ai_config?.risk_control,
          max_positions: 2,
          btc_eth_max_leverage: 10,
          altcoin_max_leverage: 10,
          btc_eth_max_position_value_ratio: 10,
          altcoin_max_position_value_ratio: 10,
          max_margin_usage: 1.0,
          min_confidence: 78,
          min_risk_reward_ratio: 3,
        }),
        custom_prompt:
          'NOFX Autopilot trades the top Hyperliquid pairs by 24h volume each cycle, confirming with raw OHLCV candles and technical indicators before opening a full-size position.',
        prompt_sections: undefined,
      }
      const created = await api.createStrategy({
        name: 'NOFX Auto Strategy',
        description: t('strategyStudio.createStrategyDesc', language),
        config: defaultConfig,
      })
      await loadStrategies(created.id)
      setHasChanges(false)
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : 'Failed to create strategy'
      )
    }
  }

  const saveStrategy = async (
    activateAfter = false,
    overrideConfig?: StrategyConfig,
    successMessage?: string
  ) => {
    if (!token || !selectedStrategy || (!editingConfig && !overrideConfig))
      return
    setSaving(true)
    try {
      const config = simplifyConfig(overrideConfig || editingConfig)
      config.language = language as 'zh' | 'en'
      const response = await fetch(
        `${API_BASE}/api/strategies/${selectedStrategy.id}`,
        {
          method: 'PUT',
          headers: {
            'Content-Type': 'application/json',
            Authorization: `Bearer ${token}`,
          },
          body: JSON.stringify({
            name: selectedStrategy.name,
            description: selectedStrategy.description,
            config,
            is_public: selectedStrategy.is_public,
            config_visible: selectedStrategy.config_visible,
          }),
        }
      )
      if (!response.ok) throw new Error('Failed to save strategy')
      if (activateAfter) {
        await api.activateStrategy(selectedStrategy.id)
      }
      setHasChanges(false)
      notify.success(
        successMessage ||
          (activateAfter
            ? t('strategyStudio.strategySavedAndActivated', language)
            : t('strategyStudio.strategySaved', language))
      )
      await loadStrategies(selectedStrategy.id)
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : 'Failed to save strategy'
      )
    } finally {
      setSaving(false)
    }
  }

  const buildAutopilotConfig = (): StrategyConfig => {
    const base = simplifyConfig(editingConfig)
    base.language = language as 'zh' | 'en'
    base.ai_config = {
      ...base.ai_config!,
      coin_source: defaultCoinSource({
        ...base.ai_config?.coin_source,
        static_coins: [],
        hyper_rank_category: 'all',
        source_type: 'hyper_main',
        hyper_main_limit: 10,
      }),
      indicators: defaultIndicators({
        ...base.ai_config?.indicators,
        klines: {
          primary_timeframe: '15m',
          primary_count: 30,
          enable_multi_timeframe: false,
          selected_timeframes: ['15m'],
        },
      }),
      risk_control: defaultRisk({
        ...base.ai_config?.risk_control,
        max_positions: 2,
        btc_eth_max_leverage: 10,
        altcoin_max_leverage: 10,
        btc_eth_max_position_value_ratio: 10,
        altcoin_max_position_value_ratio: 10,
        max_margin_usage: 1.0,
        min_confidence: 78,
        min_risk_reward_ratio: 3,
      }),
      custom_prompt:
        'Run NOFX Autopilot: use the top Hyperliquid pairs by 24h volume as the candidate universe, confirm timing with raw OHLCV candles and technical indicators, and only open full-size 10x positions when the setup is strong enough.',
      prompt_sections: undefined,
    }
    return base
  }

  const resolveOneClickModel = async () => {
    const models = await api.getModelConfigs()
    const model = pickTradingModel(models)
    if (!model) {
      throw new Error(
        'No enabled AI model is ready. Add and enable an AI model in Settings first.'
      )
    }

    return model
  }

  const resolveOneClickExchange = async () => {
    const exchanges = await api.getExchangeConfigs()
    const exchange = pickTradingExchange(exchanges)
    if (exchange) return exchange

    const hyperliquid = exchanges.find(isHyperliquidExchange)
    if (!hyperliquid) {
      throw new Error(
        'No Hyperliquid account is ready. Connect Hyperliquid and authorize the NOFX agent first.'
      )
    }
    if (!hyperliquid.enabled) {
      throw new Error('The Hyperliquid account is disabled. Enable it first.')
    }
    if (!modelHasExchangeKey(hyperliquid)) {
      throw new Error(
        'The Hyperliquid agent key is missing. Reconnect Hyperliquid and save the agent wallet.'
      )
    }
    if (!hyperliquid.hyperliquidBuilderApproved) {
      throw new Error(
        'Hyperliquid builder authorization is not complete. Finish wallet authorization first.'
      )
    }
    if (!hyperliquidWalletAddress(hyperliquid).trim()) {
      throw new Error(
        'The Hyperliquid wallet address is missing. Reconnect Hyperliquid first.'
      )
    }

    throw new Error(
      'No ready Hyperliquid account found. Check the wallet authorization.'
    )
  }

  const startAutopilotAgent = async () => {
    if (!selectedStrategy) return
    const config = buildAutopilotConfig()
    const traderName = 'NOFX Autopilot'

    setSaving(true)
    try {
      setEditingConfig(config)
      setHasChanges(true)

      await api.updateStrategy(selectedStrategy.id, {
        name: selectedStrategy.name,
        description:
          selectedStrategy.description ||
          'Autonomous market selection powered by top-volume Hyperliquid pairs and raw candles.',
        config,
      })
      await api.activateStrategy(selectedStrategy.id)

      const [model, exchange] = await Promise.all([
        resolveOneClickModel(),
        resolveOneClickExchange(),
      ])

      const traderRequest = {
        name: traderName,
        ai_model_id: model.id,
        exchange_id: exchange.id,
        strategy_id: selectedStrategy.id,
        scan_interval_minutes: 15,
        is_cross_margin: true,
        show_in_competition: true,
      }

      const existingTraders = await api.getTraders(true)
      const existingAutopilot = existingTraders.find(
        (trader) => trader.trader_name === traderName
      )
      const autopilot = existingAutopilot
        ? await api.updateTrader(existingAutopilot.trader_id, traderRequest)
        : await api.createTrader(traderRequest)

      if (autopilot.startup_warning) {
        notify.warning(autopilot.startup_warning)
      }

      if (!autopilot.is_running) {
        await api.startTrader(autopilot.trader_id)
      }
      notify.success(`${traderName} started`)
      setHasChanges(false)
      await loadStrategies(selectedStrategy.id)
      navigate(buildDashboardPath(autopilot.trader_id))
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : 'Failed to launch NOFX Autopilot'
      )
    } finally {
      setSaving(false)
    }
  }

  const activateStrategy = async () => {
    if (!selectedStrategy) return
    try {
      await api.activateStrategy(selectedStrategy.id)
      notify.success(t('strategyStudio.strategyActivated', language))
      await loadStrategies(selectedStrategy.id)
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : 'Failed to activate strategy'
      )
    }
  }

  const deleteStrategy = async () => {
    if (!selectedStrategy || selectedStrategy.is_active) return
    const ok = await confirmToast(
      t('strategyStudio.confirmDeleteStrategy', language),
      {
        title: t('strategyStudio.confirmDelete', language),
        okText: t('strategyStudio.delete', language),
        cancelText: t('strategyStudio.cancel', language),
      }
    )
    if (!ok) return
    try {
      await api.deleteStrategy(selectedStrategy.id)
      notify.success(t('strategyStudio.strategyDeleted', language))
      await loadStrategies()
    } catch (err) {
      notify.error(
        err instanceof Error ? err.message : 'Failed to delete strategy'
      )
    }
  }

  const toggleSymbol = (symbol: string) => {
    const normalized = normalizeSymbol(symbol)
    const next = selectedSet.has(normalized)
      ? selectedSymbols.filter((item) => normalizeSymbol(item) !== normalized)
      : [...selectedSymbols, symbol].slice(0, 10)
    const nextLimit =
      next.length > 0
        ? Math.min(next.length, 10)
        : Math.min(Math.max(coinSource?.hyper_main_limit || 5, 5), 10)
    patchCoinSource({
      static_coins: next,
      hyper_main_limit: nextLimit,
    })
  }

  const setTimeframe = (timeframe: string) => {
    patchIndicators({
      klines: {
        primary_timeframe: timeframe,
        primary_count: indicators?.klines.primary_count || 30,
        enable_multi_timeframe: false,
        selected_timeframes: [timeframe],
      },
    })
  }

  const setBarCount = (count: number) => {
    patchIndicators({
      klines: {
        primary_timeframe: indicators?.klines.primary_timeframe || '15m',
        primary_count: count,
        enable_multi_timeframe: false,
        selected_timeframes: [indicators?.klines.primary_timeframe || '15m'],
      },
    })
  }

  const setLeverage = (leverage: number) => {
    patchRisk({
      btc_eth_max_leverage: leverage,
      altcoin_max_leverage: leverage,
    })
  }

  const applyProfile = (profile: (typeof profileOptions)[number]) => {
    setEditingConfig((prev) => {
      const base = simplifyConfig(prev)
      const currentAI = base.ai_config!
      return {
        ...base,
        language: language as 'zh' | 'en',
        ai_config: {
          ...currentAI,
          coin_source: defaultCoinSource({
            ...currentAI.coin_source,
            hyper_main_limit: profile.topN,
          }),
          indicators: defaultIndicators({
            ...currentAI.indicators,
            klines: {
              primary_timeframe: profile.timeframe,
              primary_count: profile.bars,
              enable_multi_timeframe: false,
              selected_timeframes: [profile.timeframe],
            },
          }),
          risk_control: defaultRisk({
            ...currentAI.risk_control,
            max_positions: profile.maxPositions,
            btc_eth_max_leverage: profile.leverage,
            altcoin_max_leverage: profile.leverage,
            max_margin_usage: profile.margin,
            min_confidence: profile.confidence,
          }),
          custom_prompt: pick(language, profile.promptZh, profile.promptEn, profile.promptId),
          prompt_sections: undefined,
        },
      }
    })
    setHasChanges(true)
  }

  if (loading) {
    return (
      <div className="flex min-h-[70vh] items-center justify-center">
        <Loader2 className="h-7 w-7 animate-spin text-nofx-gold" />
      </div>
    )
  }

  return (
    <DeepVoidBackground className="min-h-[calc(100vh-64px)] bg-nofx-bg">
      <div className="border-b border-[rgba(26,24,19,0.14)] bg-nofx-bg/75 px-5 py-4 backdrop-blur">
        <div className="flex items-center justify-between gap-4">
          <div>
            <h1 className="text-xl font-semibold text-nofx-text">
              {t('strategyStudio.title', language)}
            </h1>
            <p className="mt-1 text-sm text-nofx-text-muted">
              {t('strategyStudio.subtitle', language)}
            </p>
          </div>
          <button
            type="button"
            onClick={startAutopilotAgent}
            disabled={saving || !selectedStrategy}
            className="inline-flex items-center gap-2 rounded-lg bg-nofx-gold px-4 py-2 text-sm font-semibold text-nofx-bg hover:bg-nofx-gold-highlight"
          >
            {saving ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <Bot className="h-4 w-4" />
            )}
            {t('strategyStudio.launchAutopilot', language)}
          </button>
        </div>
      </div>

      <div className="grid min-h-[calc(100vh-137px)] grid-cols-1 md:grid-cols-[260px_1fr]">
        <aside className="border-r border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper p-3">
          <div className="mb-2 px-2 text-xs font-medium uppercase tracking-wide text-nofx-text-muted">
            {t('strategyStudio.myStrategies', language)}
          </div>
          <div className="space-y-2">
            {strategies.map((strategy) => (
              <button
                key={strategy.id}
                type="button"
                onClick={() => {
                  setSelectedStrategy(strategy)
                  setEditingConfig(simplifyConfig(strategy.config))
                  setHasChanges(false)
                }}
                className={`w-full rounded-lg border px-3 py-3 text-left transition ${
                  selectedStrategy?.id === strategy.id
                    ? 'border-nofx-gold bg-nofx-gold/10'
                    : 'border-[rgba(26,24,19,0.14)] bg-nofx-bg-lighter hover:border-[rgba(26,24,19,0.24)]'
                }`}
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="line-clamp-2 text-sm font-medium text-nofx-text">
                    {strategy.name}
                  </span>
                  {strategy.is_active ? (
                    <span className="rounded bg-nofx-success/15 px-1.5 py-0.5 text-[10px] text-nofx-success">
                      {t('strategyStudio.active', language)}
                    </span>
                  ) : null}
                </div>
                {strategy.description ? (
                  <div className="mt-1 line-clamp-2 text-xs text-nofx-text-muted">
                    {strategy.description}
                  </div>
                ) : null}
              </button>
            ))}
          </div>
        </aside>

        <main className="overflow-y-auto p-5">
          {selectedStrategy && aiConfig && coinSource && indicators && risk ? (
            <div className="mx-auto max-w-7xl space-y-4">
              <section className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-lighter p-4">
                <div className="flex flex-wrap items-start justify-between gap-4">
                  <div className="min-w-0 flex-1">
                    <input
                      value={selectedStrategy.name}
                      onChange={(event) => {
                        setSelectedStrategy({
                          ...selectedStrategy,
                          name: event.target.value,
                        })
                        setHasChanges(true)
                      }}
                      className="w-full bg-transparent text-lg font-semibold text-nofx-text outline-none"
                    />
                    <input
                      value={selectedStrategy.description || ''}
                      onChange={(event) => {
                        setSelectedStrategy({
                          ...selectedStrategy,
                          description: event.target.value,
                        })
                        setHasChanges(true)
                      }}
                      placeholder={t('strategyStudio.oneLineStrategyNote', language)}
                      className="mt-1 w-full bg-transparent text-sm text-nofx-text-muted outline-none placeholder:text-nofx-text-muted/50"
                    />
                    {hasChanges ? (
                      <div className="mt-2 text-xs text-nofx-gold">
                        {t('strategyStudio.unsavedChanges', language)}
                      </div>
                    ) : null}
                  </div>
                  <div className="flex flex-wrap gap-2">
                    <button
                      type="button"
                      onClick={() => saveStrategy(true)}
                      disabled={saving}
                      className="inline-flex items-center gap-2 rounded-lg bg-nofx-success px-3 py-2 text-sm font-semibold text-nofx-bg disabled:cursor-not-allowed disabled:opacity-45"
                    >
                      {saving ? (
                        <Loader2 className="h-4 w-4 animate-spin" />
                      ) : (
                        <Check className="h-4 w-4" />
                      )}
                      {t('strategyStudio.saveAndUse', language)}
                    </button>
                    <button
                      type="button"
                      onClick={() => saveStrategy()}
                      disabled={saving || !hasChanges}
                      className="inline-flex items-center gap-2 rounded-lg bg-nofx-gold px-3 py-2 text-sm font-semibold text-nofx-bg disabled:cursor-not-allowed disabled:opacity-45"
                    >
                      {saving ? (
                        <Loader2 className="h-4 w-4 animate-spin" />
                      ) : (
                        <Save className="h-4 w-4" />
                      )}
                      {t('strategyStudio.save', language)}
                    </button>
                    {!selectedStrategy.is_active ? (
                      <button
                        type="button"
                        onClick={activateStrategy}
                        className="inline-flex items-center gap-2 rounded-lg border border-nofx-success/30 bg-nofx-success/10 px-3 py-2 text-sm text-nofx-success hover:bg-nofx-success/15"
                      >
                        <Check className="h-4 w-4" />
                        {t('strategyStudio.activateOnly', language)}
                      </button>
                    ) : null}
                    {!selectedStrategy.is_active ? (
                      <button
                        type="button"
                        onClick={deleteStrategy}
                        className="inline-flex items-center gap-2 rounded-lg border border-nofx-danger/25 bg-nofx-danger/10 px-3 py-2 text-sm text-nofx-danger hover:bg-nofx-danger/15"
                      >
                        <Trash2 className="h-4 w-4" />
                        {t('strategyStudio.delete', language)}
                      </button>
                    ) : null}
                  </div>
                </div>
              </section>

              <section className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-lighter p-4">
                <div className="mb-4 rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper p-3">
                  <div className="text-xs font-semibold text-nofx-text">
                    {t('strategyStudio.coinSource', language)}
                  </div>
                  <div className="mt-2 flex gap-2">
                    <button
                      type="button"
                      onClick={() => patchCoinSource({ source_type: 'hyper_main' })}
                      className={`rounded-lg border px-3 py-1.5 text-xs transition ${
                        sourceType === 'hyper_main'
                          ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                          : 'border-[rgba(26,24,19,0.14)] text-nofx-text-muted hover:text-nofx-text'
                      }`}
                    >
                      {t('strategyStudio.autoTopVolume', language)}
                    </button>
                    <button
                      type="button"
                      onClick={() => patchCoinSource({ source_type: 'static' })}
                      className={`rounded-lg border px-3 py-1.5 text-xs transition ${
                        sourceType === 'static'
                          ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                          : 'border-[rgba(26,24,19,0.14)] text-nofx-text-muted hover:text-nofx-text'
                      }`}
                    >
                      {t('strategyStudio.staticSymbols', language)}
                    </button>
                  </div>
                  {sourceType === 'static' ? (
                    <div className="mt-3">
                      <input
                        key={selectedStrategy?.id || 'new'}
                        type="text"
                        defaultValue={selectedSymbols.join(', ')}
                        onChange={(e) => {
                          const coins = e.target.value
                            .split(/[,\s]+/)
                            .map((s) => s.trim().toUpperCase())
                            .filter(Boolean)
                            .slice(0, 10)
                          patchCoinSource({ source_type: 'static', static_coins: coins })
                        }}
                        placeholder="BTCUSDT, ETHUSDT"
                        className="w-full rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-lighter px-3 py-2 text-sm text-nofx-text placeholder-nofx-text-muted focus:outline-none focus:border-nofx-gold/60"
                      />
                      <div className="mt-1 text-xs text-nofx-text-muted">
                        {t('strategyStudio.staticSymbolsHint', language)}
                      </div>
                    </div>
                  ) : (
                    <div className="mt-3 flex flex-wrap items-center gap-3">
                      <span className="text-xs text-nofx-text-muted">
                        {t('strategyStudio.autoTopVolumeHint', language, {
                          limit: coinSource.hyper_main_limit || 10,
                        })}
                      </span>
                      <select
                        value={coinSource.hyper_main_limit || 10}
                        onChange={(event) =>
                          patchCoinSource({
                            hyper_main_limit: Math.max(Number(event.target.value), 5),
                          })
                        }
                        className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                      >
                        {topNOptions.map((value) => (
                          <option key={value} value={value}>
                            Top {value}
                          </option>
                        ))}
                      </select>
                    </div>
                  )}
                </div>

                {sourceType === 'static' ? (
                  <>
                    <div className="mb-4 flex flex-wrap items-center justify-between gap-3">
                      <div>
                        <div className="flex items-center gap-2 text-sm font-semibold text-nofx-text">
                          <Sparkles className="h-4 w-4 text-nofx-gold" />
                          {t('strategyStudio.symbolPool', language)}
                        </div>
                        <div className="mt-1 text-xs text-nofx-text-muted">
                          {t('strategyStudio.symbolPoolHint', language)}
                        </div>
                      </div>
                      <button
                        type="button"
                        onClick={() => {
                          void loadSymbols()
                        }}
                        disabled={symbolsLoading}
                        className="inline-flex items-center gap-2 rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper px-3 py-2 text-xs text-nofx-text-muted hover:text-nofx-text disabled:opacity-50"
                      >
                        <RefreshCw
                          className={`h-3.5 w-3.5 ${symbolsLoading ? 'animate-spin' : ''}`}
                        />
                        {t('strategyStudio.refresh', language)}
                      </button>
                    </div>

                    {symbolsError ? (
                      <div className="mb-4 rounded-lg border border-nofx-gold/20 bg-nofx-gold/10 px-3 py-2 text-xs text-nofx-gold">
                        {symbolsError}
                      </div>
                    ) : null}

                    <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
                      {visibleSymbols.map((item) => {
                        const symbol = normalizeSymbol(item.symbol)
                        const selected = selectedSet.has(symbol)
                        return (
                          <button
                            key={`${item.exchange}-${symbol}`}
                            type="button"
                            onClick={() => toggleSymbol(symbol)}
                            className={`rounded-lg border p-3 text-left transition ${
                              selected
                                ? 'border-nofx-gold bg-nofx-gold/10'
                                : 'border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper hover:border-[rgba(26,24,19,0.24)]'
                            }`}
                          >
                            <div className="flex items-center justify-between gap-2">
                              <span className="font-mono text-sm font-semibold text-nofx-text">
                                {symbol}
                              </span>
                              <span className="text-[10px] text-nofx-text-muted">
                                {formatChange(item.change_24h_pct)}
                              </span>
                            </div>
                            <div className="mt-2 flex items-center justify-between gap-2 text-[11px] text-nofx-text-muted">
                              <span>{item.category || 'TradeFi'}</span>
                              <span>
                                {item.mark_price
                                  ? `$${item.mark_price.toFixed(2)}`
                                  : 'ready'}
                              </span>
                            </div>
                          </button>
                        )
                      })}
                    </div>

                    {visibleSymbols.length === 0 && !symbolsLoading ? (
                      <div className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper px-3 py-3 text-sm text-nofx-text-muted">
                        {t('strategyStudio.noMarketsAvailable', language)}
                      </div>
                    ) : null}
                  </>
                ) : null}
              </section>

              <section className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-lighter p-4">
                <div className="mb-3 flex items-center gap-2 text-sm font-semibold text-nofx-text">
                  <Sparkles className="h-4 w-4 text-nofx-gold" />
                  {t('strategyStudio.decisionEngine', language)}
                </div>

                {/* Agent mode. The warning is not decoration: enabling this
                    hands the model tools that place real orders. */}
                <label className="flex cursor-pointer items-start gap-3 rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper p-3">
                  <input
                    type="checkbox"
                    checked={Boolean(aiConfig?.agent_mode)}
                    onChange={(event) => patchAI({ agent_mode: event.target.checked })}
                    className="mt-0.5 h-4 w-4 accent-nofx-gold"
                  />
                  <span className="min-w-0">
                    <span className="block text-sm text-nofx-text">
                      {t('strategyStudio.agentMode', language)}
                    </span>
                    <span className="mt-1 block text-xs text-nofx-text-muted">
                      {t('strategyStudio.agentModeHint', language)}
                    </span>
                  </span>
                </label>

                {/* Learning */}
                <label className="mt-3 flex cursor-pointer items-start gap-3 rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper p-3">
                  <input
                    type="checkbox"
                    checked={Boolean(aiConfig?.learning?.enabled)}
                    onChange={(event) =>
                      patchAI({
                        learning: {
                          ...(aiConfig?.learning || {}),
                          enabled: event.target.checked,
                        },
                      })
                    }
                    className="mt-0.5 h-4 w-4 accent-nofx-gold"
                  />
                  <span className="min-w-0">
                    <span className="block text-sm text-nofx-text">
                      {t('strategyStudio.learningMode', language)}
                    </span>
                    <span className="mt-1 block text-xs text-nofx-text-muted">
                      {t('strategyStudio.learningModeHint', language)}
                    </span>
                  </span>
                </label>

                {aiConfig?.learning?.enabled ? (
                  <div className="mt-3 flex flex-wrap items-center gap-4 rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper p-3">
                    <label className="flex items-center gap-2 text-xs text-nofx-text-muted">
                      {t('strategyStudio.maxLessons', language)}
                      <select
                        value={aiConfig?.learning?.max_lessons || 8}
                        onChange={(event) =>
                          patchAI({
                            learning: {
                              ...(aiConfig?.learning || { enabled: true }),
                              max_lessons: Number(event.target.value),
                            },
                          })
                        }
                        className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg px-2 py-1 text-sm text-nofx-text"
                      >
                        {[4, 6, 8, 12, 16, 20].map((value) => (
                          <option key={value} value={value}>
                            {value}
                          </option>
                        ))}
                      </select>
                    </label>
                    <label className="flex items-center gap-2 text-xs text-nofx-text-muted">
                      {t('strategyStudio.lessonBudget', language)}
                      <select
                        value={aiConfig?.learning?.max_chars || 1200}
                        onChange={(event) =>
                          patchAI({
                            learning: {
                              ...(aiConfig?.learning || { enabled: true }),
                              max_chars: Number(event.target.value),
                            },
                          })
                        }
                        className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg px-2 py-1 text-sm text-nofx-text"
                      >
                        {[600, 1200, 2000, 4000].map((value) => (
                          <option key={value} value={value}>
                            ~{Math.round(value / 4)} tokens
                          </option>
                        ))}
                      </select>
                    </label>
                    <span className="text-xs text-nofx-text-muted">
                      {t('strategyStudio.lessonBudgetHint', language)}
                    </span>
                  </div>
                ) : null}

                {aiConfig?.learning?.enabled ? (
                  <label className="mt-3 flex cursor-pointer items-start gap-3 rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper p-3">
                    <input
                      type="checkbox"
                      checked={Boolean(aiConfig?.learning?.allow_proposals)}
                      onChange={(event) =>
                        patchAI({
                          learning: {
                            ...(aiConfig?.learning || { enabled: true }),
                            allow_proposals: event.target.checked,
                          },
                        })
                      }
                      className="mt-0.5 h-4 w-4 accent-nofx-gold"
                    />
                    <span className="min-w-0">
                      <span className="block text-sm text-nofx-text">
                        {t('strategyStudio.allowProposals', language)}
                      </span>
                      <span className="mt-1 block text-xs text-nofx-text-muted">
                        {t('strategyStudio.allowProposalsHint', language)}
                      </span>
                    </span>
                  </label>
                ) : null}
              </section>

              <details className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-deeper p-4">
                <summary className="cursor-pointer text-sm font-semibold text-nofx-text">
                  {t('strategyStudio.advancedSettings', language)}
                </summary>
                <div className="mt-4 rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-lighter p-4">
                  <div className="mb-3 text-sm font-semibold text-nofx-text">
                    {t('strategyStudio.tradingStyle', language)}
                  </div>
                  <div className="flex flex-wrap gap-2">
                    {profileOptions.map((profile) => (
                      <button
                        key={profile.value}
                        type="button"
                        onClick={() => applyProfile(profile)}
                        className={`rounded-lg border px-3 py-2 text-sm transition ${
                          activeProfile === profile.value
                            ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                            : 'border-[rgba(26,24,19,0.14)] text-nofx-text-muted hover:text-nofx-text'
                        }`}
                      >
                        {pick(language, profile.zh, profile.en, profile.id)}
                      </button>
                    ))}
                  </div>
                </div>
                <div className="mt-4 grid gap-4 lg:grid-cols-2">
                  <div className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-lighter p-4">
                    <div className="mb-4 flex items-center gap-2 text-sm font-semibold text-nofx-text">
                      <Sparkles className="h-4 w-4 text-nofx-gold" />
                      {t('strategyStudio.rawCandles', language)}
                    </div>
                    <div className="space-y-4">
                      <div>
                        <div className="mb-2 text-xs text-nofx-text-muted">
                          {t('strategyStudio.timeframe', language)}
                        </div>
                        <div className="flex flex-wrap gap-2">
                          {timeframeOptions.map((timeframe) => (
                            <button
                              key={timeframe}
                              type="button"
                              onClick={() => setTimeframe(timeframe)}
                              className={`rounded-lg border px-3 py-2 text-sm ${
                                indicators.klines.primary_timeframe ===
                                timeframe
                                  ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                                  : 'border-[rgba(26,24,19,0.14)] text-nofx-text-muted hover:text-nofx-text'
                              }`}
                            >
                              {timeframe}
                            </button>
                          ))}
                        </div>
                      </div>
                      <div>
                        <div className="mb-2 text-xs text-nofx-text-muted">
                          {t('strategyStudio.bars', language)}
                        </div>
                        <div className="flex flex-wrap gap-2">
                          {barCountOptions.map((count) => (
                            <button
                              key={count}
                              type="button"
                              onClick={() => setBarCount(count)}
                              className={`rounded-lg border px-3 py-2 text-sm ${
                                indicators.klines.primary_count === count
                                  ? 'border-nofx-gold bg-nofx-gold/10 text-nofx-gold'
                                  : 'border-[rgba(26,24,19,0.14)] text-nofx-text-muted hover:text-nofx-text'
                              }`}
                            >
                              {count}
                            </button>
                          ))}
                        </div>
                      </div>
                    </div>
                  </div>

                  <div className="rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-lighter p-4">
                    <div className="mb-4 flex items-center gap-2 text-sm font-semibold text-nofx-text">
                      <Shield className="h-4 w-4 text-nofx-success" />
                      {t('strategyStudio.tradingParameters', language)}
                    </div>
                    <div className="grid gap-4 sm:grid-cols-3">
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {t('strategyStudio.maxPositions', language)}
                        </span>
                        <select
                          value={risk.max_positions}
                          onChange={(event) =>
                            patchRisk({
                              max_positions: Number(event.target.value),
                            })
                          }
                          className="w-full rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        >
                          {[1, 2, 3, 4, 5].map((value) => (
                            <option key={value} value={value}>
                              {value}
                            </option>
                          ))}
                        </select>
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {t('strategyStudio.leverage', language)}
                        </span>
                        <select
                          value={risk.altcoin_max_leverage}
                          onChange={(event) =>
                            setLeverage(Number(event.target.value))
                          }
                          className="w-full rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        >
                          {[1, 2, 3, 5, 8, 10].map((value) => (
                            <option key={value} value={value}>
                              {value}x
                            </option>
                          ))}
                        </select>
                      </label>
                      <label className="space-y-2">
                        <span className="text-xs text-nofx-text-muted">
                          {t('strategyStudio.entryConfidence', language)}
                        </span>
                        <select
                          value={risk.min_confidence}
                          onChange={(event) =>
                            patchRisk({
                              min_confidence: Number(event.target.value),
                            })
                          }
                          className="w-full rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text"
                        >
                          {confidenceOptions.map((value) => (
                            <option key={value} value={value}>
                              {value}%
                            </option>
                          ))}
                        </select>
                      </label>
                    </div>
                  </div>
                </div>

                <div className="mt-4 rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg-lighter p-4">
                  <div className="mb-2 text-sm font-semibold text-nofx-text">
                    {t('strategyStudio.strategyNote', language)}
                  </div>
                  <textarea
                    value={aiConfig.custom_prompt || ''}
                    onChange={(event) =>
                      patchAI({ custom_prompt: event.target.value })
                    }
                    placeholder={t('strategyStudio.strategyNotePlaceholder', language)}
                    className="h-28 w-full resize-none rounded-lg border border-[rgba(26,24,19,0.14)] bg-nofx-bg px-3 py-2 text-sm text-nofx-text outline-none placeholder:text-nofx-text-muted/50"
                  />
                </div>
              </details>
            </div>
          ) : (
            <div className="flex h-full items-center justify-center">
              <button
                type="button"
                onClick={createStrategy}
                className="inline-flex items-center gap-2 rounded-lg bg-nofx-gold px-4 py-2 text-sm font-semibold text-nofx-bg hover:bg-nofx-gold-highlight"
              >
                <Plus className="h-4 w-4" />
                {t('strategyStudio.initializeAutopilot', language)}
              </button>
            </div>
          )}
        </main>
      </div>
    </DeepVoidBackground>
  )
}

export default StrategyStudioPage
