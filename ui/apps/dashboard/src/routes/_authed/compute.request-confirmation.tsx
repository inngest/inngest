import { createFileRoute, getRouteApi, notFound } from '@tanstack/react-router';
import { RequestConfirmation } from '@/components/ComputeAccess/RequestConfirmation';
import { VerificationLayout } from '@/components/ComputeVerification/ComputeVerification';
import BottomBar from '@/components/Layout/BottomBar';
import TopBar from '@/components/Layout/TopBar';
import useOnboardingWidget from '@/components/Onboarding/useOnboardingWidget';

export const Route = createFileRoute('/_authed/compute/request-confirmation')({
  beforeLoad: () => {
    // Replace this preview guard with an authenticated receipt lookup when available.
    if (!import.meta.env.DEV && import.meta.env.VITE_VERCEL_ENV !== 'preview') {
      throw notFound();
    }
  },
  component: RequestPreview,
});

const authed = getRouteApi('/_authed');

function RequestPreview() {
  const { profile } = authed.useLoaderData();
  const { showWidget } = useOnboardingWidget();
  return (
    <VerificationLayout
      header={
        <TopBar focused profile={profile} showOnboardingWidget={showWidget}>
          <span className="text-muted text-xs">
            Preview only · No request submitted
          </span>
        </TopBar>
      }
      footer={<BottomBar focused />}
    >
      <RequestConfirmation
        request={{
          kind: 'preview',
          accountName: profile.orgName || 'your account',
        }}
      />
    </VerificationLayout>
  );
}
