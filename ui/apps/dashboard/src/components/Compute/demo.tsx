import Toaster from '../Toast/Toaster';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { TooltipProvider } from '@inngest/components/Tooltip';
import '@inngest/components/AppRoot/globals.css';
import '@inngest/components/AppRoot/fonts.css';
import { ComputeDashboard } from './ComputeDashboard';

import { useState, useEffect } from 'react';
import { AppDashboard } from './AppDashboard';
import { apps } from './fixtures';
function Preview() {
  const [hash, setHash] = useState(location.hash);
  useEffect(() => {
    const sync = () => setHash(location.hash);
    window.addEventListener('hashchange', sync);
    return () => window.removeEventListener('hashchange', sync);
  }, []);
  const app = apps.find((a) => hash === '#/apps/' + a.name);
  return (
    <>
      <div className={app ? 'hidden' : 'flex min-h-0 flex-1 flex-col'}>
        <ComputeDashboard
          openApp={(name) => {
            location.hash = '/apps/' + name;
          }}
        />
      </div>
      {app && (
        <AppDashboard
          key={app.name}
          app={app}
          back={() => {
            location.hash = '/compute';
          }}
        />
      )}
    </>
  );
}
if (import.meta.env.DEV) {
  createRoot(document.getElementById('root')!).render(
    <QueryClientProvider client={new QueryClient()}>
      <TooltipProvider>
        <main className="bg-canvasBase text-basis flex h-screen flex-col">
          <Preview />
          <Toaster />
        </main>
      </TooltipProvider>
    </QueryClientProvider>,
  );
}
