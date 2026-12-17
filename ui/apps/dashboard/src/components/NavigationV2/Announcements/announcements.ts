// Marketing-authored announcement cards shown in a small stack at the bottom of
// the left sidebar. Add an entry here to publish an announcement; remove it (or
// let its `endDate` pass) to retire it.
//
// Guidelines:
//   - `id` must be stable and unique. It is the dismissal key, so reusing an old
//     id would resurface for users who already dismissed that earlier card, and
//     changing an id re-shows it to everyone.
//   - Keep `title` and `body` short. The card has a fixed height.
//   - CTA URLs are validated against an allow-list (http/https/mailto or a
//     site-relative path). Anything else is dropped.
//   - Omit `startDate`/`endDate` for "always on". Dates are ISO strings and the
//     window is inclusive on both ends.

export type AnnouncementCTA = { label: string; href: string };

export type Announcement = {
  /** Stable, unique id. Used as the dismissal key — never reuse or rename. */
  id: string;
  title: string;
  body: string;
  /** Optional illustration/screenshot rendered in a fixed-height slot. */
  imageUrl?: string;
  /** Optional dark-mode variant of `imageUrl`. Falls back to `imageUrl` when omitted. */
  imageUrlDark?: string;
  /** Optional call-to-action. A single CTA makes the whole card clickable. */
  cta?: AnnouncementCTA;
  /** Render both CTAs as links with visible labels. */
  secondaryCta?: AnnouncementCTA;
  /** ISO date; the card is shown on or after this instant. Omit = always started. */
  startDate?: string;
  /** ISO date; the card is hidden after this instant. Omit = never expires. */
  endDate?: string;
};

export const announcements: Announcement[] = [
  {
    id: 'cloud-mcp-2026-08',
    title: 'New: Cloud MCP',
    body: 'Connect Claude, Codex, or any of your AI assistants',
    imageUrl: '/images/announcements/Lt-Cloud MCP.png',
    imageUrlDark: '/images/announcements/Dk-Cloud MCP.png',
    cta: {
      label: 'Get started',
      href: 'https://app.inngest.com/mcp/setup',
    },
    startDate: '2026-08-12T17:00:00Z',
    endDate: '2026-09-12T17:00:00Z',
  },
];

// Set this for the dashboard deploy after the recording page is live.
const tutorialUrl = import.meta.env.VITE_CREATE_AGENT_TUTORIAL_URL?.trim();
if (tutorialUrl?.startsWith('https://www.inngest.com/')) {
  announcements.unshift({
    id: 'create-agent-early-access-2026-12',
    title: 'create.agent early access',
    body: 'Build durable AI agents.',
    cta: { label: 'Watch the tutorial', href: tutorialUrl },
    secondaryCta: {
      label: 'Read the docs',
      href: 'https://www.inngest.com/docs/labs/agents',
    },
  });
}
