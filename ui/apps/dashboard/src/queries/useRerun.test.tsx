// @vitest-environment jsdom
import { renderHook } from '@testing-library/react';
import { expect, it, vi } from 'vitest';
import { RerunDocument } from '@/gql/graphql';
import { useRerun } from './useRerun';

const byRun = vi.fn();
const byFunction = vi.fn();

vi.mock('urql', () => ({
  useMutation: (document: unknown) => [
    null,
    document === RerunDocument ? byRun : byFunction,
  ],
}));
vi.mock('@/components/Environments/environment-context', () => ({
  useEnvironment: () => ({ id: 'env', slug: 'test' }),
}));
vi.mock('@/utils/urls', () => ({
  pathCreator: {
    runPopout: ({ runID }: { runID: string }) => '/runs/' + runID,
  },
}));

it('reruns by run ID when the role cannot read the function', async () => {
  byRun.mockResolvedValue({ data: { rerun: 'new' } });
  const { result } = renderHook(useRerun);
  const rerun = await result.current({ runID: 'original' });
  expect(byRun).toHaveBeenCalledWith({
    envID: 'env',
    runID: 'original',
    fromStep: null,
  });
  expect(byFunction).not.toHaveBeenCalled();
  expect(rerun.redirect).toBe('/runs/new');
});
