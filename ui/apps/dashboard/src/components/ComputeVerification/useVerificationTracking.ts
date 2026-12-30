import {
  trackEvent,
  trackingReadyEvent,
  useTrackingUser,
} from '@/utils/tracking';
import type { EntrySource } from './types';

/** The verify page's steps, in order, so the funnel shows where people stop. */
export type VerificationStep =
  | 'opened'
  | 'started'
  | 'request_access_clicked'
  | 'phone_failed'
  | 'card_viewed'
  | 'code_sent'
  | 'phone_verified'
  | 'card_submitted'
  | 'verified';

/**
 * Returns a function that records a step of verifying accountID as
 * `app/compute.verification.<step>`, like the compute discovery events. Steps
 * are recorded only while the browser has that account selected, and wait
 * for tracking to start when it hasn't yet.
 */
export function useVerificationTracking(
  accountID: string,
  source: EntrySource,
) {
  const user = useTrackingUser();
  return (step: VerificationStep, details?: Record<string, string>) => {
    if (!user || user.account_id !== accountID) return;
    const send = () =>
      trackEvent({
        name: `app/compute.verification.${step}`,
        user,
        data: { account_id: accountID, source, ...details },
        v: '2026-12-16.1',
      });
    if (window.inngest) send();
    else window.addEventListener(trackingReadyEvent, send, { once: true });
  };
}
