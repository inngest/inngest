import { useEffect, useState } from 'react';

import { getSignupMetadata } from './signupAttribution';

// GTM can write GA, click and ad pixel cookies after the auth form mounts, in
// any order, so keep reading for the whole window rather than stopping once
// the Google IDs are present.
const REFRESH_INTERVAL_MS = 1000;
const MAX_REFRESHES = 20;

const isSameRecord = (a: Record<string, string>, b: Record<string, string>) => {
  const aKeys = Object.keys(a);
  return (
    aKeys.length === Object.keys(b).length &&
    aKeys.every((key) => a[key] === b[key])
  );
};

export const useSignupMetadata = (): Record<string, string> => {
  const [metadata, setMetadata] = useState(getSignupMetadata);

  useEffect(() => {
    const refresh = () => {
      const next = getSignupMetadata();
      setMetadata((prev) => (isSameRecord(prev, next) ? prev : next));
    };

    refresh();

    let refreshes = 0;
    const timer = window.setInterval(() => {
      refreshes += 1;
      refresh();
      if (refreshes >= MAX_REFRESHES) window.clearInterval(timer);
    }, REFRESH_INTERVAL_MS);

    return () => window.clearInterval(timer);
  }, []);

  return metadata;
};
