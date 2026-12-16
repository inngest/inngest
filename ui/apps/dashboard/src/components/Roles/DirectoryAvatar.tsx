import type { ReactNode } from 'react';
import { cn } from '@inngest/components/utils/classNames';

const colors = [
  'bg-success text-success',
  'bg-info text-info',
  'bg-warning text-warning',
];

export function DirectoryAvatar({
  index,
  children,
}: {
  index: number;
  children: ReactNode;
}) {
  return (
    <span
      aria-hidden="true"
      className={cn(
        'flex h-8 w-8 shrink-0 items-center justify-center rounded-full text-xs font-medium uppercase',
        colors[index % colors.length],
      )}
    >
      {children}
    </span>
  );
}
