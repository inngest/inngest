import { useEffect } from 'react';
import { createFileRoute, useNavigate } from '@tanstack/react-router';

import { useBooleanFlag } from '@/components/FeatureFlags/hooks';
import { InfraDashboard } from '@/components/InfraDashboard/InfraDashboard';
import { PageLoading } from '@/components/Layout/PageLoading';
import { useNavigationV2State } from '@/components/Layout/useNavigationV2';

export const Route = createFileRoute('/_authed/env/$envSlug/')({
  component: EnvHome,
});

function EnvHome() {
  const { isReady: permissionsReady } = useBooleanFlag('dashboard-rbac');
  const { envSlug } = Route.useParams();
  const navigate = useNavigate();
  const navigation = useNavigationV2State();

  useEffect(() => {
    if (!navigation.isReady || navigation.value) {
      return;
    }

    void navigate({
      to: '/env/$envSlug/apps',
      params: { envSlug },
      replace: true,
    });
  }, [envSlug, navigate, navigation.isReady, navigation.value]);

  if (!permissionsReady || !navigation.isReady || !navigation.value) {
    return <PageLoading />;
  }

  return <InfraDashboard />;
}
