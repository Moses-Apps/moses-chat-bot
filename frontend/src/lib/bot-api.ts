// Typed wrappers around the moses-chat-bot backend (SPEC.md §4, §7).

import api, { asList } from './api';

export interface CreateLinkCodeRequest {
  /**
   * The Moses API key the person created themselves in Moses (Settings, API
   * keys, profile moses-manager-full) and pasted. The backend checks it against
   * Moses and stores it encrypted; it is never kept in the browser.
   */
  apiKey: string;
  /** Seconds the 6-digit code remains valid. Server caps at 300s. */
  expiresInSeconds: number;
}

export interface CreateLinkCodeResponse {
  /** 6-digit code shown to the user; opaque to the frontend. */
  code: string;
  /** ISO-8601 timestamp when this code expires. */
  expiresAt: string;
  /** False when the bot could not check how much the key can do. */
  profileChecked: boolean;
}

/**
 * pending: nobody claimed the code yet. claimed: a chat account did and the Moses
 * user must recognise it. waiting: Moses confirmed, the chat account's own yes is
 * still missing. completed / expired as named.
 */
export type LinkCodeStatus = 'pending' | 'claimed' | 'waiting' | 'completed' | 'expired';

/** The chat account that claimed a code. */
export interface LinkClaim {
  provider: string;
  providerUserId: string;
  providerName: string;
}

export interface PollLinkCodeResponse {
  status: LinkCodeStatus;
  /** Present only when status === 'completed'. */
  linkId?: string;
  /** Present when a chat account claimed the code. */
  claim?: LinkClaim;
}

export interface Link {
  id: string;
  provider: string;
  providerUserId: string;
  providerDisplayName?: string;
  isActive: boolean;
  createdAt: string;
  lastUsedAt?: string | null;
  deactivatedAt?: string | null;
  deactivationReason?: string | null;
}

export interface Message {
  id: string;
  linkId: string;
  direction: 'in' | 'out';
  text: string;
  occurredAt: string;
  error?: string | null;
  metadata?: Record<string, unknown>;
}

/**
 * Per-tenant Telegram bot connection status (moses-chat-bot-qcq).
 *
 * `configured` is false until a tenant admin connects a bot via the in-app
 * wizard; `username` carries the real @username (without the @) when connected.
 */
export interface TelegramBotInfo {
  configured: boolean;
  username?: string;
}

/** Who is looking, from the identity the Moses gateway delivered to the backend. */
export interface Viewer {
  /** True when the viewer holds the app's admin role (may connect the Telegram bot). */
  isAdmin: boolean;
}

/** GET /session. The browser cannot ask the Moses API: it has no session on the apps origin. */
export async function getViewer(): Promise<Viewer> {
  const { data } = await api.get<{ isAdmin?: boolean }>('/session');
  return { isAdmin: Boolean(data.isAdmin) };
}

/** GET /provider/telegram/info — readable by any tenant member. */
export async function getTelegramInfo(): Promise<TelegramBotInfo> {
  const { data } = await api.get<TelegramBotInfo>('/provider/telegram/info');
  return data;
}

/**
 * POST /provider/telegram/connect — tenant-admin only. Hands the backend the
 * token a tenant admin obtained from @BotFather; the backend validates it,
 * registers the webhook, and returns the connected bot's @username.
 */
export async function connectTelegram(token: string): Promise<TelegramBotInfo> {
  const { data } = await api.post<TelegramBotInfo>('/provider/telegram/connect', { token });
  return data;
}

/** DELETE /provider/telegram/connect — tenant-admin only. */
export async function disconnectTelegram(): Promise<void> {
  await api.delete('/provider/telegram/connect');
}

/** Create a 6-digit linking code (SPEC.md §4 step 4). */
export async function createLinkCode(
  request: CreateLinkCodeRequest,
): Promise<CreateLinkCodeResponse> {
  const { data } = await api.post<CreateLinkCodeResponse>('/links/codes', request);
  return data;
}

/** Poll a link code's status until completion/expiry (SPEC.md §4 step 5/8). */
export async function pollLinkCode(code: string): Promise<PollLinkCodeResponse> {
  const { data } = await api.get<PollLinkCodeResponse>(
    `/links/codes/${encodeURIComponent(code)}`,
  );
  return data;
}

/** Confirm, as the Moses user, that the chat account which claimed the code is yours. */
export async function confirmLinkCode(code: string): Promise<PollLinkCodeResponse> {
  const { data } = await api.post<PollLinkCodeResponse>(`/links/codes/${encodeURIComponent(code)}/confirm`, {});
  return data;
}

/** Reject the claim: "that chat account is not mine". Drops the code. */
export async function rejectLinkCode(code: string): Promise<void> {
  await api.post(`/links/codes/${encodeURIComponent(code)}/reject`, {});
}

/** List the active links for the current user. */
export async function listLinks(): Promise<Link[]> {
  const { data } = await api.get<{ links: Link[] } | Link[]>('/links');
  return asList(Array.isArray(data) ? data : data.links);
}

/**
 * Recent relay history for a single link (last N turns).
 *
 * Served by the same `/messages` endpoint as the global search, scoped with
 * `link_id` — there is no `/links/:id/messages` route (it would collide with
 * `/links/codes/:code` in Go's ServeMux).
 */
export async function getLinkMessages(linkId: string, limit = 100): Promise<Message[]> {
  const { data } = await api.get<{ messages: Message[] } | Message[]>('/messages', {
    params: { link_id: linkId, limit },
  });
  return asList(Array.isArray(data) ? data : data.messages);
}

/** Soft-unlink (SPEC.md §12 /unlink). */
export async function deleteLink(linkId: string): Promise<void> {
  await api.delete(`/links/${encodeURIComponent(linkId)}`);
}

/** Filter set for the global messages search page. */
export interface SearchMessagesParams {
  /** Restrict to a single link. When omitted, returns messages across all of the user's links. */
  linkId?: string;
  /** 'in' (user → bot), 'out' (bot → user), or 'all'/undefined. */
  direction?: 'in' | 'out' | 'all';
  /** Free-text needle. Lower-cased substring match (client-side for v1). */
  q?: string;
  /** ISO date (YYYY-MM-DD). Inclusive lower bound on `occurredAt`. */
  dateFrom?: string;
  /** ISO date (YYYY-MM-DD). Inclusive upper bound on `occurredAt`. */
  dateTo?: string;
  /** Page size. Default 50. Server may cap. */
  limit?: number;
  /** Opaque cursor returned by a prior page. */
  cursor?: string;
}

export interface SearchMessagesResponse {
  messages: Message[];
  /** Present iff there's at least one more page server-side. */
  nextCursor?: string;
}

/**
 * Cross-link message search.
 *
 * The backend endpoint at `/api/v1/messages` accepts `link_id`, `limit`, and
 * `cursor` today; the remaining filters (direction, full-text, date range)
 * are applied client-side after fetch. This is a v1 simplification.
 *
 * TODO(server-side filters): a follow-up bead tracks moving direction/q/date
 * into the backend so we don't have to keep paging through irrelevant rows.
 * Search code comments for "server-side message search" or see beads.
 */
export async function searchMessages(
  params: SearchMessagesParams = {},
): Promise<SearchMessagesResponse> {
  const { linkId, limit = 50, cursor } = params;
  const query: Record<string, string | number> = { limit };
  if (linkId) query.link_id = linkId;
  if (cursor) query.cursor = cursor;
  const { data } = await api.get<SearchMessagesResponse | Message[]>(
    '/messages',
    { params: query },
  );
  // Accept both legacy bare-array and {messages, nextCursor?} envelopes.
  if (Array.isArray(data)) return { messages: asList(data) };
  return { messages: asList(data.messages), nextCursor: data.nextCursor };
}
