import { Button } from '@inngest/components/Button';
import { RiCloseLine, RiExternalLinkLine } from '@remixicon/react';
import useLocalStorage from 'react-use/esm/useLocalStorage';

const guidePath = '/docs/durable-execution/deploying-functions/inngest-compute/quick-start';
const docsOrigin = import.meta.env.VITE_VERCEL_ENV === 'preview'
  ? 'https://website-git-docs-inngest-deploy-inngest.vercel.app'
  : 'https://www.inngest.com';

export function ComputeHostingCard({ dismissalKey }: { dismissalKey: string }) {
  const [dismissed, setDismissed] = useLocalStorage(dismissalKey, false);
  if (dismissed) return null;

  return (
    <aside aria-label="Inngest Compute" className="bg-canvasSubtle mb-6 flex flex-wrap items-center gap-3 rounded py-4 pl-4 pr-3">
      <img src="/images/compute-module.svg" alt="" width="92" height="64" className="object-contain dark:invert" />
      <div className="flex min-w-40 flex-1 flex-col gap-1">
        <h2 className="text-basis text-base font-medium">Host your next app on Inngest</h2>
        <p className="text-muted text-sm">Deploy a new app to Inngest Compute from your terminal.</p>
      </div>
      <div className="flex items-center gap-3">
        <Button kind="secondary" appearance="outlined" label="View setup guide" icon={<RiExternalLinkLine />} iconSide="right" href={docsOrigin + guidePath} target="_blank" rel="noopener noreferrer" />
        <Button kind="secondary" appearance="ghost" size="small" icon={<RiCloseLine />} aria-label="Dismiss hosting suggestion" onClick={() => setDismissed(true)} />
      </div>
    </aside>
  );
}
