// @vitest-environment jsdom
import {
  cleanup,
  fireEvent,
  render,
  renderHook,
  screen,
  within,
} from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import type { PropsWithChildren } from 'react';
import { ComputeOverview } from './ComputeOverview';
import { EnvironmentType } from '@/utils/environments';
import { useComputeOverviewAccess } from './useComputeOverviewAccess';

const { track, query } = vi.hoisted(() => ({ track: vi.fn(), query: vi.fn() }));
const apps = vi.hoisted(() =>
  vi.fn((): { data?: unknown[]; error?: Error } => ({ data: [] })),
);
vi.mock('@/components/Apps/useApps', () => ({ useApps: apps }));
const env = vi.hoisted(() => ({
  current: { id: 'env', name: 'Production', slug: 'production' },
}));
vi.mock('@/components/Environments/environment-context', () => ({
  useEnvironment: () => env.current,
}));
vi.mock('urql', () => ({ useQuery: query }));
vi.mock('@clerk/tanstack-react-start', () => ({
  useAuth: () => ({ userId: 'user' }),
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
  vi.unstubAllGlobals();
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
  expect(result.current).toEqual({
    compute: null,
    branch: false,
    isPending: true,
  });
  query.mockReturnValue([{ data: { account } }]);
  rerender(production);
  expect(result.current.compute?.status).toBe('VERIFIED');
  rerender(staging);
  expect(result.current).toMatchObject({ branch: false });
  expect(result.current.compute?.status).toBe('VERIFIED');
  // A branch still checks access, so a link to its Compute pages can explain
  // that branches are not supported instead of showing not found.
  rerender(branch);
  expect(result.current).toMatchObject({ branch: true });
  expect(result.current.compute?.status).toBe('VERIFIED');
  rerender({ type: EnvironmentType.BranchParent, hasParent: false });
  expect(result.current).toMatchObject({ branch: true });
  account.computeVerification.status = 'DISABLED';
  rerender(production);
  expect(result.current.compute).toBeNull();
});

it('shows setup instructions without a Deploy app button in the empty state', () => {
  render(
    <ComputeOverview
      tracking={{ accountID: 'acct', status: 'VERIFIED' }}
      envSlug="production"
    />,
  );
  for (const name of [
    'Private by default',
    'Automatic setup',
    'Starts in under 1s',
  ]) {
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
  expect(screen.getByText('npx inngest-cli@latest deploy')).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Deploy app' })).toBeNull();
});

it.each([
  {
    name: 'no usage',
    used: 0,
    cutOff: false,
    want: '100 of 100 vCPU-hours left',
  },
  // Rounded down: 62.58 left shows as 62.5, never as more than is left.
  {
    name: 'some usage',
    used: 37.42,
    cutOff: false,
    want: '62.5 of 100 vCPU-hours left',
  },
  // Memory can run out first, so cutOff wins over the vCPU-hours left.
  { name: 'cut off', used: 40, cutOff: true, want: 'Used up' },
  {
    name: 'usage unreadable',
    used: null,
    cutOff: false,
    want: '100 vCPU-hours',
  },
])('shows the account’s compute allowance: $name', ({ used, cutOff, want }) => {
  query.mockReturnValue([
    {
      data: {
        account: {
          id: 'acct',
          computeAllowance: {
            cutOff,
            vcpuHoursUsed: used,
            vcpuHoursLimit: 100,
            resetsAt: '2027-01-01T00:00:00Z',
          },
        },
      },
    },
  ]);
  render(
    <ComputeOverview
      tracking={{ accountID: 'acct', status: 'VERIFIED' }}
      envSlug="production"
    />,
  );
  expect(
    screen.getByRole('heading', { name: 'Monthly free compute allowance' }),
  ).toBeTruthy();
  expect(screen.getByText(want)).toBeTruthy();
  expect(!!screen.queryByText('Upgrade for more compute')).toBe(cutOff);
  expect(!!screen.queryByText(/usage couldn’t be loaded/)).toBe(used === null);
});

it.each([
  {
    name: 'no allowance applies',
    result: { data: { account: { id: 'acct', computeAllowance: null } } },
  },
  { name: 'the query fails', result: { error: new Error('down') } },
])('hides the compute allowance when $name', ({ result }) => {
  query.mockReturnValue([result]);
  render(
    <ComputeOverview
      tracking={{ accountID: 'acct', status: 'VERIFIED' }}
      envSlug="production"
    />,
  );
  expect(screen.getByRole('heading', { name: 'Get started' })).toBeTruthy();
  expect(screen.queryByText('Monthly free compute allowance')).toBeNull();
});

it('shows how to deploy to an environment other than Production', () => {
  env.current = { id: 'staging-id', name: 'Staging', slug: 'staging' };
  try {
    render(
      <ComputeOverview
        tracking={{ accountID: 'acct', status: 'VERIFIED' }}
        envSlug="staging"
      />,
    );
    expect(screen.getByText(/which is Production by default/)).toBeTruthy();
    expect(
      screen.getByText('INNGEST_ENV=staging npx inngest-cli@latest deploy'),
    ).toBeTruthy();
    expect(screen.queryByText('npx inngest-cli@latest deploy')).toBeNull();
  } finally {
    env.current = { id: 'env', name: 'Production', slug: 'production' };
  }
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

it('shows only hosted apps and keeps deployment available', () => {
  vi.stubGlobal(
    'ResizeObserver',
    class {
      observe = vi.fn();
      disconnect = vi.fn();
    },
  );
  apps.mockReturnValueOnce({
    data: [
      {
        id: 'a',
        name: 'Agent',
        externalID: 'my agent',
        isDeployedOnInngest: true,
        functionCount: 4,
        status: 'success',
      },
      { id: 'b', name: 'External', isDeployedOnInngest: false },
    ],
  });
  render(
    <ComputeOverview
      tracking={{ accountID: 'acct', status: 'VERIFIED' }}
      envSlug="staging"
    />,
  );
  expect(apps).toHaveBeenCalledWith({
    envID: 'env',
    userId: 'user',
    isArchived: false,
  });
  expect(screen.getByRole('link', { name: 'Agent' }).getAttribute('href')).toBe(
    '/env/staging/apps/my%20agent',
  );
  expect(within(screen.getByRole('table')).getByText('Success')).toBeTruthy();
  expect(screen.queryByText('External')).toBeNull();
  expect(screen.queryByText('Monthly free compute allowance')).toBeNull();
  const target = screen
    .getByText('Start manually')
    .closest('[tabindex]') as HTMLElement;
  target.scrollIntoView = vi.fn();
  expect(target.closest('details')?.open).toBe(false);
  fireEvent.click(screen.getByRole('button', { name: 'Deploy app' }));
  expect(target.closest('details')?.open).toBe(true);
  expect(document.activeElement).toBe(target);
  expect(track).toHaveBeenCalledWith('deploy_clicked');
});

it('combines hosted app search and sync status and clears both filters', () => {
  vi.stubGlobal(
    'ResizeObserver',
    class {
      observe = vi.fn();
      disconnect = vi.fn();
    },
  );
  const app = { isDeployedOnInngest: true, functionCount: 2 };
  apps.mockReturnValueOnce({
    data: [
      {
        ...app,
        id: 'a',
        name: 'Agent',
        externalID: 'research',
        status: 'success',
      },
      {
        ...app,
        id: 'b',
        name: 'Billing',
        externalID: 'billing',
        status: 'error',
      },
    ],
  });
  render(
    <ComputeOverview
      tracking={{ accountID: 'acct', status: 'VERIFIED' }}
      envSlug="production"
    />,
  );
  fireEvent.change(screen.getByRole('searchbox'), {
    target: { value: ' RESEARCH ' },
  });
  expect(screen.getByText('Agent')).toBeTruthy();
  expect(screen.queryByText('Billing')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: /All statuses/ }));
  fireEvent.click(screen.getByRole('option', { name: 'Error' }));
  expect(screen.getByText('No matching apps.')).toBeTruthy();
  fireEvent.click(screen.getByText('Clear filters'));
  expect(screen.getByText('Billing')).toBeTruthy();
  expect(screen.getByText('Agent')).toBeTruthy();
});

it('does not show onboarding while loading or on a failed request', () => {
  apps
    .mockReturnValueOnce({})
    .mockReturnValueOnce({ error: new Error('failed') });
  const view = () => (
    <ComputeOverview
      tracking={{ accountID: 'acct', status: 'VERIFIED' }}
      envSlug="production"
    />
  );
  const { rerender } = render(view());
  expect(screen.getByRole('status')).toBeTruthy();
  expect(screen.queryByText('Get started')).toBeNull();
  rerender(view());
  expect(screen.getByRole('alert')).toBeTruthy();
  expect(screen.queryByText('Get started')).toBeNull();
});

it('copies the complete agent prompt separately from the manual command', () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal(
    'navigator',
    Object.create(navigator, { clipboard: { value: { writeText } } }),
  );
  render(
    <ComputeOverview
      tracking={{ accountID: 'acct', status: 'VERIFIED' }}
      envSlug="production"
    />,
  );
  const agent = screen.getByRole('region', { name: 'Start with an agent' });
  const prompt = within(agent).getByLabelText('Deployment prompt').textContent;
  expect(prompt).toContain('reference.md');
  expect(prompt).toContain('one way to trigger a function');
  fireEvent.click(within(agent).getByRole('button', { name: 'Copy' }));
  expect(writeText).toHaveBeenCalledWith(prompt);
  expect(track).toHaveBeenCalledWith('agent_prompt_copy_clicked');
  fireEvent.click(screen.getByText('npx inngest-cli@latest deploy'));
  expect(writeText).toHaveBeenLastCalledWith('npx inngest-cli@latest deploy');
  expect(track).toHaveBeenCalledWith('deploy_copy_clicked');
});
