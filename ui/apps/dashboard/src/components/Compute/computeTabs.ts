// computeTabs are the tabs in the header of every Compute page.
export function computeTabs(envSlug: string) {
  return [
    {
      href: `/env/${envSlug}/compute`,
      children: 'Overview',
      exactRouteMatch: true,
    },
    { href: `/env/${envSlug}/compute/secrets`, children: 'Secrets' },
  ];
}
