import { useLocation } from '@tanstack/react-router';
import { Header, type BreadCrumbType } from '@inngest/components/Header/Header';
import { Info } from '@inngest/components/Info/Info';

import { membersPath, useMembersView } from './useMembersView';

//
// In the new IA, all the settings pages
// are their own top level pages with their own breadcrumb
const paths: [string, string][] = [
  ['/integrations', 'Integrations'],
  ['/organization', 'Organization'],
  ['/organization/organization-members', 'Members'],
  ['/user', 'Profile'],
  ['/user/security', 'Profile'],
  ['/api-keys', 'API keys'],
];

const defined = <T,>(value: T | undefined): value is T => value !== undefined;

const getBreadCrumbs = (pathname: string): BreadCrumbType[] =>
  pathname.includes('integrations/vercel')
    ? [
        { text: 'Integrations', href: `/settings/integrations` },
        { text: 'Vercel' },
      ]
    : pathname.includes('integrations/neon')
    ? [
        { text: 'Integrations', href: `/settings/integrations` },
        { text: 'Neon' },
      ]
    : paths
        .map(([path, text]) => (pathname.endsWith(path) ? { text } : undefined))
        .filter(defined);

const userTabs = [
  {
    children: 'General',
    href: '/settings/user/profile',
    exactRouteMatch: true,
  },
  {
    children: 'Security',
    href: '/settings/user/security',
  },
];

export const SettingsHeader = () => {
  const location = useLocation();
  const membersView = useMembersView();
  const breadcrumb =
    membersView === 'manage'
      ? [
          { text: 'Members and roles', href: membersPath },
          { text: 'Manage members' },
        ]
      : membersView === 'roles'
      ? [{ text: 'Members and roles' }]
      : getBreadCrumbs(location.pathname);
  const isProfilePage = location.pathname.includes('settings/user');

  return (
    <Header
      backNav={true}
      breadcrumb={breadcrumb}
      infoIcon={
        membersView === 'manage' && (
          <Info text="To invite someone with a custom role, use Members and roles." />
        )
      }
      tabs={isProfilePage ? userTabs : undefined}
    />
  );
};
