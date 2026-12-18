import { CancelFunctionModal } from '@/components/Functions/CancelFunction/CancelFunctionModal';
import { PauseFunctionModal } from '@/components/Functions/PauseFunction/PauseModal';
import { FunctionTriggerTypes } from '@/gql/graphql';
import { useEnvironment } from '@/components/Environments/environment-context';
import { useBooleanFlag } from '@/components/FeatureFlags/hooks';
import { useFunction } from '@/queries/functions';
import { Header } from '@inngest/components/Header/Header';
import { InvokeModal } from '@inngest/components/InvokeButton';
import { Pill } from '@inngest/components/Pill';
import { RiHourglassLine, RiPauseCircleLine } from '@remixicon/react';
import { createFileRoute, Outlet } from '@tanstack/react-router';
import { useState } from 'react';
import { useInvokeRun } from '@inngest/components/SharedContext/useInvokeRun';
import { ArchivedAppBanner } from '@/components/Apps/ArchivedAppBanner';
import { ArchivedFuncBanner } from '@/components/Functions/ArchivedFuncBanner';
import NewReplayModal from '@/components/Replay/NewReplayModal';
import { ActionsMenu } from '@/components/Functions/ActionMenu';

export const Route = createFileRoute('/_authed/env/$envSlug/functions/$slug')({
  component: FunctionComponent,
});

function FunctionComponent() {
  const { slug, envSlug } = Route.useParams();
  const [invokeOpen, setInvokeOpen] = useState(false);
  const [pauseOpen, setPauseOpen] = useState(false);
  const [cancelOpen, setCancelOpen] = useState(false);
  const [replayOpen, setReplayOpen] = useState(false);

  const functionSlug = decodeURIComponent(slug);
  const isAIOverviewEnabled = useBooleanFlag('ai-overview-dashboard', false);
  const [{ data, error, fetching }] = useFunction({ functionSlug });
  const { invoke, canInvoke } = useInvokeRun();
  const env = useEnvironment();

  const fn = data?.workspace.workflow;
  const { isArchived = false, isPaused, isDraining } = fn ?? {};

  const doesFunctionAcceptPayload =
    fn?.triggers.some((trigger) => {
      return trigger.type == FunctionTriggerTypes.Event;
    }) ?? false;

  const externalAppID = data?.workspace.workflow?.app?.name;

  if (error) {
    throw error;
  }

  return (
    <>
      {externalAppID && <ArchivedAppBanner externalAppID={externalAppID} />}
      {fn && <ArchivedFuncBanner funcID={fn.id} />}
      {canInvoke && invokeOpen && (
        <InvokeModal
          doesFunctionAcceptPayload={doesFunctionAcceptPayload}
          isOpen={invokeOpen}
          onCancel={() => setInvokeOpen(false)}
          onConfirm={async (payload) => {
            await invoke({ functionSlug, ...payload });
            setInvokeOpen(false);
          }}
        />
      )}
      {fn && pauseOpen && (
        <PauseFunctionModal
          functionID={fn.id}
          functionName={fn.name}
          isPaused={fn.isPaused}
          isOpen={pauseOpen}
          onClose={() => setPauseOpen(false)}
        />
      )}
      {cancelOpen && (
        <CancelFunctionModal
          envID={env.id}
          functionSlug={functionSlug}
          isOpen={cancelOpen}
          onClose={() => setCancelOpen(false)}
        />
      )}
      {replayOpen && fn && (
        <NewReplayModal
          isOpen={replayOpen}
          functionID={fn.id}
          functionSlug={functionSlug}
          onClose={() => setReplayOpen(false)}
        />
      )}
      <Header
        breadcrumb={[
          { text: 'Functions', href: `/env/${envSlug}/functions` },
          { text: fn?.name || 'Function' },
        ]}
        infoIcon={
          (isPaused || isDraining) && (
            <div className="flex items-center gap-2">
              {isPaused && (
                <Pill
                  kind="warning"
                  icon={<RiPauseCircleLine className="h-4 w-4" />}
                  iconSide="left"
                >
                  Paused
                </Pill>
              )}
              {isDraining && (
                <Pill
                  kind="warning"
                  icon={<RiHourglassLine className="h-4 w-4" />}
                  iconSide="left"
                >
                  Draining
                </Pill>
              )}
            </div>
          )
        }
        loading={fetching}
        action={
          <div className="flex flex-row items-center justify-end gap-2">
            <ActionsMenu
              showCancel={() => setCancelOpen(true)}
              showInvoke={() => setInvokeOpen(true)}
              showPause={() => setPauseOpen(true)}
              showReplay={() => setReplayOpen(true)}
              archived={isArchived}
              paused={isPaused}
            />
          </div>
        }
        tabs={[
          {
            children: 'Dashboard',
            href: `/env/${envSlug}/functions/${encodeURIComponent(slug)}`,
            exactRouteMatch: true,
          },
          {
            children: 'Runs',
            href: `/env/${envSlug}/functions/${encodeURIComponent(slug)}/runs`,
          },
          {
            children: 'Replays',
            href: `/env/${envSlug}/functions/${encodeURIComponent(
              slug,
            )}/replays`,
          },
          {
            children: 'Cancellations',
            href: `/env/${envSlug}/functions/${encodeURIComponent(
              slug,
            )}/cancellations`,
          },
          ...(isAIOverviewEnabled.value
            ? [
                {
                  children: 'AI Overview',
                  href: `/env/${envSlug}/functions/${encodeURIComponent(
                    slug,
                  )}/ai`,
                },
              ]
            : []),
        ]}
      />
      <Outlet />
    </>
  );
}
