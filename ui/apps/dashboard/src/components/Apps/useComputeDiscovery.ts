import { useEffect, useRef } from 'react';
import {
  trackEvent,
  trackingReadyEvent,
  useTrackingUser,
} from '@/utils/tracking';

export type ComputeTracking = {
  accountID: string;
  status: 'REQUIRED' | 'VERIFIED';
};

export function useComputeDiscovery(
  surface:
    | 'apps_empty'
    | 'sync_new'
    | 'cloud_onboarding'
    | 'apps_list'
    | 'compute_overview',
  envSlug: string,
  tracking?: ComputeTracking,
  context?: Record<string, string>,
) {
  const { accountID, status } = tracking ?? {};
  const user = useTrackingUser();
  const section = useRef<HTMLElement>(null);
  const seen = useRef(false);
  useEffect(() => {
    const element = section.current;
    if (
      !accountID ||
      !element ||
      !user ||
      user.account_id !== accountID ||
      seen.current
    )
      return;
    let visible = false;
    function recordImpression() {
      if (!visible || seen.current || !window.inngest) return;
      seen.current = true;
      trackEvent({
        name: 'app/compute.discovery.viewed',
        user,
        data: {
          account_id: accountID,
          ...context,
          surface,
          environment: envSlug,
          verification_status: status,
        },
        v: '2026-12-08.1',
      });
      observer.disconnect();
    }
    const observer = new IntersectionObserver((entries) => {
      visible = entries.some((entry) => entry.isIntersecting);
      recordImpression();
    });
    observer.observe(element);
    window.addEventListener(trackingReadyEvent, recordImpression);
    return () => {
      observer.disconnect();
      window.removeEventListener(trackingReadyEvent, recordImpression);
    };
  }, [accountID, envSlug, status, user, surface, context]);

  function track(action: string, details?: Record<string, string>) {
    if (!accountID || !user || user.account_id !== accountID) return;
    trackEvent({
      name: 'app/compute.discovery.action',
      user,
      data: {
        account_id: accountID,
        ...context,
        surface,
        environment: envSlug,
        verification_status: status,
        action,
        ...details,
      },
      v: '2026-12-08.1',
    });
  }

  return { section, track };
}
