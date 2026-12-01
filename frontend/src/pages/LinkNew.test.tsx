// LinkNew flow coverage: bot gating, paste-your-key step, polling, expiry,
// cancel, and (critically) plaintext-key non-leakage. The app cannot mint a
// Moses key itself (no session on the apps origin; Moses mints keys only for a
// signed-in person), so the person pastes one they created in Moses.

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { axe } from 'jest-axe';

vi.mock('@/lib/bot-api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/bot-api')>('@/lib/bot-api');
  return {
    ...actual,
    createLinkCode: vi.fn(),
    pollLinkCode: vi.fn(),
    getTelegramInfo: vi.fn(),
    getViewer: vi.fn(),
    confirmLinkCode: vi.fn(),
    rejectLinkCode: vi.fn(),
  };
});

import {
  createLinkCode,
  pollLinkCode,
  getTelegramInfo,
  getViewer,
  confirmLinkCode,
  rejectLinkCode,
} from '@/lib/bot-api';
import LinkNew from './LinkNew';

const PLAINTEXT_KEY = 'mk_fake_key_that_must_never_leak';
const CODE = '123456';

function renderLinkNew(initial = '/link/new') {
  return render(
    <MemoryRouter initialEntries={[initial]}>
      <Routes>
        <Route path="/link/new" element={<LinkNew />} />
        <Route path="/links/:id" element={<div>landed at link</div>} />
      </Routes>
    </MemoryRouter>,
  );
}

async function waitForPick(): Promise<void> {
  await waitFor(() => expect(screen.getByRole('button', { name: /continue/i })).toBeInTheDocument());
}

async function toKeyStep(): Promise<void> {
  await waitForPick();
  fireEvent.click(screen.getByRole('button', { name: /continue/i }));
  await waitFor(() => expect(screen.getByLabelText(/your moses api key/i)).toBeInTheDocument());
}

async function pasteAndGenerate(key = PLAINTEXT_KEY): Promise<void> {
  await toKeyStep();
  fireEvent.change(screen.getByLabelText(/your moses api key/i), { target: { value: key } });
  fireEvent.click(screen.getByRole('button', { name: /generate code/i }));
}

function codeReady(): void {
  vi.mocked(createLinkCode).mockResolvedValueOnce({
    code: CODE,
    expiresAt: new Date(Date.now() + 60_000).toISOString(),
    profileChecked: true,
  });
}

beforeEach(() => {
  vi.mocked(createLinkCode).mockReset();
  vi.mocked(pollLinkCode).mockReset();
  vi.mocked(getTelegramInfo).mockReset();
  vi.mocked(getViewer).mockReset();
  vi.mocked(getTelegramInfo).mockResolvedValue({ configured: true, username: 'moses_test_bot' });
  vi.mocked(getViewer).mockResolvedValue({ isAdmin: false });
});

afterEach(() => {
  vi.useRealTimers();
});

describe('<LinkNew />', () => {
  it('shows an honest "no bot connected" message when configured=false (non-admin)', async () => {
    vi.mocked(getTelegramInfo).mockResolvedValueOnce({ configured: false });
    renderLinkNew();
    await waitFor(() => expect(screen.getByText(/no telegram bot connected yet/i)).toBeInTheDocument());
    expect(screen.queryByRole('link', { name: /connect telegram/i })).toBeNull();
  });

  it('offers the Connect wizard link to an admin when no bot is connected', async () => {
    vi.mocked(getTelegramInfo).mockResolvedValueOnce({ configured: false });
    vi.mocked(getViewer).mockResolvedValueOnce({ isAdmin: true });
    renderLinkNew();
    const wizardLink = await screen.findByRole('link', { name: /connect telegram/i });
    expect(wizardLink).toHaveAttribute('href', '/settings/telegram');
  });

  it('never shows a fabricated @moses_<tenant>_bot handle', async () => {
    const { container } = renderLinkNew();
    await waitForPick();
    expect(container.innerHTML).not.toContain('@moses_');
    expect(container.innerHTML).not.toContain('<tenant>');
  });

  it('only enables Telegram in the provider picker', async () => {
    renderLinkNew();
    await waitForPick();
    const telegram = screen.getByRole('radio', { name: /telegram/i }) as HTMLInputElement;
    const discord = screen.getByRole('radio', { name: /discord/i }) as HTMLInputElement;
    expect(telegram.disabled).toBe(false);
    expect(telegram.checked).toBe(true);
    expect(discord.disabled).toBe(true);
  });

  it('explains where the key comes from and what it can do, truthfully', async () => {
    renderLinkNew();
    await toKeyStep();
    expect(screen.getByText(/settings, api keys/i)).toBeInTheDocument();
    // The narrowest profile and a short lifetime, never the Manager-full key.
    expect(screen.getByText(/external-minimal/)).toBeInTheDocument();
    expect(screen.getByText(/30 days/)).toBeInTheDocument();
    expect(screen.queryByText(/longest lifetime/i)).toBeNull();
    // Why a broader key is dangerous, plainly.
    expect(screen.getByText(/can also be used as a full Moses Manager key/i)).toBeInTheDocument();
    expect(screen.getByText(/approving held actions, switching autopilot/i)).toBeInTheDocument();
    // The key field is a password field and never autocompleted.
    const input = screen.getByLabelText(/your moses api key/i) as HTMLInputElement;
    expect(input.type).toBe('password');
    expect(input.autocomplete).toBe('off');
  });

  it('refuses to continue without a key', async () => {
    renderLinkNew();
    await toKeyStep();
    fireEvent.click(screen.getByRole('button', { name: /generate code/i }));
    expect(await screen.findByRole('alert')).toHaveTextContent(/paste the key/i);
    expect(createLinkCode).not.toHaveBeenCalled();
  });

  it('sends the pasted key to the bot backend once and never renders it', async () => {
    codeReady();
    vi.mocked(pollLinkCode).mockResolvedValue({ status: 'pending' });
    const { container } = renderLinkNew();
    await pasteAndGenerate();

    await waitFor(() => expect(createLinkCode).toHaveBeenCalledTimes(1));
    expect(vi.mocked(createLinkCode).mock.calls[0][0]).toEqual({
      apiKey: PLAINTEXT_KEY,
      expiresInSeconds: 60,
    });
    await waitFor(() => expect(screen.getByText(/enter this code in telegram/i)).toBeInTheDocument());
    expect(container.innerHTML).not.toContain(PLAINTEXT_KEY);
  });

  it('shows the real bot @username in the claim instructions', async () => {
    vi.mocked(getTelegramInfo).mockResolvedValueOnce({ configured: true, username: 'moses_acme_bot' });
    codeReady();
    vi.mocked(pollLinkCode).mockResolvedValue({ status: 'pending' });
    renderLinkNew();
    await pasteAndGenerate();
    await waitFor(() => expect(screen.getByText(/enter this code in telegram/i)).toBeInTheDocument());
    expect(screen.getByText('@moses_acme_bot')).toBeInTheDocument();
  });

  it('tells the person why the key was refused and clears the field', async () => {
    vi.mocked(createLinkCode).mockRejectedValueOnce({
      status: 400,
      code: 'key_rejected',
      message: 'Moses did not accept that key.',
    });
    renderLinkNew();
    await pasteAndGenerate();
    expect(await screen.findByRole('alert')).toHaveTextContent(/did not accept that key/i);
    expect((screen.getByLabelText(/your moses api key/i) as HTMLInputElement).value).toBe('');
  });

  it('renders a countdown timer when the code is shown', async () => {
    codeReady();
    vi.mocked(pollLinkCode).mockResolvedValue({ status: 'pending' });
    renderLinkNew();
    await pasteAndGenerate();
    await waitFor(() => expect(screen.getByTestId('countdown-value')).toBeInTheDocument());
    expect(screen.getByTestId('countdown-value').textContent).toMatch(/^00:(59|60)$|^01:00$/);
  });

  it('navigates to /links/:id when polling reports completed', async () => {
    codeReady();
    vi.mocked(pollLinkCode).mockResolvedValueOnce({ status: 'completed', linkId: 'link-xyz' });
    renderLinkNew();
    await pasteAndGenerate();
    await waitFor(() => expect(screen.getByText(/linked successfully/i)).toBeInTheDocument());
    await waitFor(() => expect(screen.getByText(/landed at link/i)).toBeInTheDocument(), { timeout: 3000 });
  });

  it('offers a retry when the server reports 410 expired, without claiming a revoke', async () => {
    codeReady();
    vi.mocked(pollLinkCode).mockRejectedValueOnce({ status: 410, code: 'expired', message: 'gone' });
    renderLinkNew();
    await pasteAndGenerate();
    await waitFor(() => expect(screen.getByText(/code expired/i)).toBeInTheDocument());
    expect(screen.getByRole('button', { name: /try again/i })).toBeInTheDocument();
    expect(screen.queryByText(/has been revoked/i)).toBeNull();
  });

  it('says plainly when the key\'s rights could not be checked', async () => {
    vi.mocked(createLinkCode).mockResolvedValueOnce({
      code: CODE,
      expiresAt: new Date(Date.now() + 60_000).toISOString(),
      profileChecked: false,
    });
    vi.mocked(pollLinkCode).mockResolvedValue({ status: 'pending' });
    renderLinkNew();
    await pasteAndGenerate();
    expect(await screen.findByText(/could not check how much this key can do/i)).toBeInTheDocument();
  });

  it('asks the Moses user to recognise the Telegram account that claimed the code', async () => {
    codeReady();
    vi.mocked(pollLinkCode).mockResolvedValue({
      status: 'claimed',
      claim: { provider: 'telegram', providerUserId: '777', providerName: 'Vic Tim (@vic)' },
    });
    vi.mocked(confirmLinkCode).mockResolvedValue({ status: 'waiting' });
    renderLinkNew();
    await pasteAndGenerate();
    expect(await screen.findByText(/Vic Tim \(@vic\)/)).toBeInTheDocument();
    expect(screen.getByText(/only confirm if this is your own telegram account/i)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: /yes, this is my account/i }));
    await waitFor(() => expect(confirmLinkCode).toHaveBeenCalledWith(CODE));
    expect(await screen.findByText(/waiting for you to reply yes in telegram/i)).toBeInTheDocument();
  });

  it('rejecting a claim drops the code', async () => {
    codeReady();
    vi.mocked(pollLinkCode).mockResolvedValue({
      status: 'claimed',
      claim: { provider: 'telegram', providerUserId: '777', providerName: 'Stranger' },
    });
    vi.mocked(rejectLinkCode).mockResolvedValue(undefined);
    renderLinkNew();
    await pasteAndGenerate();
    fireEvent.click(await screen.findByRole('button', { name: /no, not mine/i }));
    await waitFor(() => expect(rejectLinkCode).toHaveBeenCalledWith(CODE));
    await waitFor(() => expect(screen.getByRole('button', { name: /continue/i })).toBeInTheDocument());
  });

  it('has no axe violations in the claimed state', async () => {
    codeReady();
    vi.mocked(pollLinkCode).mockResolvedValue({
      status: 'claimed',
      claim: { provider: 'telegram', providerUserId: '777', providerName: 'Vic Tim' },
    });
    const { container } = renderLinkNew();
    await pasteAndGenerate();
    await screen.findByText(/Vic Tim/);
    expect(await axe(container)).toHaveNoViolations();
  });

  it('has no axe violations in the provider-pick state', async () => {
    const { container } = renderLinkNew();
    await waitForPick();
    expect(await axe(container)).toHaveNoViolations();
  });

  it('has no axe violations in the key step', async () => {
    const { container } = renderLinkNew();
    await toKeyStep();
    expect(await axe(container)).toHaveNoViolations();
  });

  it('has no axe violations in the not-connected state', async () => {
    vi.mocked(getTelegramInfo).mockResolvedValueOnce({ configured: false });
    vi.mocked(getViewer).mockResolvedValueOnce({ isAdmin: true });
    const { container } = renderLinkNew();
    await waitFor(() => expect(screen.getByText(/no telegram bot connected yet/i)).toBeInTheDocument());
    expect(await axe(container)).toHaveNoViolations();
  });

  it('has no axe violations once the code is displayed', async () => {
    codeReady();
    vi.mocked(pollLinkCode).mockResolvedValue({ status: 'pending' });
    const { container } = renderLinkNew();
    await pasteAndGenerate();
    await waitFor(() => expect(screen.getByText(/enter this code in telegram/i)).toBeInTheDocument());
    expect(await axe(container)).toHaveNoViolations();
  });

  it('cancel returns to step 1', async () => {
    codeReady();
    vi.mocked(pollLinkCode).mockResolvedValue({ status: 'pending' });
    renderLinkNew();
    await pasteAndGenerate();
    await waitFor(() => expect(screen.getByText(/enter this code in telegram/i)).toBeInTheDocument());
    fireEvent.click(screen.getByRole('button', { name: /cancel/i }));
    await waitFor(() => expect(screen.getByRole('button', { name: /continue/i })).toBeInTheDocument());
  });
});
