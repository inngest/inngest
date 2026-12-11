import { createFileRoute, redirect } from '@tanstack/react-router';

import { pathCreator } from '@/utils/urls';

// Support tickets are handled by the Support Center.
export const Route = createFileRoute('/support/')({
  beforeLoad: () => {
    throw redirect({ href: pathCreator.support({ ref: 'app-support' }) });
  },
});
