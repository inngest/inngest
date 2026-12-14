import { Fragment, useState, type ReactNode } from 'react';
import { useOrganization, useUser } from '@clerk/tanstack-react-start';
import { Textarea } from '@inngest/components/Forms/Textarea';
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from '@inngest/components/Popover';
import { PermissionButton } from '@inngest/components/Button/PermissionButton';
import { usePermissions } from '@/queries/usePermissions';
import { RiCheckLine } from '@remixicon/react';
import { toast } from 'sonner';

import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';

const feedbackLimit = 10_000;

type Props = {
  // Element rendered as the popover trigger (asChild), e.g. a bottom-bar link
  // or a floating icon button. Lets multiple entry points share one dialog.
  trigger: ReactNode;
  align?: 'start' | 'center' | 'end';
  side?: 'top' | 'bottom' | 'left' | 'right';
  // Renders a leading "|" divider before the trigger (used in the bottom bar).
  leadingDivider?: boolean;
};

export default function FeedbackPopover({
  trigger,
  align = 'start',
  side = 'top',
  leadingDivider = false,
}: Props) {
  const can = usePermissions();
  const canSubmit = can('feedback:write:create');
  const apiFetch = useInngestAPIFetch();
  const { user } = useUser();
  const { organization } = useOrganization();

  const [open, setOpen] = useState(false);
  const [feedback, setFeedback] = useState('');
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [sent, setSent] = useState(false);
  const feedbackLength = Array.from(feedback.trim()).length;
  const exceedsLimit = feedbackLength > feedbackLimit;

  // Cloud-only: user + organization come from Clerk, which is absent in
  // self-hosted/marketplace mode.
  if (!user || !organization) return null;

  // Typing again after a send readies the box for the next submission.
  const onChangeFeedback = (value: string) => {
    setFeedback(value);
    if (sent) setSent(false);
  };

  const onSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (
      !canSubmit ||
      !feedback.trim() ||
      exceedsLimit ||
      !user ||
      !organization ||
      isSubmitting
    )
      return;

    setIsSubmitting(true);

    try {
      const result = await apiFetch('/v2/feedback', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          operation: window.location.pathname.slice(0, 200),
          feedback,
        }),
      });

      if (result.ok) {
        // Keep the popover open with a cleared box so more feedback can be sent.
        setFeedback('');
        setSent(true);
        toast.success('Feedback sent successfully.');
      } else {
        const body = await result.json();
        toast.error(body.errors?.[0]?.message ?? 'Could not submit feedback.');
      }
    } catch {
      toast.error(
        'Could not confirm feedback submission. Retrying may send it twice.',
      );
    } finally {
      setIsSubmitting(false);
    }
  };

  return (
    <Fragment>
      {leadingDivider && <span className="text-disabled">|</span>}
      <Popover
        open={open}
        onOpenChange={(next) => {
          setOpen(next);
          if (!next) {
            setFeedback('');
            setSent(false);
          }
        }}
      >
        <PopoverTrigger asChild>{trigger}</PopoverTrigger>
        <PopoverContent align={align} side={side} className="w-[380px] p-4">
          <form onSubmit={onSubmit} className="flex flex-col gap-3">
            <p className="text-basis text-sm font-medium">Feedback</p>
            <Textarea
              value={feedback}
              onChange={onChangeFeedback}
              placeholder="Share your feedback…"
              rows={5}
              required
            />
            <p
              className={`text-xs ${
                exceedsLimit ? 'text-error' : 'text-muted'
              }`}
            >
              {feedbackLength.toLocaleString('en-US')} / 10,000 characters
            </p>
            {sent && (
              <p className="text-success flex items-center gap-1 text-xs">
                <RiCheckLine className="h-3.5 w-3.5" />
                We've got your feedback. Feel free to send more!
              </p>
            )}
            <div className="flex items-center justify-between gap-3">
              <PermissionButton
                allowed={canSubmit}
                type="submit"
                kind="primary"
                label="Submit"
                loading={isSubmitting}
                disabled={!feedback.trim() || exceedsLimit}
              />
            </div>
          </form>
        </PopoverContent>
      </Popover>
    </Fragment>
  );
}
