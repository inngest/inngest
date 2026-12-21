import { ThreadsTable } from '@inngest/components/Agents/ThreadsTable';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import {
  ClientOnly,
  createFileRoute,
  useNavigate,
} from '@tanstack/react-router';

import { useThreads } from '@/components/Agents/useThreads';
import { pathCreator } from '@/utils/pathCreator';

export const Route = createFileRoute('/_dashboard/threads/')({
  component: ThreadsPage,
});

function ThreadsPage() {
  const { data, error, isPending, refetch } = useThreads();
  const navigate = useNavigate();

  return (
    <>
      <Header breadcrumb={[{ text: 'Threads' }]} />
      <ClientOnly>
        <div className="bg-canvasBase flex-1 overflow-y-auto">
          {error ? (
            <ErrorCard error={error} reset={() => refetch()} />
          ) : (
            <ThreadsTable
              threads={data ?? []}
              isLoading={isPending}
              getThreadHref={({ thread }) => pathCreator.thread({ thread })}
              onOpen={({ thread }) =>
                navigate({ to: '/threads/$thread', params: { thread } })
              }
            />
          )}
        </div>
      </ClientOnly>
    </>
  );
}
