import { expect, it } from 'vitest';

import { EnvironmentType, getEnvironmentSwitchPath } from './environments';

const branch = {
  slug: 'preview',
  type: EnvironmentType.BranchChild,
  hasParent: true,
};

it.each(['/compute', '/compute/secrets'])(
  'opens the branch home when switching from %s',
  (path) => {
    expect(getEnvironmentSwitchPath(branch, path)).toBe('/env/preview/');
    const parent = {
      slug: 'branches',
      type: EnvironmentType.BranchParent,
      hasParent: false,
    };
    expect(getEnvironmentSwitchPath(parent, path)).toBe('/env/branches/');
  },
);

it.each([EnvironmentType.Production, EnvironmentType.Test])(
  'preserves the Compute tab in %s',
  (type) => {
    const env = { slug: 'target', type, hasParent: false };
    expect(getEnvironmentSwitchPath(env, '/compute')).toBe(
      '/env/target/compute',
    );
    expect(getEnvironmentSwitchPath(env, '/compute/secrets')).toBe(
      '/env/target/compute/secrets',
    );
  },
);

it('preserves other paths when switching to a branch', () => {
  expect(getEnvironmentSwitchPath(branch, '/functions')).toBe(
    '/env/preview/functions',
  );
});
