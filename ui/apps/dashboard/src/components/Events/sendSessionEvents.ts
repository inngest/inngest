import type { EventPayload } from '@inngest/components/SendEvent/utils';
import type { InngestAPIFetch } from '@/queries/useInngestAPIFetch';

export async function sendSessionEvents(
  api: InngestAPIFetch,
  payload: EventPayload | EventPayload[],
) {
  const events = Array.isArray(payload) ? payload : [payload];
  if (!events.length) throw new Error('Enter at least one event.');
  if (events.some((event) => Object.hasOwn(event, 'v'))) {
    throw new Error(
      'Remove the "v" field to send events without an event key.',
    );
  }
  for (const [index, event] of events.entries()) {
    try {
      const response = await api('/v2/events', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(event),
      });
      if (!response.ok) throw new Error(`Request failed (${response.status}).`);
    } catch (error) {
      if (events.length === 1) throw error;
      throw new Error(
        `Confirmed ${index} of ${events.length} events. Check event ${
          index + 1
        } before retrying. Later events weren’t sent.`,
      );
    }
  }
}
