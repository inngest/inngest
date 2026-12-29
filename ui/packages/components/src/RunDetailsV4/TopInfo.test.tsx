import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { toast } from 'sonner';
import { afterEach, expect, it, vi } from 'vitest';

import { SharedProvider } from '../SharedContext/SharedContext';
import { TooltipProvider } from '../Tooltip/Tooltip';
import { TopInfo } from './TopInfo';

vi.mock('sonner', () => ({ toast: { success: vi.fn() } }));
vi.mock('../utils/useDevServer', () => ({ useDevServer: () => ({}) }));
vi.mock('./Tabs', () => ({ Tabs: () => null }));
vi.mock('@inngest/components/CodeBlock', () => ({
  CodeBlock: Object.assign(() => null, { Wrapper: () => null }),
}));

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
});

function renderRun(permissions: string[], cloud = true) {
  const invokeRun = vi.fn();
  render(
    <QueryClientProvider client={new QueryClient()}>
      <SharedProvider
        handlers={{ cloud, can: (permission) => permissions.includes(permission), invokeRun }}
      >
        <div id="modals" />
        <TooltipProvider delayDuration={0}>
          <TopInfo getTrigger={() => new Promise(() => {})} slug="process-order" runID="run" />
        </TooltipProvider>
      </SharedProvider>
    </QueryClientProvider>
  );
  const button = screen.getByRole('button', { name: 'Invoke' });
  fireEvent.click(button);
  return { button, invokeRun };
}

it('explains disabled Invoke even if rerun is allowed', async () => {
  const { button, invokeRun } = renderRun(['runs:write:rerun']);
  expect(button.hasAttribute('disabled')).toBe(true);
  expect(screen.queryByRole('dialog', { hidden: true })).toBeNull();
  expect(invokeRun).not.toHaveBeenCalled();
  vi.stubGlobal(
    'ResizeObserver',
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    }
  );
  fireEvent.focus(button.parentElement!);
  expect((await screen.findByRole('tooltip')).textContent).toContain(
    "Your role doesn't allow this action."
  );
});

it('keeps the dialog open on a partial GraphQL error and only confirms an accepted retry', async () => {
  const { invokeRun } = renderRun(['functions:write:invoke']);
  const data = { invokeFunction: null };
  invokeRun
    .mockResolvedValueOnce({ data, error: new Error('forbidden') })
    .mockResolvedValueOnce({ data });
  const submit = await screen.findByRole('button', { name: 'Invoke Function', hidden: true });
  fireEvent.click(submit);
  await screen.findByText('forbidden');
  expect(toast.success).not.toHaveBeenCalled();
  fireEvent.click(submit);
  await waitFor(() => expect(toast.success).toHaveBeenCalledWith('Function invoked'));
  expect(invokeRun).toHaveBeenCalledTimes(2);
});

it('allows local Dev Server invocation without dashboard permissions', async () => {
  renderRun([], false);
  expect(await screen.findByRole('dialog', { hidden: true })).toBeTruthy();
});
