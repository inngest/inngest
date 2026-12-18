// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from '@tanstack/react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Route as VerifyRoute } from '@/routes/_authed/verify';

const selected = '84f0c95b-df57-4624-8354-8622d8aff481';
const linked = '1d2b4f6a-0c3e-4a5b-9d7f-2e8c6b4a1f30';
const clerk = vi.hoisted(() => ({
  organization: undefined as
    | { publicMetadata: { accountID?: string } }
    | undefined,
}));
vi.mock('@clerk/tanstack-react-start', () => ({
  useAuth: () => ({ userId: 'user', orgId: 'org' }),
  useClerk: () => ({}),
  useOrganization: () => ({ isLoaded: true, ...clerk }),
}));
vi.mock('@/components/ComputeVerification/ConnectedVerification', () => ({
  ConnectedVerification: (props: { account_id: string; source: string }) => (
    <p>
      Verifying {props.account_id} from {props.source}
    </p>
  ),
}));
vi.mock('@/components/Layout/TopBar', () => ({ default: () => null }));
vi.mock('@/components/Layout/BottomBar', () => ({ default: () => null }));
beforeEach(() => {
  window.scrollTo = vi.fn();
});
afterEach(cleanup);

function open(href: string) {
  const root = createRootRoute({ component: Outlet });
  const authed = createRoute({
    getParentRoute: () => root,
    id: '_authed',
    loader: () => ({ profile: {} }),
  });
  const verify = createRoute({
    getParentRoute: () => authed,
    path: 'verify',
    validateSearch: VerifyRoute.options.validateSearch,
    component: VerifyRoute.options.component,
  });
  const router = createRouter({
    routeTree: root.addChildren([authed.addChildren([verify])]),
    history: createMemoryHistory({ initialEntries: [href] }),
  });
  render(<RouterProvider router={router} />);
}

describe('verify route', () => {
  it.each([
    ['/verify', `Verifying ${selected} from dashboard`],
    ['/verify?source=cli', `Verifying ${selected} from cli`],
    [`/verify?account_id=${linked}`, `Verifying ${linked} from api`],
    [
      `/verify?account_id=${linked.toUpperCase()}&source=dashboard`,
      `Verifying ${linked} from dashboard`,
    ],
  ])('opens %s', async (href, text) => {
    clerk.organization = { publicMetadata: { accountID: selected } };
    open(href);
    expect(await screen.findByText(text)).not.toBeNull();
  });

  it.each([
    ['without an account in the link or the organization', '/verify'],
    ['with a malformed account', '/verify?account_id=not-a-uuid'],
    ['with an empty account', '/verify?account_id='],
  ])('says the link is invalid %s', async (_, href) => {
    clerk.organization =
      href === '/verify'
        ? undefined
        : {
            publicMetadata: { accountID: selected },
          };
    open(href);
    expect(
      await screen.findByRole('heading', { name: 'Invalid verification link' }),
    ).not.toBeNull();
  });
});
