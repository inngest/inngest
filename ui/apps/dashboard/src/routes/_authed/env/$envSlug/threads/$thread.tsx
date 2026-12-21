import { ThreadView } from '@inngest/components/Agents/ThreadView';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import { ClientOnly, createFileRoute } from '@tanstack/react-router';

import { useThread } from '@/components/Agents/useThread';
import { pathCreator } from '@/utils/urls';

export const Route = createFileRoute('/_authed/env/$envSlug/threads/$thread')({
  component: ThreadPage,
});

function ThreadPage() {
  const { envSlug, thread: key } = Route.useParams();
  const { data, error, isPending, refetch } = useThread(key);

  return (
    <>
      <Header
        breadcrumb={[
          { text: 'Threads', href: pathCreator.threads({ envSlug }) },
          { text: key },
        ]}
        loading={isPending}
      />
      <ClientOnly>
        <div className="bg-canvasBase min-h-0 flex-1 overflow-hidden">
          {error ? (
            <ErrorCard error={error} reset={() => refetch()} />
          ) : data ? (
            <ThreadView
              thread={data}
              getRunHref={(runID) => pathCreator.runPopout({ envSlug, runID })}
            />
          ) : isPending ? null : (
            <p className="text-muted p-6 text-sm">
              No runs found for this thread.
            </p>
          )}
        </div>
      </ClientOnly>
    </>
  );
}
