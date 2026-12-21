// The gateway's client protocol (internal/gateway/protocol.go). Money is in
// cents and multipliers in hundredths (250 = 2.50x), as on the server.

export type Phase = 'betting' | 'running' | 'ended';
export type BetStatus = 'active' | 'cashed_out' | 'lost' | 'refunded';

export interface ClientBet {
  id: string;
  round: number;
  amount: number;
  auto_cashout?: number;
  status: BetStatus;
  cashout?: number;
  payout?: number;
  reason?: string;
}

export type Scheme = 'salted' | 'client_seeds';

export interface ClientSeed {
  player: string; // masked: first and last characters only
  seed: string;
}

export interface RoundResult {
  round: number;
  crash: number;
  seed: string;
  scheme: Scheme;
  client_seeds?: ClientSeed[];
}

export interface Limits {
  min_bet: number;
  max_bet: number;
  max_multiplier: number;
  max_profit: number;
  edge_bp: number;
  salt: string;
  scheme: Scheme;
}

export interface StateMsg {
  type: 'hello' | 'state';
  user: string;
  server_time: number;
  synced: boolean;
  round?: number;
  phase?: Phase;
  seed_hash?: string;
  betting_ends?: number;
  started_at?: number;
  k?: number;
  players: number;
  wagered: number;
  cashed_out: number;
  paid: number;
  your_bet?: ClientBet;
  history: RoundResult[];
  limits?: Limits;
}

export interface FeedItem {
  user: string;
  amount: number;
  cashout?: number;
  payout?: number;
}

export interface Standing {
  user: string;
  balance: number;
  rank: number;
}

export interface ErrorBody {
  code: string;
  message: string;
}

export type ServerMsg =
  | StateMsg
  | { type: 'round_opened'; round: number; betting_ends: number; seed_hash: string }
  | { type: 'round_started'; round: number; started_at: number; k: number }
  | ({ type: 'round_ended'; end: number } & RoundResult)
  | { type: 'round_aborted'; round: number }
  | { type: 'bets' | 'cashouts'; round: number; count: number; total: number; recent: FeedItem[] | null }
  | { type: 'bet_update'; bet: ClientBet }
  | { type: 'result'; id: string; ok: boolean; bet?: ClientBet; error?: ErrorBody }
  | { type: 'balance'; balance: number; version: number }
  | { type: 'leaderboard'; players: number; top: Standing[] | null; you?: Standing }
  | { type: 'time'; client: number; server: number }
  | { type: 'error'; error: ErrorBody };

export type ClientMsg =
  | { type: 'bet'; id: string; amount: number; auto_cashout?: number; client_seed?: string }
  | { type: 'cashout'; id: string; bet: string }
  | { type: 'time'; t: number };
