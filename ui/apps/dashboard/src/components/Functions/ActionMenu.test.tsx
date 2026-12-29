// @vitest-environment jsdom
import { TooltipProvider } from '@inngest/components/Tooltip';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { PermissionProvider } from '@/queries/usePermissions';
import { ActionsMenu } from './ActionMenu';

const mocks = vi.hoisted(() => ({
  enabled: true,
  permissions: [] as string[],
  refresh: vi.fn(),
}));

vi.mock('@/components/FeatureFlags/hooks', () => ({
  useBooleanFlag: () => ({ value: mocks.enabled, isReady: true }),
}));
vi.mock('urql', () => ({
  useQuery: () => [
    { data: { session: { permissions: mocks.permissions } } },
    mocks.refresh,
  ],
}));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it('keeps the menu visible, updates individual actions, and restores legacy behavior when disabled', async () => {
  vi.stubGlobal(
    'ResizeObserver',
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const showInvoke = vi.fn();
  const menu = (paused = false) => (
    <TooltipProvider delayDuration={0}>
      <PermissionProvider>
        <ActionsMenu
          paused={paused}
          showInvoke={showInvoke}
          showPause={vi.fn()}
          showCancel={vi.fn()}
          showReplay={vi.fn()}
        />
      </PermissionProvider>
    </TooltipProvider>
  );
  const { rerender } = render(menu());
  fireEvent.keyDown(screen.getByRole('button', { name: 'All actions' }), {
    key: 'Enter',
  });
  const invoke = () => screen.getByRole('menuitem', { name: 'Invoke' });
  const items = await screen.findAllByRole('menuitem');
  expect(items).toHaveLength(4);
  expect(items.every((item) => item.hasAttribute('data-disabled'))).toBe(true);
  fireEvent.pointerMove(invoke(), { pointerType: 'mouse' });
  expect((await screen.findByRole('tooltip')).textContent).toContain(
    "Your role doesn't allow this action.",
  );
  fireEvent.click(invoke());
  expect(showInvoke).not.toHaveBeenCalled();

  mocks.permissions = ['functions:write:invoke'];
  rerender(menu());
  expect(invoke().hasAttribute('data-disabled')).toBe(false);
  expect(
    screen
      .getByRole('menuitem', { name: 'Replay' })
      .hasAttribute('data-disabled'),
  ).toBe(true);

  mocks.enabled = false;
  mocks.permissions = [];
  rerender(menu(true));
  expect(invoke().hasAttribute('data-disabled')).toBe(true);
  rerender(menu());
  expect(
    screen
      .getAllByRole('menuitem')
      .some((item) => item.hasAttribute('data-disabled')),
  ).toBe(false);
  fireEvent.focus(window);
  expect(mocks.refresh).not.toHaveBeenCalled();
  fireEvent.click(invoke());
  expect(showInvoke).toHaveBeenCalledOnce();
});
