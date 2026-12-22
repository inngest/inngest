import { Button } from '@inngest/components/Button';
import { Header } from '@inngest/components/Header/Header';
import type { FileRouteTypes } from '@tanstack/react-router';

import { staticSlugs } from '@/utils/environments';

// ComputeBranchEmptyState stands in for the Compute pages in a branch
// environment, which the environment switchers can land on, as Manage's
// ChildEmptyState does for keys.
export function ComputeBranchEmptyState() {
  return (
    <>
      <Header breadcrumb={[{ text: 'Compute' }]} />
      <div className="h-full w-full overflow-y-scroll py-16">
        <div className="mx-auto flex w-[640px] flex-col gap-4">
          <div className="border-subtle rounded-md border px-8 pt-8">
            <h3 className="flex items-center text-xl font-semibold">
              Compute Is Not Available in Branch Environments
            </h3>
            <p className="text-subtle mt-2 text-sm font-medium normal-case">
              Branch environments do not get their parent environment's secrets.
              Deploy hosted apps and manage their secrets in Production or
              another environment.
            </p>
            <div className="border-subtle mt-6 flex items-center gap-2 border-t py-4">
              <Button
                kind="primary"
                appearance="outlined"
                to={
                  `/env/${staticSlugs.production}/compute` as FileRouteTypes['to']
                }
                label="Go to Production Compute"
              />
            </div>
          </div>
        </div>
      </div>
    </>
  );
}
