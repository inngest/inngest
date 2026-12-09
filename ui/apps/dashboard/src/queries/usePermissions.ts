import { getRouteApi } from '@tanstack/react-router';

const authed = getRouteApi('/_authed');

export const usePermissions = () => {
  const { profile } = authed.useLoaderData();
  return (permission: string) => profile.permissions.includes(permission);
};
