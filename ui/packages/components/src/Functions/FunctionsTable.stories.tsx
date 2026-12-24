import type { Meta, StoryObj } from '@storybook/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRouter,
} from '@tanstack/react-router';

import { FunctionsTable } from './FunctionsTable';

const meta = {
  title: 'Functions/FunctionsTable',
  parameters: { layout: 'fullscreen' },
} satisfies Meta;

export default meta;

const functions = [
  { name: 'Send receipt', event: 'order/paid', app: 'Checkout' },
  { name: 'Sync inventory', event: 'stock/updated', app: 'Warehouse' },
  { name: 'Generate invoice', event: 'order/paid', app: 'Billing' },
  { name: 'Notify customer', event: 'order/shipped', app: 'Checkout' },
];

function Preview() {
  return (
    <div className="bg-canvasBase flex h-screen flex-col">
      <FunctionsTable
        emptyActions={null}
        pathCreator={{ function: () => '/', eventType: () => '/', app: () => '/' }}
        getFunctions={async ({ nameSearch }) => ({
          functions: functions
            .filter(({ name }) => name.toLowerCase().includes(nameSearch?.toLowerCase() ?? ''))
            .map(({ name, event, app }) => ({
              id: name,
              name,
              slug: name.toLowerCase().replace(' ', '-'),
              triggers: [{ type: 'EVENT' as const, value: event }],
              app: { name: app, externalID: app },
            })),
          pageInfo: { currentPage: 1, totalPages: 1 },
        })}
        getFunctionVolume={async () => ({ failureRate: 0 })}
      />
    </div>
  );
}

function render() {
  const router = createRouter({
    routeTree: createRootRoute({ component: Preview }),
    history: createMemoryHistory(),
  });
  return (
    <QueryClientProvider client={new QueryClient()}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  );
}

export const Light: StoryObj = { render, globals: { theme: 'light' } };
export const Dark: StoryObj = { render, globals: { theme: 'dark' } };
