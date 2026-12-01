// LinkNew — honest, bot-aware linking flow (moses-chat-bot-qcq).
//
// Before anything else the page checks GET /provider/telegram/info:
//   - configured=false → an honest "no bot connected yet" card. A viewer who
//     holds the app's admin role gets a link to the in-app Connect wizard;
//     anyone else is told to ask an administrator. NO fabricated bot handle.
//   - configured=true  → pick provider → paste your Moses key → code → claim.
//
// Why the person pastes a key: this app runs on its own origin with no Moses
// session, and Moses mints API keys only for a signed-in person after a
// password confirmation, so the app cannot create one. The person creates it in
// Moses (Settings, API keys) and pastes it here; the BACKEND checks it with
// Moses and stores it encrypted.
//
// Security: the pasted key lives only in this component's input state, is sent
// once to the bot backend, and is cleared the moment that call resolves (or
// fails). It never enters Zustand, localStorage, logs or the DOM afterwards.

import { useCallback, useEffect, useState, type ReactElement } from 'react';
import { Link as RouterLink, useNavigate } from 'react-router-dom';

import BentoCard from '@/components/layout/BentoCard';
import ProviderPicker from '@/components/links/ProviderPicker';
import CodeDisplay from '@/components/links/CodeDisplay';
import CountdownTimer from '@/components/links/CountdownTimer';
import {
  createLinkCode,
  pollLinkCode,
  getTelegramInfo,
  getViewer,
  confirmLinkCode,
  rejectLinkCode,
  type LinkClaim,
} from '@/lib/bot-api';
import type { ApiError } from '@/lib/api';

const CODE_TTL_SECONDS = 60;
const POLL_INTERVAL_MS = 2000;

type Step =
  | 'loading'
  | 'not-connected'
  | 'pick'
  | 'key'
  | 'generating'
  | 'code'
  | 'expired'
  | 'success';

interface CodeState {
  code: string;
  expiresAt: string;
  profileChecked: boolean;
}

function toApiError(err: unknown): ApiError {
  if (err && typeof err === 'object' && 'status' in err && 'message' in err) {
    return err as ApiError;
  }
  return {
    status: 0,
    code: 'unknown',
    message: err instanceof Error ? err.message : 'Unknown error',
  };
}

export default function LinkNew(): ReactElement {
  const navigate = useNavigate();
  const [provider, setProvider] = useState<string>('telegram');
  const [step, setStep] = useState<Step>('loading');
  const [codeState, setCodeState] = useState<CodeState | null>(null);
  const [linkId, setLinkId] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  // The key the person pasted. Cleared as soon as the backend has answered.
  const [pastedKey, setPastedKey] = useState('');
  // The chat account that claimed the code, and whether Moses already confirmed it.
  const [claim, setClaim] = useState<LinkClaim | null>(null);
  const [mosesConfirmed, setMosesConfirmed] = useState(false);

  // The real bot @username (set once the info call resolves configured=true).
  const [botUsername, setBotUsername] = useState<string>('');
  // Whether the viewer holds the admin role (reaches the Connect wizard).
  const [viewerIsAdmin, setViewerIsAdmin] = useState<boolean>(false);

  // On mount: fetch the tenant's bot status. configured drives the first step.
  const loadInfo = useCallback(async () => {
    setStep('loading');
    setError(null);
    try {
      const info = await getTelegramInfo();
      if (info.configured) {
        setBotUsername(info.username ?? '');
        setStep('pick');
        return;
      }
      // Not connected: find out if the viewer can fix it themselves.
      try {
        const viewer = await getViewer();
        setViewerIsAdmin(viewer.isAdmin);
      } catch {
        setViewerIsAdmin(false);
      }
      setStep('not-connected');
    } catch (err) {
      setError(toApiError(err).message || 'Could not load the bot status.');
      setStep('not-connected');
    }
  }, []);

  useEffect(() => {
    void loadInfo();
  }, [loadInfo]);

  const cancelGeneration = useCallback(() => {
    const code = codeState?.code;
    if (code) void rejectLinkCode(code).catch(() => undefined);
    setClaim(null);
    setMosesConfirmed(false);
    setCodeState(null);
    setError(null);
    setStep('pick');
  }, [codeState]);

  const generateCode = useCallback(async () => {
    const key = pastedKey.trim();
    if (!key) {
      setError('Paste the key you created in Moses.');
      return;
    }
    setError(null);
    setStep('generating');
    try {
      const codeResult = await createLinkCode({ apiKey: key, expiresInSeconds: CODE_TTL_SECONDS });
      // The bot has checked the key with Moses and stored it encrypted.
      setPastedKey('');
      setClaim(null);
      setMosesConfirmed(false);
      setCodeState({
        code: codeResult.code,
        expiresAt: codeResult.expiresAt,
        profileChecked: codeResult.profileChecked !== false,
      });
      setStep('code');
    } catch (err) {
      setPastedKey('');
      setError(toApiError(err).message || 'Could not generate a code. Try again.');
      setStep('key');
    }
  }, [pastedKey]);

  // Poll loop while step === 'code'.
  useEffect(() => {
    if (step !== 'code' || !codeState) return;
    let cancelled = false;

    async function tick(): Promise<void> {
      try {
        const res = await pollLinkCode(codeState!.code);
        if (cancelled) return;
        if (res.status === 'completed' && res.linkId) {
          setLinkId(res.linkId);
          setStep('success');
          return;
        }
        setClaim(res.claim ?? null);
        setMosesConfirmed(res.status === 'waiting');
      } catch (err) {
        if (cancelled) return;
        const apiErr = toApiError(err);
        if (apiErr.status === 410) {
          setStep('expired');
          return;
        }
        if (apiErr.status === 404) return;
        setError(apiErr.message);
      }
    }

    void tick();
    const id = window.setInterval(() => void tick(), POLL_INTERVAL_MS);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [step, codeState]);

  // Auto-redirect on success.
  useEffect(() => {
    if (step !== 'success' || !linkId) return;
    const id = window.setTimeout(() => navigate(`/links/${linkId}`), 2000);
    return () => window.clearTimeout(id);
  }, [step, linkId, navigate]);

  const onConfirm = useCallback(async () => {
    if (!codeState) return;
    setError(null);
    try {
      const res = await confirmLinkCode(codeState.code);
      if (res.status === 'completed' && res.linkId) {
        setLinkId(res.linkId);
        setStep('success');
        return;
      }
      setMosesConfirmed(true);
    } catch (err) {
      setError(toApiError(err).message || 'Could not confirm. Try again.');
    }
  }, [codeState]);

  const onReject = useCallback(async () => {
    if (!codeState) return;
    try {
      await rejectLinkCode(codeState.code);
    } catch {
      /* the code lapses on its own */
    }
    setClaim(null);
    setMosesConfirmed(false);
    setCodeState(null);
    setStep('pick');
  }, [codeState]);

  const onExpired = useCallback(() => {
    setStep('expired');
  }, []);

  // The bot handle shown in claim instructions — always the REAL @username.
  const botHandle = botUsername ? `@${botUsername}` : 'your tenant Telegram bot';

  return (
    <div className="grid grid-cols-1 gap-4">
      {step === 'loading' && (
        <BentoCard title="Link a chat">
          <p className="text-sm text-moses-text-muted" aria-live="polite">
            Checking your tenant's Telegram bot…
          </p>
        </BentoCard>
      )}

      {step === 'not-connected' && (
        <BentoCard
          title="No Telegram bot connected yet"
          subtitle="Linking is unavailable until a bot is set up"
        >
          <div className="flex flex-col gap-4">
            <p className="text-sm text-moses-text-muted">
              Your tenant admin has not connected a Telegram bot yet. A Telegram
              bot has to be created once by an administrator before anyone in
              the workspace can link their chat.
            </p>
            {error && (
              <p role="alert" className="text-sm text-moses-status-error">
                {error}
              </p>
            )}
            {viewerIsAdmin ? (
              <div className="flex flex-col gap-2 sm:flex-row sm:items-center">
                <RouterLink
                  to="/settings/telegram"
                  className="inline-flex min-h-[44px] items-center justify-center rounded-bento bg-moses-accent px-4 text-sm font-semibold text-white hover:bg-moses-accent-hover focus:outline-none focus:ring-2 focus:ring-moses-accent/40"
                >
                  Connect Telegram
                </RouterLink>
                <span className="text-sm text-moses-text-subtle">
                  You hold the admin role for this app — you can set this up now.
                </span>
              </div>
            ) : (
              <p className="text-sm text-moses-text-subtle">
                Ask a tenant administrator to connect a Telegram bot from the
                workspace settings.
              </p>
            )}
            <button
              type="button"
              onClick={() => void loadInfo()}
              className="self-start min-h-[44px] rounded-bento border border-moses-border bg-moses-surface-raised px-4 text-sm font-medium text-moses-text hover:bg-moses-surface-sunken focus:outline-none focus:ring-2 focus:ring-moses-accent/40 dark:border-moses-border-dark dark:bg-moses-surface-dark-raised dark:text-moses-text-inverse"
            >
              Re-check
            </button>
          </div>
        </BentoCard>
      )}

      {step === 'pick' && (
        <BentoCard title="Link a chat" subtitle="Step 1 of 3 — pick a provider">
          <ProviderPicker value={provider} onChange={setProvider} />
          {error && (
            <p role="alert" className="mt-4 text-sm text-moses-status-error">
              {error}
            </p>
          )}
          <div className="mt-6 flex flex-col gap-2 sm:flex-row sm:justify-end">
            <button
              type="button"
              onClick={() => {
                setError(null);
                setStep('key');
              }}
              disabled={provider !== 'telegram'}
              className="min-h-[44px] rounded-bento bg-moses-accent px-4 text-sm font-semibold text-white hover:bg-moses-accent-hover focus:outline-none focus:ring-2 focus:ring-moses-accent/40 disabled:opacity-50"
            >
              Continue
            </button>
          </div>
        </BentoCard>
      )}

      {step === 'key' && (
        <BentoCard title="Link a chat" subtitle="Step 2 of 3 — paste your Moses key">
          <div className="flex flex-col gap-4">
            <ol className="list-decimal space-y-1 pl-5 text-sm text-moses-text-muted">
              <li>
                In Moses open <span className="font-medium">Settings, API keys</span> and create a
                key with the profile <span className="font-mono">external-minimal</span> and a
                lifetime of <span className="font-medium">30 days</span> (or shorter).
              </li>
              <li>Moses shows the key once. Copy it and paste it below.</li>
            </ol>
            <p className="rounded-bento border border-moses-status-error/40 bg-moses-status-error/5 p-3 text-sm text-moses-text-muted">
              Do not use a broader profile. The bot only needs to hold a conversation. A key with the
              profile <span className="font-mono">moses-manager-full</span> can also be used as a full
              Moses Manager key by anyone who gets hold of it (the bot stores it, and a chat service
              drives it), for as long as it lives. The bot refuses keys it can see are broader.
            </p>
            <label className="flex flex-col gap-1 text-sm font-medium text-moses-text dark:text-moses-text-inverse">
              Your Moses API key
              <input
                type="password"
                autoComplete="off"
                spellCheck={false}
                value={pastedKey}
                onChange={(e) => setPastedKey(e.target.value)}
                className="min-h-[44px] rounded-bento border border-moses-border bg-moses-surface-raised px-3 font-mono text-sm text-moses-text focus:outline-none focus:ring-2 focus:ring-moses-accent/40 dark:border-moses-border-dark dark:bg-moses-surface-dark-raised dark:text-moses-text-inverse"
              />
            </label>
            <p className="text-sm text-moses-text-subtle">
              The bot checks the key with Moses (it must be yours) and stores it encrypted. Telegram
              messages then run in your own Moses Manager chat, as you, except decisions Moses
              reserves for a person signed in to Moses (approving held actions, switching autopilot).
              When the key expires (7, 30 or 90 days) Telegram stops working until you link again,
              and you can revoke the key in Moses at any time.
            </p>
            {error && (
              <p role="alert" className="text-sm text-moses-status-error">
                {error}
              </p>
            )}
            <div className="flex flex-col gap-2 sm:flex-row sm:justify-end">
              <button
                type="button"
                onClick={() => {
                  setPastedKey('');
                  setError(null);
                  setStep('pick');
                }}
                className="min-h-[44px] rounded-bento border border-moses-border bg-moses-surface-raised px-4 text-sm font-medium text-moses-text hover:bg-moses-surface-sunken focus:outline-none focus:ring-2 focus:ring-moses-accent/40 dark:border-moses-border-dark dark:bg-moses-surface-dark-raised dark:text-moses-text-inverse"
              >
                Back
              </button>
              <button
                type="button"
                onClick={() => void generateCode()}
                className="min-h-[44px] rounded-bento bg-moses-accent px-4 text-sm font-semibold text-white hover:bg-moses-accent-hover focus:outline-none focus:ring-2 focus:ring-moses-accent/40"
              >
                Generate code
              </button>
            </div>
          </div>
        </BentoCard>
      )}

      {step === 'generating' && (
        <BentoCard title="Generating your code…">
          <p className="text-sm text-moses-text-muted" aria-live="polite">
            Checking your key with Moses and asking the bot for a code.
          </p>
        </BentoCard>
      )}

      {step === 'code' && codeState && (
        <BentoCard
          title="Enter this code in Telegram"
          subtitle="Step 3 of 3 — claim within 60 seconds"
        >
          <div className="flex flex-col items-center gap-6 py-4">
            {!codeState.profileChecked && (
              <p role="status" className="max-w-md rounded-bento border border-moses-status-pending/50 p-3 text-sm text-moses-text-muted">
                The bot could not check how much this key can do. Make sure it is an external-minimal
                key; the bot cannot tell if it is broader.
              </p>
            )}
            <CodeDisplay code={codeState.code} />
            <CountdownTimer expiresAt={codeState.expiresAt} onExpired={onExpired} />
            {claim && (
              <div role="group" aria-label="Chat account waiting for your confirmation" className="max-w-md rounded-bento border border-moses-accent/50 p-4 text-sm text-moses-text dark:text-moses-text-inverse">
                <p className="font-medium">
                  This Telegram account used your code: <span className="font-mono">{claim.providerName || 'unnamed'}</span>{' '}
                  <span className="text-moses-text-subtle">(id {claim.providerUserId})</span>
                </p>
                <p className="mt-1 text-moses-text-muted">
                  Only confirm if this is your own Telegram account. Linking lets that account talk to
                  your Moses Manager as you.
                </p>
                {mosesConfirmed ? (
                  <p className="mt-3" aria-live="polite">
                    Confirmed here. Waiting for you to reply YES in Telegram to finish.
                  </p>
                ) : (
                  <div className="mt-3 flex flex-col gap-2 sm:flex-row">
                    <button
                      type="button"
                      onClick={() => void onConfirm()}
                      className="min-h-[44px] rounded-bento bg-moses-accent px-4 text-sm font-semibold text-white hover:bg-moses-accent-hover focus:outline-none focus:ring-2 focus:ring-moses-accent/40"
                    >
                      Yes, this is my account
                    </button>
                    <button
                      type="button"
                      onClick={() => void onReject()}
                      className="min-h-[44px] rounded-bento border border-moses-border bg-moses-surface-raised px-4 text-sm font-medium text-moses-text hover:bg-moses-surface-sunken focus:outline-none focus:ring-2 focus:ring-moses-accent/40 dark:border-moses-border-dark dark:bg-moses-surface-dark-raised dark:text-moses-text-inverse"
                    >
                      No, not mine
                    </button>
                  </div>
                )}
              </div>
            )}
            <div className="max-w-md rounded-bento border border-moses-border bg-moses-surface p-4 text-sm text-moses-text dark:border-moses-border-dark dark:bg-moses-surface-dark">
              <p className="font-medium">How to claim it</p>
              <ol className="mt-2 list-decimal space-y-1 pl-5 text-moses-text-muted">
                <li>Open Telegram on your own phone.</li>
                <li>
                  Find <span className="font-mono">{botHandle}</span>.
                </li>
                <li>
                  Send <span className="font-mono">/start</span>, then{' '}
                  <span className="font-mono">/link {codeState.code}</span>.
                </li>
                <li>The bot names your Moses account; reply YES, then confirm here.</li>
              </ol>
            </div>
            {error && (
              <p role="alert" className="text-sm text-moses-status-error">
                {error}
              </p>
            )}
            <button
              type="button"
              onClick={cancelGeneration}
              className="min-h-[44px] rounded-bento border border-moses-border bg-moses-surface-raised px-4 text-sm font-medium text-moses-text hover:bg-moses-surface-sunken focus:outline-none focus:ring-2 focus:ring-moses-accent/40 dark:border-moses-border-dark dark:bg-moses-surface-dark-raised dark:text-moses-text-inverse"
            >
              Cancel
            </button>
          </div>
        </BentoCard>
      )}

      {step === 'expired' && (
        <BentoCard title="Code expired" subtitle="Nothing was linked">
          <p className="text-sm text-moses-text-muted">
            The 60-second window closed before Telegram confirmed the link. The
            code no longer works. If you are done, you can revoke the key in
            Moses (Settings, API keys); otherwise try again with the same key.
          </p>
          <div className="mt-6 flex flex-col gap-2 sm:flex-row sm:justify-end">
            <button
              type="button"
              onClick={() => {
                setError(null);
                setStep('key');
              }}
              className="min-h-[44px] rounded-bento bg-moses-accent px-4 text-sm font-semibold text-white hover:bg-moses-accent-hover focus:outline-none focus:ring-2 focus:ring-moses-accent/40"
            >
              Try again
            </button>
          </div>
        </BentoCard>
      )}

      {step === 'success' && (
        <BentoCard title="Linked!">
          <div
            className="flex flex-col items-center gap-3 py-6 text-center"
            aria-live="polite"
          >
            <span
              aria-hidden="true"
              className="inline-flex h-16 w-16 items-center justify-center rounded-full bg-moses-status-active/15 text-moses-status-active"
            >
              <svg viewBox="0 0 24 24" className="h-8 w-8">
                <path
                  fill="none"
                  stroke="currentColor"
                  strokeWidth="3"
                  strokeLinecap="round"
                  strokeLinejoin="round"
                  d="M5 12l5 5 9-11"
                />
              </svg>
            </span>
            <p className="text-base font-semibold">Telegram linked successfully</p>
            <p className="text-sm text-moses-text-muted">Redirecting…</p>
          </div>
        </BentoCard>
      )}
    </div>
  );
}
