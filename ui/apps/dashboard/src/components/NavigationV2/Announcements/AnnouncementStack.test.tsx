// @vitest-environment jsdom
import { TooltipProvider } from '@inngest/components/Tooltip/Tooltip';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';

import { trackingReadyEvent } from '@/utils/tracking';
import AnnouncementStack from './AnnouncementStack';

const { id, quickstartUrl, webinarUrl } = vi.hoisted(() => ({
  id: 'early-access',
  quickstartUrl: 'https://docs.example.com/quickstart',
  webinarUrl: 'https://webinar.example.com/register',
}));

vi.mock('./announcements', () => ({
  announcements: [
    {
      id,
      title: 'Early access',
      body: [
        { label: 'Read the quickstart', href: quickstartUrl, coversCard: true },
        ' or ',
        { label: 'register for the webinar', href: webinarUrl },
        '.',
      ],
    },
  ],
}));

vi.mock('@clerk/tanstack-react-start', () => ({
  useUser: () => ({ user: { externalId: 'user-id' } }),
  useOrganization: () => ({
    organization: { publicMetadata: { accountID: 'account-id' } },
  }),
}));

const send = vi.fn();

afterEach(() => {
  cleanup();
  window.localStorage.clear();
  window.sessionStorage.clear();
  vi.unstubAllGlobals();
  send.mockClear();
});

function renderStack(initiallyHidden = false) {
  const hidden = Object.assign(new EventTarget(), { matches: initiallyHidden });
  vi.stubGlobal('matchMedia', (query: string) =>
    query === '(max-height: 720px)'
      ? hidden
      : { matches: false, addListener: vi.fn() },
  );
  const result = render(<AnnouncementStack collapsed={false} />, {
    wrapper: TooltipProvider,
  });
  return { ...result, hidden };
}

it('tracks both links, a single view per session, and dismissal', () => {
  const { unmount } = renderStack();
  expect(send).not.toHaveBeenCalled();

  vi.stubGlobal('inngest', { send });
  window.dispatchEvent(new Event(trackingReadyEvent));
  expect(send).toHaveBeenCalledWith(
    expect.objectContaining({ name: 'app/announcement.viewed', data: { id } }),
  );

  for (const [label, href] of [
    ['Read the quickstart', quickstartUrl],
    ['register for the webinar', webinarUrl],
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

it('records the first impression when resizing reveals the card', () => {
  vi.stubGlobal('inngest', { send });
  const { hidden } = renderStack(true);
  window.dispatchEvent(new Event(trackingReadyEvent));
  expect(send).not.toHaveBeenCalled();

  hidden.matches = false;
  hidden.dispatchEvent(new Event('change'));
  expect(send).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ name: 'app/announcement.viewed', data: { id } }),
  );
});
