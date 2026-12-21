import { ThreadsTable } from '@inngest/components/Agents/ThreadsTable';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import { ClientOnly, createFileRoute } from '@tanstack/react-router';

import { useThreads } from '@/components/Agents/useThreads';
import { pathCreator } from '@/utils/urls';

export const Route = createFileRoute('/_authed/env/$envSlug/threads/')({
  component: ThreadsPage,
});

function ThreadsPage() {
  const { envSlug } = Route.useParams();
  const navigate = Route.useNavigate();
  const { data, error, isPending, refetch } = useThreads();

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
              getThreadHref={({ thread }) =>
                pathCreator.thread({ envSlug, thread })
              }
              onOpen={({ thread }) =>
                navigate({ to: pathCreator.thread({ envSlug, thread }) })
              }
            />
          )}
        </div>
      </ClientOnly>
    </>
  );
}
