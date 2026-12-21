// @vitest-environment jsdom
import {
  cleanup,
  fireEvent,
  render,
  renderHook,
  screen,
} from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import type { PropsWithChildren } from 'react';
import { ComputeOverview } from './ComputeOverview';
import { EnvironmentType } from '@/utils/environments';
import { useComputeOverviewAccess } from './useComputeOverviewAccess';

const { track, query } = vi.hoisted(() => ({ track: vi.fn(), query: vi.fn() }));
vi.mock('urql', () => ({ useQuery: query }));
vi.mock('@clerk/tanstack-react-start', () => ({
  useOrganization: () => ({
    isLoaded: true,
    organization: { publicMetadata: { accountID: 'acct' } },
  }),
}));
vi.mock('@tanstack/react-router', () => ({
  useLocation: () => ({ href: '/env/production/compute' }),
  Link: ({ children, to }: PropsWithChildren<{ to: string }>) => (
    <a href={to}>{children}</a>
  ),
}));
vi.mock('@/components/Apps/useComputeDiscovery', () => ({
  useComputeDiscovery: () => ({ track }),
}));

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it('limits discovery to enrolled accounts outside branch environments and waits for verification status', () => {
  const production = { type: EnvironmentType.Production, hasParent: false };
  const staging = { type: EnvironmentType.Test, hasParent: false };
  const branch = { type: EnvironmentType.BranchChild, hasParent: true };
  const account = { id: 'acct', computeVerification: { status: 'VERIFIED' } };
  query.mockReturnValue([{ fetching: true, data: { account } }]);
  const { result, rerender } = renderHook(
    (env) => useComputeOverviewAccess(env),
    { initialProps: production },
  );
  expect(result.current).toEqual({ compute: null, isPending: true });
  query.mockReturnValue([{ data: { account } }]);
  rerender(production);
  expect(result.current.compute?.status).toBe('VERIFIED');
  rerender(staging);
  expect(result.current.compute?.status).toBe('VERIFIED');
  rerender(branch);
  expect(result.current.compute).toBeNull();
  expect(query).toHaveBeenLastCalledWith(
    expect.objectContaining({ pause: true }),
  );
  account.computeVerification.status = 'DISABLED';
  rerender(production);
  expect(result.current.compute).toBeNull();
});

it('shows the benefits and moves focus to the deploy instructions', () => {
  render(
    <ComputeOverview
      tracking={{ accountID: 'acct', status: 'VERIFIED' }}
      envSlug="production"
    />,
  );
  for (const name of ['Free to start', 'Secure', 'Fast', 'Simple']) {
    expect(screen.getByText(name)).toBeTruthy();
  }
  expect(screen.getByRole('heading', { name: 'Get started' })).toBeTruthy();
  const docs = screen.getByRole('link', {
    name: 'Learn more about Inngest Compute',
  });
  expect(docs.getAttribute('target')).toBe('_blank');
  fireEvent.click(docs);
  expect(track).toHaveBeenCalledWith('deployment_guide_clicked');
  expect(screen.queryByText('Verify account')).toBeNull();
  const command = screen.getByText('npx inngest-cli@latest deploy');
  const target = screen
    .getByText('Deploy from your terminal')
    .closest('[tabindex]') as HTMLElement;
  target.scrollIntoView = vi.fn();
  fireEvent.click(screen.getByRole('button', { name: 'Deploy app' }));
  expect(document.activeElement?.contains(command)).toBe(true);
  expect(track).toHaveBeenCalledWith('deploy_clicked');
});

it('keeps verification available before the first deployment', () => {
  render(
    <ComputeOverview
      tracking={{ accountID: 'acct', status: 'REQUIRED' }}
      envSlug="production"
    />,
  );
  expect(screen.getByText('Verify account').getAttribute('href')).toContain(
    'account_id=acct',
  );
});
