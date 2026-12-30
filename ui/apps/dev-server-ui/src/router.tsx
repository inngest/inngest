import { createRouter } from '@tanstack/react-router';

import { routeTree } from './routeTree.gen';
import {
  parseDevServerSearch,
  stringifyDevServerSearch,
} from './components/Events/resolveEventID';
import { NotFound } from './components/NotFound';
import { Error } from '@inngest/components/Error/Error';
import { queryClient } from './components/StoreProvider';

export const getRouter = () => {
  const router = createRouter({
    routeTree,
    context: { queryClient },
    defaultPreload: 'intent',
    parseSearch: parseDevServerSearch,
    stringifySearch: stringifyDevServerSearch,
    defaultErrorComponent: (err) => (
      <div className="w-full flex my-6">
        <Error
          message={
            err.error instanceof globalThis.Error
              ? err.error.message
              : String(err.error)
          }
        />
      </div>
    ),
    defaultNotFoundComponent: () => <NotFound />,
  });

  return router;
};
