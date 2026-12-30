import { createFileRoute } from '@tanstack/react-router';

import CreateApp from '@/components/Onboarding/CreateApp';
import DeployApp from '@/components/Onboarding/DeployApp';
import SyncApp from '@/components/Onboarding/SyncApp';
import { OnboardingSteps } from '@/components/Onboarding/types';
import InvokeFn from '@/components/Onboarding/InvokeFn';

type OnboardingStepSearchParams = {
  nonVercel?: string;
  preview?: 'compute';
};

export const Route = createFileRoute('/_authed/env/$envSlug/onboarding/$step/')(
  {
    component: OnboardingStepPage,
    validateSearch: (
      search: Record<string, unknown>,
    ): OnboardingStepSearchParams => ({
      preview:
        import.meta.env.VITE_VERCEL_ENV === 'preview' &&
        search.preview === 'compute'
          ? 'compute'
          : undefined,
      nonVercel: search.nonVercel as string | undefined,
    }),
  },
);

function OnboardingStepPage() {
  const { step, envSlug } = Route.useParams();
  const { preview } = Route.useSearch();

  if (step === OnboardingSteps.CreateApp) {
    return <CreateApp />;
  } else if (step === OnboardingSteps.DeployApp) {
    return <DeployApp envSlug={envSlug} preview={preview === 'compute'} />;
  } else if (step === OnboardingSteps.SyncApp) {
    return <SyncApp />;
  } else if (step === OnboardingSteps.InvokeFn) {
    return <InvokeFn />;
  }

  return <div>Page Content</div>;
}
