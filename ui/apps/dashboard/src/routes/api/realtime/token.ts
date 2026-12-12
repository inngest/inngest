import { createFileRoute } from '@tanstack/react-router';
import { requireInsightsPrompt } from '@/lib/insightsAccess.server';
import { getClientSubscriptionToken } from 'inngest/react';
import { inngest } from '@/lib/inngest/client';
import {
  insightsChannel,
  insightsUserChannelKey,
} from '@/lib/inngest/realtime';

export const Route = createFileRoute('/api/realtime/token')({
  server: {
    handlers: {
      POST: async () => {
        const access = await requireInsightsPrompt();
        if (access instanceof Response) return access;
        const { userId } = access;

        try {
          //
          // Create a subscription token for the authenticated user's channel
          const token = await getClientSubscriptionToken(inngest, {
            channel: insightsChannel(insightsUserChannelKey(userId)),
            topics: ['agent_stream'],
          });

          return new Response(JSON.stringify(token), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          });
        } catch (error) {
          return new Response(
            JSON.stringify({
              error:
                error instanceof Error
                  ? error.message
                  : 'Failed to create subscription token',
            }),
            {
              status: 500,
              headers: { 'Content-Type': 'application/json' },
            },
          );
        }
      },
    },
  },
});
