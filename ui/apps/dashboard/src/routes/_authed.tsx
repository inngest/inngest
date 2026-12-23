import { useEffect } from 'react';
import { fetchClerkAuth, jwtAuth } from '@/lib/auth';
import { sanitizeRedirectUrl } from '@/lib/deepLinkUtils';
import {
  createFileRoute,
  notFound,
  Outlet,
  useMatch,
} from '@tanstack/react-router';

import { PageAccess } from '@/components/Layout/PageAccess';
import LayoutV1 from '@/components/Layout/Layout';
import LayoutV2 from '@/components/Layout/LayoutV2';
import { useNavigationV2 } from '@/components/Layout/useNavigationV2';
import { navCollapsed } from '@/lib/nav';
import { PermissionProvider } from '@/queries/usePermissions';
import { getProfileDisplay } from '@/queries/server/profile';
import NotFound from '@/components/Error/NotFound';
import { clearSignupLinkAttribution } from '@/utils/signupAttribution';

export const Route = createFileRoute('/_authed')({
  component: Authed,
  notFoundComponent: () => {
    return <NotFound />;
  },
  beforeLoad: async ({ location }) => {
    const isJWTAuth = await jwtAuth();

    //
    // for jwt auth (marketplace) abort clerk check below.
    if (isJWTAuth) {
      return;
    }

    const { userId, token } = await fetchClerkAuth({
      data: {
        redirectUrl: sanitizeRedirectUrl(location.href) ?? location.pathname,
      },
    });

    return {
      userId,
      token,
    };
  },

  loader: async () => {
    const profile = await getProfileDisplay();

    if (!profile) {
      throw notFound({ data: { error: 'Profile not found' } });
    }

    return {
      profile,
      navCollapsed: await navCollapsed(),
    };
  },
});

function Authed() {
  const { navCollapsed, profile } = Route.useLoaderData();
  // The sign-up link's ref and UTMs are on the Clerk user by now; drop the tab's
  // copy so another sign-up in this tab isn't credited to the same link.
  useEffect(clearSignupLinkAttribution, []);
  const Layout = useNavigationV2() ? LayoutV2 : LayoutV1;
  const activeEnv = useMatch({
    from: '/_authed/env/$envSlug',
    shouldThrow: false,
    select: (match) => match.loaderData?.env,
  });
  const oauthApproval = useMatch({
    from: '/_authed/oauth/device/',
    shouldThrow: false,
  });
  const mcpApproval = useMatch({
    from: '/_authed/oauth/authorize/',
    shouldThrow: false,
  });
  const verification = useMatch({
    from: '/_authed/verify',
    shouldThrow: false,
  });
  if (oauthApproval || mcpApproval || verification) {
    return <Outlet />;
  }

  return (
    <PermissionProvider>
      <Layout collapsed={navCollapsed} activeEnv={activeEnv} profile={profile}>
        <PageAccess>
          <Outlet />
        </PageAccess>
      </Layout>
    </PermissionProvider>
  );
}
