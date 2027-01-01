import {
  getButtonColors,
  getButtonSizeStyles,
} from '@inngest/components/Button/buttonStyles';
import { Link } from '@inngest/components/Link';
import { cn } from '@inngest/components/utils/classNames';
import { RiExternalLinkLine } from '@remixicon/react';
import {
  Heading,
  VerificationIcon,
} from '@/components/ComputeVerification/shared';
import { trackEvent, useTrackingUser } from '@/utils/tracking';

// Keep a single focusable link for both keyboard and pointer activation.
const actionStyles = cn(
  getButtonSizeStyles({ size: 'large', label: true }),
  'w-full justify-center rounded-md text-sm no-underline hover:no-underline',
);

type Request =
  | { kind: 'preview'; accountName: string }
  | { kind: 'recorded'; accountName: string; accountID: string };

// The caller must resolve a recorded request for the active account before
// mounting this screen. A denied deploy alone is not a request.
export function RequestConfirmation({ request }: { request: Request }) {
  const user = useTrackingUser();
  function track(action: 'dashboard_clicked' | 'hosting_options_clicked') {
    if (
      request.kind !== 'recorded' ||
      !user ||
      user.account_id !== request.accountID
    )
      return;
    trackEvent({
      name: 'app/compute.discovery.action',
      v: '2026-12-08.1',
      user,
      data: {
        account_id: request.accountID,
        surface: 'request_confirmation',
        action,
      },
    });
  }

  return (
    <section className="compute-verification flex w-full max-w-md flex-col items-center gap-6 pt-8 text-center">
      <VerificationIcon kind="success" />
      <Heading title="You’re on the list">
        <p className="break-words">
          We’ve received your request for {request.accountName} to get early
          access to Inngest Compute.
        </p>
      </Heading>
      <div className="flex w-full flex-col gap-2">
        <Link
          className={cn(
            actionStyles,
            getButtonColors({ kind: 'primary', appearance: 'solid' }),
          )}
          href="/"
          target="_self"
          onClick={() => track('dashboard_clicked')}
        >
          Go to dashboard
        </Link>
        <Link
          className={cn(
            actionStyles,
            getButtonColors({ kind: 'secondary', appearance: 'outlined' }),
          )}
          href="https://www.inngest.com/docs/durable-execution/deploying-functions/platforms?ref=compute-request-confirmation"
          iconAfter={<RiExternalLinkLine className="h-4 w-4" />}
          onClick={() => track('hosting_options_clicked')}
        >
          Explore other hosting options
        </Link>
      </div>
    </section>
  );
}
