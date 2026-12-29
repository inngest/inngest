import Toaster from '../Toast/Toaster';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { TooltipProvider } from '@inngest/components/Tooltip';
import '@inngest/components/AppRoot/globals.css';
import '@inngest/components/AppRoot/fonts.css';
import { ComputeDashboard } from './ComputeDashboard';

if (import.meta.env.DEV) {
  createRoot(document.getElementById('root')!).render(
    <QueryClientProvider client={new QueryClient()}>
      <TooltipProvider>
        <main className="bg-canvasBase text-basis flex h-screen flex-col">
          <ComputeDashboard logSource="sample" />
          <Toaster />
        </main>
      </TooltipProvider>
    </QueryClientProvider>,
  );
}
