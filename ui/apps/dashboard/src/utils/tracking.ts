import { useOrganization, useUser } from '@clerk/tanstack-react-start';

export const trackingReadyEvent = 'inngest:tracking-ready';

type TrackingUser = {
  external_id: string | null;
  email?: string;
  name: string | null;
  account_id?: unknown;
};

type BaseEventData = {
  v: string;
  user?: TrackingUser;
};

type TrackingEvent<T = Record<string, any>> = BaseEventData & {
  name: string;
  data: T;
};

export function useTrackingUser() {
  const { user } = useUser();
  const { organization } = useOrganization();

  if (!user || !organization) return undefined;

  return {
    external_id: user.externalId,
    email: user.primaryEmailAddress?.emailAddress,
    name: user.fullName,
    account_id: organization.publicMetadata.accountID,
  };
}

export function trackEvent({ name, data, user, v }: TrackingEvent): void {
  if (typeof window === 'undefined' || !window.inngest) return;

  const event = {
    name,
    data,
    user,
    v,
  };

  window.inngest.send(event);
}
