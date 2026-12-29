import { useCopyToClipboard } from '@inngest/components/hooks/useCopyToClipboard';
import { ComputeLabel } from './ComputeLabel';
import type { ReactNode } from 'react';
import { CopyButton } from '@inngest/components/CopyButton';

type Item = { label: string; value: string; icon: ReactNode; copy?: boolean };

function SummaryCard({ label, value, icon, copy }: Item) {
  const { isCopying, handleCopyClick } = useCopyToClipboard();
  return (
    <div className="border-subtle bg-canvasBase min-w-0 rounded-lg border px-5 py-4">
      <dt className="text-muted mb-2 flex items-center gap-2 text-sm">
        {icon}
        <ComputeLabel label={label} />
      </dt>
      <dd className="flex min-h-7 items-center gap-2">
        <span
          className={
            copy
              ? 'truncate font-mono text-base'
              : 'text-base font-medium tabular-nums'
          }
          title={value}
        >
          {value}
        </span>
        {copy && (
          <CopyButton
            iconOnly
            size="small"
            ariaLabel={'Copy ' + label}
            code={value}
            isCopying={isCopying}
            handleCopyClick={handleCopyClick}
          />
        )}
      </dd>
    </div>
  );
}
export function SummaryCards({ items }: { items: Item[] }) {
  return (
    <dl className="grid gap-3 [@container(min-width:720px)]:grid-cols-3">
      {items.map((item) => (
        <SummaryCard key={item.label} {...item} />
      ))}
    </dl>
  );
}
