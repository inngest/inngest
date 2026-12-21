import { ThreadView, scopePath } from '@inngest/components/Agents/ThreadView';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import { ClientOnly, createFileRoute } from '@tanstack/react-router';

import { useThread } from '@/components/Agents/useThread';
import { pathCreator } from '@/utils/pathCreator';

export const Route = createFileRoute('/_dashboard/threads/$thread')({
  component: ThreadPage,
  validateSearch: (search: Record<string, unknown>): { scope?: string } => ({
    scope: typeof search.scope === 'string' ? search.scope : undefined,
  }),
});

function ThreadPage() {
  const { thread: key } = Route.useParams();
  const { scope } = Route.useSearch();
  const navigate = Route.useNavigate();
  const { data, error, isPending, refetch } = useThread(key);
  // Each agent thread opened on the way down is a crumb to go back out by.
  const path = data
    ? scopePath(data, scope)
    : [{ scope: undefined, label: key }];
  const href = (step: string | undefined) =>
    `${pathCreator.thread({ thread: key })}${
      step ? `?scope=${encodeURIComponent(step)}` : ''
    }`;

  return (
    <>
      <Header
        breadcrumb={[
          { text: 'Threads', href: pathCreator.threads() },
          ...path.map((step, index) =>
            index === path.length - 1
              ? { text: step.label }
              : { text: step.label, href: href(step.scope) },
          ),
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
              scope={scope}
              onScopeChange={(next) => navigate({ search: { scope: next } })}
              getRunHref={(runID) => pathCreator.runPopout({ runID })}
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
