import { useEffect, useState } from 'react';
import type { ClientFeatureFlagKey } from '@inngest/components/SharedContext/clientFeatureFlags.js';
import type { BooleanFlag } from '@inngest/components/SharedContext/useBooleanFlag.js';

import { createDevServerURL } from './useFeatureFlags';

// The last answer, so that a page mounted later does not draw a blank first.
let known: Record<string, boolean> | undefined;

export const useBooleanFlag = (
  flag: ClientFeatureFlagKey,
  defaultValue: boolean = false,
): BooleanFlag => {
  const [featureFlags, setFeatureFlags] = useState(known ?? {});
  const [loading, setLoading] = useState(!known);

  const loadFeatureFlags = async () => {
    try {
      const response = await fetch(createDevServerURL('/dev'));
      if (!response.ok) {
        throw new Error('feature flag response not ok');
      }
      const data = await response.json();
      known = data.features || {};
      setFeatureFlags(data.features || {});
    } catch (err) {
      console.error('error fetching feature flags', err);
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => void loadFeatureFlags(), []);

  return { isReady: !loading, value: featureFlags[flag] ?? defaultValue };
};
