import { ThreadView } from '@inngest/components/Agents/ThreadView';
import { shortThreadKey } from '@inngest/components/Agents/threadShared';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import { ClientOnly, createFileRoute } from '@tanstack/react-router';

import { useThread } from '@/components/Agents/useThread';
import { shortError } from '@/components/Agents/useThreads';
import { pathCreator } from '@/utils/pathCreator';

export const Route = createFileRoute('/_dashboard/threads/$thread')({
  component: ThreadPage,
});

function ThreadPage() {
  const { thread: key } = Route.useParams();
  const { data, error, isPending, refetch } = useThread(key);

  return (
    <>
      <Header
        breadcrumb={[
          { text: 'Threads', href: pathCreator.threads() },
          { text: shortThreadKey(key) },
        ]}
        loading={isPending}
      />
      <ClientOnly>
        <div className="bg-canvasBase min-h-0 flex-1 overflow-hidden">
          {error && !data ? (
            <ErrorCard error={shortError(error)} reset={() => refetch()} />
          ) : data ? (
            <ThreadView
              key={key}
              thread={data}
              getRunHref={(runID) => pathCreator.runPopout({ runID })}
              getThreadHref={(thread) => pathCreator.thread({ thread })}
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
