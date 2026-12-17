// @vitest-environment jsdom
import { TooltipProvider } from '@inngest/components/Tooltip/Tooltip';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';

import { trackingReadyEvent } from '@/utils/tracking';
import AnnouncementStack from './AnnouncementStack';

const { tutorialUrl } = vi.hoisted(() => {
  const tutorialUrl = 'https://www.inngest.com/recording-for-test';
  vi.stubEnv('VITE_CREATE_AGENT_TUTORIAL_URL', tutorialUrl);
  return { tutorialUrl };
});

vi.mock('@clerk/tanstack-react-start', () => ({
  useUser: () => ({ user: { externalId: 'user-id' } }),
  useOrganization: () => ({
    organization: { publicMetadata: { accountID: 'account-id' } },
  }),
}));

const id = 'create-agent-early-access-2026-12';
const send = vi.fn();
const docsUrl = 'https://www.inngest.com/docs/labs/agents';

function mockViewport(short: boolean) {
  vi.stubGlobal(
    'matchMedia',
    vi.fn((query: string) => ({
      matches: short && query === '(max-height: 720px)',
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      addListener: vi.fn(),
      removeListener: vi.fn(),
    })),
  );
}

beforeEach(() => {
  vi.setSystemTime(new Date('2026-12-18T21:00:00Z'));
  mockViewport(false);
  vi.stubGlobal('inngest', { send });
});

afterEach(() => {
  cleanup();
  window.localStorage.clear();
  window.sessionStorage.clear();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  send.mockClear();
});

function renderStack(collapsed = false) {
  return render(<AnnouncementStack collapsed={collapsed} />, {
    wrapper: TooltipProvider,
  });
}

it('tracks both links, a single view per session, and dismissal', () => {
  const { unmount } = renderStack();
  expect(send).toHaveBeenCalledWith(
    expect.objectContaining({ name: 'app/announcement.viewed', data: { id } }),
  );

  for (const [label, href] of [
    ['watch the tutorial', tutorialUrl],
    ['read the docs', docsUrl],
  ]) {
    const link = screen.getByRole('link', { name: label });
    expect(link.getAttribute('href')).toBe(href);
    expect(link.getAttribute('target')).toBe('_blank');
    fireEvent.click(link);
    expect(send).toHaveBeenLastCalledWith(
      expect.objectContaining({
        name: 'app/announcement.clicked',
        data: { id, cta: label, href },
      }),
    );
  }

  expect(send).toHaveBeenCalledTimes(3);
  unmount();
  renderStack();
  expect(send).toHaveBeenCalledTimes(3);

  fireEvent.click(screen.getByRole('button', { name: 'Dismiss announcement' }));
  expect(send).toHaveBeenCalledTimes(4);
  expect(send).toHaveBeenLastCalledWith(
    expect.objectContaining({
      name: 'app/announcement.dismissed',
      data: { id },
    }),
  );
  expect(
    JSON.parse(window.localStorage.getItem('dismissedAnnouncements')!),
  ).toEqual([id]);
});

it('records the view when analytics initializes after the card renders', () => {
  vi.stubGlobal('inngest', undefined);
  renderStack();
  expect(screen.getByText('create.agent is in early access')).toBeDefined();
  expect(send).not.toHaveBeenCalled();

  vi.stubGlobal('inngest', { send });
  window.dispatchEvent(new Event(trackingReadyEvent));
  expect(send).toHaveBeenCalledOnce();
});

it.each([
  { collapsed: true, short: false },
  { collapsed: false, short: true },
])('does not track a hidden card (%o)', ({ collapsed, short }) => {
  mockViewport(short);
  renderStack(collapsed);

  expect(screen.queryByText('create.agent is in early access')).toBeNull();
  expect(send).not.toHaveBeenCalled();
});
