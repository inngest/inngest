import { Button } from '@inngest/components/Button';
import OrgAvatar from '../Layout/OrgAvatar';
import { completionCopy } from './copy';
import {
  ActionButton,
  ErrorMessage,
  Heading,
  Panel,
  NonUSNote,
  useAction,
  VerificationIcon,
} from './shared';
import type { VerificationActions, VerificationState } from './types';

type Props = { state: VerificationState; actions: VerificationActions };

export function IntroductionScreen({
  companyName,
  onStart,
  onRequestAccess,
}: {
  companyName: string;
  onStart: () => void;
  onRequestAccess?: () => void;
}) {
  return (
    <Panel>
      <VerificationIcon kind="lock" large />
      <Heading title="Verify your account">
        To help prevent abuse, we ask you to verify{' '}
        <strong className="break-words">{companyName}</strong> once before using
        Compute and Sandboxes. It takes about a minute.
      </Heading>
      <ol className="flex flex-col gap-4">
        {[
          [
            'Verify your phone',
            'You’ll need a US mobile number that can receive text messages.',
          ],
          ['Verify your card', 'You’ll need a US-issued credit or debit card.'],
        ].map(([title, detail], index) => (
          <li key={title} className="flex items-start gap-3">
            <span
              aria-hidden="true"
              className="bg-canvasSubtle flex h-6 w-6 shrink-0 items-center justify-center rounded-full text-xs"
            >
              {index + 1}
            </span>
            <div className="text-sm">
              <p className="text-basis font-medium">{title}</p>
              <p className="text-muted mt-1">{detail}</p>
            </div>
          </li>
        ))}
      </ol>
      <div className="border-subtle flex items-start justify-between gap-4 border-t pt-5">
        <p className="text-subtle text-sm">
          <strong className="text-basis mb-1 block font-medium">
            This is a verification check only.
          </strong>
          You won’t be charged for verification or while on the Free plan.
        </p>
        <span className="text-success shrink-0 text-xl font-medium">$0.00</span>
      </div>
      <ActionButton label="Start verification" onClick={onStart} />
      <NonUSNote onRequestAccess={onRequestAccess} />
    </Panel>
  );
}

export function EmailScreen({ state, actions }: Props) {
  const action = useAction(state.pending);
  return (
    <Panel>
      <VerificationIcon kind="email" />
      <Heading title="Verify your email">
        Verify your primary email in your profile before continuing. If you use
        a temporary email address, switch to another address.
      </Heading>
      <Button
        appearance="ghost"
        className="self-start px-0 text-sm"
        label="Manage email in your profile"
        disabled={action.pending}
        onClick={() => void action.run(actions.onManageEmail)}
      />
      <p className="text-muted text-xs">
        Once your email is verified, return here to continue.
      </p>
      {state.emailError && (
        <span role="status" className="sr-only">
          {state.emailError}
        </span>
      )}
      <ErrorMessage id="email-error">{action.error}</ErrorMessage>
      <ActionButton
        label="Continue verification"
        loading={action.pending}
        disabled={action.pending}
        onClick={() => void action.run(actions.onContinueEmail)}
      />
      {action.pending && (
        <span role="status" className="sr-only">
          Checking email…
        </span>
      )}
    </Panel>
  );
}

export function MismatchScreen({ state }: Props) {
  const origin = state.originatingAccount!;
  return (
    <Panel>
      <Heading title="Check your company and profile">
        This {state.entrySource === 'cli' ? 'deploy' : 'request'} is for{' '}
        {origin.companyName}. Select {origin.companyName} in the company
        switcher to continue. If you’re signed in with the wrong profile, switch
        it from the profile menu.
      </Heading>
      <div className="border-subtle flex flex-col gap-[18px] rounded border px-4 py-2.5">
        {[
          {
            label:
              state.entrySource === 'cli' ? 'In terminal' : 'Original request',
            account: origin,
          },
          { label: 'In browser', account: state.selectedAccount },
        ].map(({ label, account }) => (
          <div key={label} className="flex flex-col gap-1.5">
            <p className="text-muted text-[11px] leading-4">{label}</p>
            <div className="flex items-center gap-2">
              <OrgAvatar
                size="lg"
                profile={{
                  orgName: account.companyName,
                  displayName: account.displayName,
                  orgProfilePic: null,
                  userProfilePic: null,
                  isMarketplace: false,
                  marketplace: null,
                }}
              />
              <div className="flex min-w-0 flex-col gap-0.5">
                <p className="text-basis break-words text-sm">
                  {account.companyName}
                </p>
                <p className="text-muted break-all text-xs">
                  {account.maskedEmail}
                </p>
              </div>
            </div>
          </div>
        ))}
      </div>
    </Panel>
  );
}

export function CompletionScreen({ state, actions }: Props) {
  const copy = completionCopy[state.entrySource];
  return (
    <div className="flex flex-col items-center gap-6 pt-8 text-center">
      <VerificationIcon kind="success" />
      <Heading title="Account verified">{copy.description}</Heading>
      {copy.label && (
        <ActionButton
          className="text-sm"
          label={copy.label}
          onClick={actions.onReturn}
        />
      )}
    </div>
  );
}

const blockedCopy = {
  'rate-limited': {
    icon: 'timer',
    title: 'Too many verification attempts',
    description:
      'Too many attempts. Try again later. Your completed checks are saved.',
    label: 'Try again',
  },
  finalizing: {
    icon: 'timer',
    title: 'Finish verification',
    description:
      'Your checks have passed, but account verification has not completed. Try again to finish.',
    label: 'Finish verification',
  },
  'early-access-unavailable': {
    icon: 'calendar',
    title: 'Compute is in early access',
    description:
      'Compute and Sandboxes are available to select accounts. Contact us if you’re interested.',
    label: 'Contact us',
  },
  locked: {
    icon: 'lock',
    title: 'Too many verification attempts',
    description:
      'Verification is locked for this account. Contact support if you think this is a mistake.',
    label: 'Contact support',
  },
  unavailable: {
    icon: 'timer',
    title: 'Verification is temporarily unavailable',
    description:
      'We couldn’t complete the check. Your completed checks are saved. Try again later.',
    label: 'Try again',
  },
  suspended: {
    icon: 'suspended',
    title: 'Compute and Sandboxes are suspended',
    description:
      'This account’s access has been suspended. Contact support if you think this is a mistake.',
    label: 'Contact support',
  },
  'admin-required': {
    icon: 'lock',
    title: 'Ask an admin to verify',
    description: 'An account admin needs to complete verification.',
    label: 'Back to dashboard',
  },
} as const;

export function BlockedScreen({
  state,
  actions,
  screen,
}: Props & { screen: keyof typeof blockedCopy }) {
  const copy = blockedCopy[screen];
  const action = useAction(state.pending);
  const handler = ['unavailable', 'rate-limited', 'finalizing'].includes(screen)
    ? actions.onRetry
    : screen === 'admin-required'
    ? actions.onReturn
    : actions.onContactSupport;
  return (
    <Panel>
      <VerificationIcon kind={copy.icon} large />
      <Heading small title={copy.title}>
        {copy.description}
      </Heading>
      <ErrorMessage id="blocked-error">{action.error}</ErrorMessage>
      <ActionButton
        label={copy.label}
        loading={action.pending}
        disabled={action.pending}
        onClick={() => void action.run(handler)}
      />
    </Panel>
  );
}
