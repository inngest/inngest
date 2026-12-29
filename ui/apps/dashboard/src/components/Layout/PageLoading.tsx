import { Skeleton } from '@inngest/components/Skeleton/Skeleton';

export function PageLoading() {
  return (
    <div
      className="flex min-h-full items-center justify-center p-8"
      role="status"
      aria-label="Loading"
    >
      <Skeleton className="h-8 w-40" />
    </div>
  );
}
