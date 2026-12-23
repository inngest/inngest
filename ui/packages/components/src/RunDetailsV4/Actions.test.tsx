import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';

import { SharedProvider } from '../SharedContext/SharedContext';
import { TooltipProvider } from '../Tooltip/Tooltip';
import { Actions } from './Actions';

vi.mock('./CancelModal', () => ({ CancelModal: () => null }));
afterEach(cleanup);

it.each([
  { cloud: true, permissions: [], rerun: false, cancel: false },
  { cloud: true, permissions: ['runs:write:rerun'], rerun: true, cancel: false },
  {
    cloud: true,
    permissions: ['runs:write:rerun', 'runs:write:cancel'],
    rerun: true,
    cancel: true,
  },
  { cloud: false, permissions: [], rerun: true, cancel: true },
])(
  'checks run actions with $permissions (cloud=$cloud)',
  ({ cloud, permissions, rerun, cancel }) => {
    render(
      <SharedProvider
        handlers={{
          cloud,
          can: (p) => permissions.includes(p),
          rerun: vi.fn(),
          cancelRun: vi.fn(),
        }}
      >
        <TooltipProvider>
          <Actions allowCancel runID="run" />
        </TooltipProvider>
      </SharedProvider>
    );
    expect(screen.getByRole('button', { name: 'Rerun' }).hasAttribute('disabled')).toBe(!rerun);
    expect(screen.getByRole('button', { name: 'Cancel' }).hasAttribute('disabled')).toBe(!cancel);
  }
);
