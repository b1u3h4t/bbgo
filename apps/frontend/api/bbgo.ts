import axios from 'axios';

const baseURL =
  process.env.NODE_ENV === 'development' ? 'http://localhost:8080' : '';

export function ping(cb) {
  return axios.get(baseURL + '/api/ping').then((response) => {
    cb(response.data);
  });
}

export function queryOutboundIP(cb) {
  return axios.get<any>(baseURL + '/api/outbound-ip').then((response) => {
    cb(response.data.outboundIP);
  });
}

export async function triggerSync() {
  return axios.post<any>(baseURL + '/api/environment/sync');
}

export enum SyncStatus {
  SyncNotStarted = 0,
  Syncing = 1,
  SyncDone = 2,
}

export async function querySyncStatus(): Promise<SyncStatus> {
  const resp = await axios.get<any>(baseURL + '/api/environment/syncing');
  return resp.data.syncing;
}

export function testDatabaseConnection(params, cb) {
  return axios.post(baseURL + '/api/setup/test-db', params).then((response) => {
    cb(response.data);
  });
}

export function configureDatabase(params, cb) {
  return axios
    .post(baseURL + '/api/setup/configure-db', params)
    .then((response) => {
      cb(response.data);
    });
}

export function saveConfig(cb) {
  return axios.post(baseURL + '/api/setup/save').then((response) => {
    cb(response.data);
  });
}

export function setupRestart(cb) {
  return axios.post(baseURL + '/api/setup/restart').then((response) => {
    cb(response.data);
  });
}

export function addSession(session, cb) {
  return axios.post(baseURL + '/api/sessions', session).then((response) => {
    cb(response.data || []);
  });
}

export function attachStrategyOn(session, strategyID, strategy, cb) {
  return axios
    .post(
      baseURL + `/api/setup/strategy/single/${strategyID}/session/${session}`,
      strategy
    )
    .then((response) => {
      cb(response.data);
    });
}

export function testSessionConnection(session, cb) {
  return axios
    .post(baseURL + '/api/sessions/test', session)
    .then((response) => {
      cb(response.data);
    });
}

export function queryStrategies(cb) {
  return axios.get<any>(baseURL + '/api/strategies/single').then((response) => {
    cb(response.data.strategies || []);
  });
}

export function querySessions(cb) {
  return axios.get<any>(baseURL + '/api/sessions', {}).then((response) => {
    cb(response.data.sessions || []);
  });
}

export function querySessionSymbols(sessionName, cb) {
  return axios
    .get<any>(baseURL + `/api/sessions/${sessionName}/symbols`, {})
    .then((response) => {
      cb(response.data?.symbols || []);
    });
}

export function queryTrades(params, cb) {
  axios
    .get<any>(baseURL + '/api/trades', { params: params })
    .then((response) => {
      cb(response.data.trades || []);
    });
}

export function queryClosedOrders(params, cb) {
  axios
    .get<any>(baseURL + '/api/orders/closed', { params: params })
    .then((response) => {
      cb(response.data.orders || []);
    });
}

export function queryAssets(cb) {
  axios.get<any>(baseURL + '/api/assets', {}).then((response) => {
    cb(response.data.assets || []);
  });
}

export function queryTradingVolume(params, cb) {
  axios
    .get<any>(baseURL + '/api/trading-volume', { params: params })
    .then((response) => {
      cb(response.data.tradingVolumes || []);
    });
}

export interface GridStrategy {
  id: string;
  instanceID: string;
  strategy: string;
  grid: {
    symbol: string;
  };
  stats: GridStats;
  status: string;
  startTime: number;
}

export interface GridStats {
  oneDayArbs: number;
  totalArbs: number;
  investment: number;
  totalProfits: number;
  gridProfits: number;
  floatingPNL: number;
  currentPrice: number;
  lowestPrice: number;
  highestPrice: number;
}

export async function queryStrategiesMetrics(): Promise<GridStrategy[]> {
  const response = await axios.get<{ data?: GridStrategy[] }>(
    baseURL + '/api/strategies',
  );
  return response.data?.data || [];
}

export async function queryAnalysisMargin(session = 'binance') {
  const response = await axios.get(baseURL + '/api/analysis/margin', {
    params: { session },
  });
  return response.data;
}

/** Binance USDT-M position brackets: MMR / cum / tier1 cap */
export async function queryAnalysisBrackets(session = 'binance') {
  const response = await axios.get(baseURL + '/api/analysis/brackets', {
    params: { session },
  });
  return response.data;
}

export async function queryAnalysisMarket(
  session = 'binance',
  symbols?: string,
) {
  const response = await axios.get(baseURL + '/api/analysis/market', {
    params: { session, symbols },
  });
  return response.data;
}

export async function queryAnalysisTrend(
  session = 'binance',
  params?: { top?: number; minQuoteVol?: number; bars?: number },
) {
  const response = await axios.get(baseURL + '/api/analysis/trend', {
    params: {
      session,
      top: params?.top ?? 25,
      minQuoteVol: params?.minQuoteVol ?? 50_000_000,
      bars: params?.bars ?? 1920,
    },
  });
  return response.data;
}

export async function queryAnalysisRegime(
  session = 'binance',
  params?: { symbol?: string },
) {
  const response = await axios.get(baseURL + '/api/analysis/regime', {
    params: {
      session,
      symbol: params?.symbol || 'BTCUSDT',
    },
  });
  return response.data;
}

export async function queryAnalysisProspec(
  session = 'binance',
  params?: { symbol?: string; scan?: boolean },
) {
  const response = await axios.get(baseURL + '/api/analysis/prospec', {
    params: {
      session,
      symbol: params?.symbol || 'BTCUSDT',
      scan: params?.scan === false ? '0' : '1',
    },
  });
  return response.data;
}

export async function queryAnalysisGridCalc(params: Record<string, string | number>) {
  const response = await axios.get(baseURL + '/api/analysis/grid-calc', {
    params,
  });
  return response.data;
}

export async function queryAnalysisTodayPnL(
  session = 'binance',
  period: 'today' | '7d' | '30d' | '90d' | '180d' = 'today',
) {
  const response = await axios.get(baseURL + '/api/analysis/pnl', {
    params: { session, period },
  });
  return response.data;
}

export async function queryAnalysisKlines(params: {
  symbol: string;
  interval?: string;
  limit?: number;
  session?: string;
}) {
  const response = await axios.get(baseURL + '/api/analysis/klines', {
    params: {
      session: params.session || 'binance',
      symbol: params.symbol,
      interval: params.interval || '1h',
      limit: params.limit || 72,
    },
  });
  return response.data;
}

export async function queryAnalysisCVD(params: {
  symbol: string;
  interval?: string;
  limit?: number;
  session?: string;
}) {
  const response = await axios.get(baseURL + '/api/analysis/cvd', {
    params: {
      session: params.session || 'binance',
      symbol: params.symbol,
      interval: params.interval || '1h',
      limit: params.limit || 72,
    },
  });
  return response.data;
}

export async function queryAnalysisOBI(params: {
  symbol: string;
  interval?: string;
  limit?: number;
  levels?: number;
  session?: string;
}) {
  const response = await axios.get(baseURL + '/api/analysis/obi', {
    params: {
      session: params.session || 'binance',
      symbol: params.symbol,
      interval: params.interval || '1h',
      limit: params.limit || 72,
      levels: params.levels || 10,
    },
  });
  return response.data;
}

export async function queryAnalysisAvgDown(params: {
  session?: string;
  symbol?: string;
  addIm?: number | string;
  addNotional?: number | string;
  addQty?: number | string;
  price?: number | string;
  leverage?: number | string;
  targetUtil?: number | string;
  reserveAvail?: number | string;
  maxUtil?: number | string;
} = {}) {
  const response = await axios.get(baseURL + '/api/analysis/avg-down', {
    params: {
      session: params.session || 'binance',
      ...params,
    },
  });
  return response.data;
}

/** Futures entry + deferred reduce-only TP/SL job (bracket daemon). */
export interface BracketJob {
  id: string;
  state: string;
  symbol: string;
  side: string;
  quantity: number | string;
  entryPrice?: number | string;
  tpPrice: number | string;
  slPrice: number | string;
  entryOrderID?: number;
  tpOrderID?: number;
  slOrderID?: number;
  executedQuantity?: number | string;
  lastError?: string;
  createdAt?: string;
  updatedAt?: string;
}

export async function queryBracketHealth(): Promise<{ ok: boolean; error?: string }> {
  try {
    const response = await axios.get(baseURL + '/api/brackets-health', {
      validateStatus: () => true,
    });
    if (response.status >= 200 && response.status < 300) {
      return { ok: true };
    }
    return {
      ok: false,
      error: response.data?.error || `HTTP ${response.status}`,
    };
  } catch (e: any) {
    return { ok: false, error: e?.message || String(e) };
  }
}

export async function queryBrackets(): Promise<BracketJob[]> {
  const response = await axios.get(baseURL + '/api/brackets');
  const data = response.data;
  return Array.isArray(data) ? data : [];
}

export async function createBracket(body: {
  symbol: string;
  side: string;
  quantity: string;
  price?: string;
  market?: boolean;
  tp: string;
  sl?: string;
}): Promise<BracketJob> {
  const response = await axios.post(baseURL + '/api/brackets', body);
  return response.data;
}

export async function cancelBracket(id: string): Promise<BracketJob> {
  const response = await axios.delete(baseURL + `/api/brackets/${id}`);
  return response.data;
}
