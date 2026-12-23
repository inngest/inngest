import { useState } from 'react';
import { RiCheckboxCircleFill, RiExternalLinkLine } from '@remixicon/react';
import { toast } from 'sonner';

import { PermissionButton } from '../Button/PermissionButton';
import { Link } from '../Link';
import { useShared } from '../SharedContext/SharedContext';
import { useCancelRun } from '../SharedContext/useCancelRun';
import { useRerun } from '../SharedContext/useRerun';
import { OptionalTooltip } from '../Tooltip/OptionalTooltip';
import { CancelModal } from './CancelModal';

export type RunActions = {
  allowCancel?: boolean;
  runID: string;
  fnID?: string;
  isDurableEndpoint?: boolean;
};

export const Actions = ({ allowCancel, runID, fnID, isDurableEndpoint }: RunActions) => {
  const [rerunLoading, setRerunLoading] = useState(false);
  const [cancelLoading, setCancelLoading] = useState(false);
  const [cancelOpen, setCancelOpen] = useState(false);
  const { rerun } = useRerun();
  const { cancelRun } = useCancelRun();
  const { cloud, can } = useShared();
  const canRerun = !cloud || !!can?.('runs:write:rerun');
  const canCancel = !cloud || !!can?.('runs:write:cancel');

  return (
    <div className="flex flex-row items-center justify-end gap-2">
      <CancelModal
        runID={runID}
        open={canCancel && cancelOpen}
        onClose={() => setCancelOpen(false)}
      />
      {!isDurableEndpoint && (
        <PermissionButton
          allowed={canRerun}
          kind="primary"
          appearance="outlined"
          size="medium"
          label="Rerun"
          loading={rerunLoading}
          disabled={rerunLoading}
          onClick={async () => {
            setRerunLoading(true);
            const { data, error, redirect } = await rerun({ runID, fnID });

            if (error) {
              toast.error('Rerun failed. Please try again.');
            }

            if (data?.newRunID) {
              toast.success(
                <Link
                  size="medium"
                  href={redirect ?? ''}
                  iconBefore={
                    <RiCheckboxCircleFill className="bg-success dark:bg-success/40 text-success h-4 w-4 shrink-0" />
                  }
                  iconAfter={<RiExternalLinkLine className="h-4 w-4 shrink-0" />}
                  className="z-50 flex flex-row items-center gap-2"
                >
                  Successfully queued rerun
                </Link>
              );
            }
            setRerunLoading(false);
          }}
        />
      )}
      <OptionalTooltip tooltip={canCancel && !allowCancel && 'Only active runs can be cancelled'}>
        <PermissionButton
          allowed={canCancel}
          kind="danger"
          appearance="outlined"
          size="medium"
          iconSide="left"
          label="Cancel"
          loading={cancelLoading}
          disabled={!allowCancel || cancelLoading}
          onClick={async () => {
            if (cloud) {
              setCancelOpen(true);
              return;
            }

            setCancelLoading(true);

            const { data, error } = await cancelRun({ runID });
            if (error) {
              toast.error('Failed to cancel run');
            }
            if (data?.cancelRun?.id) {
              toast.success('Run cancelled!');
            }

            setCancelLoading(false);
          }}
        />
      </OptionalTooltip>
    </div>
  );
};
