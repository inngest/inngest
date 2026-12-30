import { cardErrors } from './copy';
import {
  ActionButton,
  ErrorMessage,
  Heading,
  NonUSNote,
  Panel,
  useAction,
} from './shared';
import { VerificationSteps } from './VerificationSteps';
import type { VerificationProps } from './types';

export function CardScreen({
  state,
  actions,
  renderCardFields,
  cardReady = false,
}: VerificationProps) {
  const action = useAction(state.pending);
  const error =
    action.error ?? (state.cardError ? cardErrors[state.cardError] : undefined);
  return (
    <Panel>
      <VerificationSteps phone={state.phone} card={state.card} />
      <Heading step={2} title="Verify a card">
        Use a US-issued credit or debit card. Stripe handles verification.
      </Heading>
      <div className="border-subtle bg-canvasSubtle flex items-center justify-between gap-3 rounded-md border p-4">
        <div className="text-basis text-sm">
          <p className="font-medium">Verification only</p>
          <p className="mt-1">
            {state.isFreePlan === true
              ? 'You won’t be charged on the Free plan.'
              : 'You won’t be charged for verification.'}
          </p>
        </div>
        <p className="text-basis text-xl font-medium">$0.00</p>
      </div>
      <form
        className="flex flex-col gap-5"
        aria-busy={action.pending}
        onSubmit={(event) => {
          event.preventDefault();
          if (action.pending || !cardReady || !renderCardFields) return;
          void action.run(actions.onSubmitCard);
        }}
      >
        {renderCardFields ? (
          renderCardFields({
            disabled: action.pending,
            errorID: error ? 'card-error' : undefined,
          })
        ) : (
          <div
            className="border-subtle bg-canvasSubtle text-muted rounded border p-4 text-sm"
            role="status"
          >
            Card verification is unavailable. Try again later.
          </div>
        )}
        <ErrorMessage id="card-error">{error}</ErrorMessage>
        <p className="text-muted text-xs leading-4">
          {state.isFreePlan === false
            ? 'This card will become your default payment method. You can change it in Billing.'
            : 'On a paid plan, this card becomes your default payment method. You can change it in Billing.'}
        </p>
        <ActionButton
          type="submit"
          label={action.pending ? 'Verifying card…' : 'Verify card'}
          loading={action.pending}
          disabled={action.pending || !cardReady || !renderCardFields}
          aria-label={action.pending ? 'Verifying card' : 'Verify card'}
        />
        {action.pending && (
          <span role="status" className="sr-only">
            Verifying card…
          </span>
        )}
      </form>
      <NonUSNote cardOnly onRequestAccess={actions.onRequestAccess} />
    </Panel>
  );
}
