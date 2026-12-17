// @vitest-environment jsdom
import { TooltipProvider } from '@inngest/components/Tooltip/Tooltip';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';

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

afterEach(() => {
  cleanup();
  window.localStorage.clear();
  window.sessionStorage.clear();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  send.mockClear();
});

function renderStack() {
  return render(<AnnouncementStack collapsed={false} />, {
    wrapper: TooltipProvider,
  });
}

it('tracks both links, a single view per session, and dismissal', () => {
  vi.setSystemTime(new Date('2026-12-18T21:00:00Z'));
  const { unmount } = renderStack();
  expect(send).not.toHaveBeenCalled();

  vi.stubGlobal('inngest', { send });
  window.dispatchEvent(new Event(trackingReadyEvent));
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
