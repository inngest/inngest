// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { ComputeConsentPreview } from './ComputeConsentPreview';

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
function click(name: string) {
  fireEvent.click(screen.getByRole('button', { name }));
}
it('previews consent without sending a device decision', () => {
  const fetch = vi.fn();
  vi.stubGlobal('fetch', fetch);
  render(<ComputeConsentPreview />);
  expect(screen.getByText('Production')).toBeTruthy();
  expect(screen.getByText('In 30 days')).toBeTruthy();
  click('Approve access');
  expect(screen.getByText('Inngest CLI connected')).toBeTruthy();
  expect(fetch).not.toHaveBeenCalled();
});
it('shows only selected grants and avoids suggesting deployment after removing Compute', () => {
  render(<ComputeConsentPreview />);
  click('Customize permissions');
  expect(
    screen.getByRole('radio', {
      name: 'Inngest Compute: Write',
      checked: true,
    }),
  ).toBeTruthy();
  click('No permissions');
  expect(
    (screen.getByText('Approve access').closest('button') as HTMLButtonElement)
      .disabled,
  ).toBe(true);
  fireEvent.click(screen.getByLabelText('Apps: Read'));
  click('Approve access');
  expect(screen.getByText('Apps')).toBeTruthy();
  expect(screen.queryByText(/deploy your app/)).toBeNull();
});
it('restores the preset and allows cancellation', () => {
  render(<ComputeConsentPreview />);
  click('Customize permissions');
  click('Write all');
  click('Reset to Compute preset');
  expect(screen.queryByRole('radio')).toBeNull();
  click('Cancel');
  expect(screen.getByText('Connection cancelled')).toBeTruthy();
});
