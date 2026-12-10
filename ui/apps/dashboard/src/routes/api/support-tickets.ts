import { createFileRoute } from '@tanstack/react-router';
import { auth, clerkClient } from '@clerk/tanstack-react-start/server';
import { getTimestampDaysAgo } from '@inngest/components/utils/date';
import {
  PlainClient,
  ThreadStatus,
  type CreateThreadInput,
  type ThreadPartsFragment,
  type UpsertCustomTimelineEntryInput,
} from '@team-plain/typescript-sdk';

import {
  labelTypeIDs,
  ticketTypeTitles,
  type BugSeverity,
  type TicketType,
} from '@/components/Support/ticketOptions';

const apiKey = process.env.PLAIN_API_KEY;

if (!apiKey) {
  throw new Error('PLAIN_API_KEY environment variable is not set');
}

const client = new PlainClient({
  apiKey,
});

// Open tickets (TODO or SNOOZED) a customer may have before we refuse new ones.
export const MAX_OPEN_TICKETS = 3;

// The requester's identity comes from the Clerk session, never from the body.
export type RequestBody = {
  ticket: {
    type: Exclude<TicketType, null>;
    body: string;
    severity?: BugSeverity;
  };
};

const jsonResponse = (body: unknown, status: number) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });

const createComponents = (
  ticket: RequestBody['ticket'],
): UpsertCustomTimelineEntryInput['components'] => {
  return [
    {
      componentText: {
        text: ticket.body,
      },
    },
  ];
};

//
// Find or create the Plain customer for an email. Existing customers are never
// updated here, so filing a ticket cannot rewrite another customer's identity.
const getCustomerId = async (
  email: string,
  externalId: string | null,
  name: string | null,
) => {
  const existing = await client.getCustomerByEmail({
    email,
  });

  if (existing.data?.id) {
    return existing.data.id;
  }

  const create = (externalId?: string) =>
    client.upsertCustomer({
      identifier: {
        emailAddress: email,
      },
      onCreate: {
        externalId,
        fullName: name || email,
        email: {
          email,
          isVerified: true,
        },
      },
      onUpdate: {},
    });

  const upserted = await create(externalId ?? undefined);
  if (upserted.data?.customer.id) {
    return upserted.data.customer.id;
  }

  //
  // externalId is unique in Plain, so creation fails if the user's previous
  // email's customer still holds it. Fall back to an email-only customer.
  const emailOnly = await create();
  return emailOnly.data?.customer.id;
};

const countOpenTickets = async (customerId: string) => {
  const res = await client.getThreads({
    filters: {
      customerIds: [customerId],
      statuses: [ThreadStatus.Todo, ThreadStatus.Snoozed],
    },
    first: MAX_OPEN_TICKETS,
  });
  if (res.error) {
    throw new Error(`failed to count open tickets: ${res.error.message}`);
  }
  return res.data.threads.length;
};

export const Route = createFileRoute('/api/support-tickets')({
  server: {
    handlers: {
      POST: async ({ request }) => {
        const { userId } = await auth();
        if (!userId) {
          return new Response(
            JSON.stringify({ error: 'Please sign in to create a ticket' }),
            {
              status: 401,
              headers: { 'Content-Type': 'application/json' },
            },
          );
        }

        const user = await clerkClient().users.getUser(userId);
        const email = user.primaryEmailAddress?.emailAddress;
        if (!email) {
          return jsonResponse(
            { error: 'Your user has no primary email address' },
            400,
          );
        }

        const body = (await request.json()) as RequestBody;

        const customerId = await getCustomerId(
          email,
          user.externalId,
          user.fullName,
        );
        if (!customerId) {
          return jsonResponse(
            { error: 'Failed to create or find customer' },
            500,
          );
        }

        if ((await countOpenTickets(customerId)) >= MAX_OPEN_TICKETS) {
          return jsonResponse(
            {
              error: `You already have ${MAX_OPEN_TICKETS} open support tickets. Please reply to an existing ticket or wait for one to be resolved.`,
            },
            429,
          );
        }

        const thread: CreateThreadInput = {
          title: ticketTypeTitles[body.ticket.type],
          components: createComponents(body.ticket),
          customerIdentifier: {
            customerId,
          },
          labelTypeIds: [labelTypeIDs[body.ticket.type]],
        };

        //
        // Plain only supports priority 0-3, ignore the lowest for now
        // NOTE - We should probably split out the "technical guidance" issues as a separate type and
        // keep other issues as 0-3 priority customer issues
        const severity = body.ticket.severity
          ? parseInt(body.ticket.severity, 10)
          : null;
        if (severity && severity < 4) {
          thread.priority = severity;
        }

        const threadRes = await client.createThread(thread);

        if (threadRes.error) {
          console.error(
            'error creating ticket via support API',
            JSON.stringify(threadRes.error),
          );
          return new Response(
            JSON.stringify({ error: threadRes.error.message }),
            {
              status: 500,
              headers: { 'Content-Type': 'application/json' },
            },
          );
        }

        return new Response(
          JSON.stringify({
            error: null,
            threadId: threadRes.data.id,
          }),
          {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          },
        );
      },

      GET: async () => {
        const { userId } = await auth();

        if (!userId) {
          return new Response(
            JSON.stringify({ error: 'Please sign in to view your tickets' }),
            {
              status: 401,
              headers: { 'Content-Type': 'application/json' },
            },
          );
        }

        const user = await clerkClient().users.getUser(userId);
        if (!user) {
          return new Response(JSON.stringify({ error: 'User not found' }), {
            status: 404,
            headers: { 'Content-Type': 'application/json' },
          });
        }

        const emails = user.emailAddresses.map((email) => email.emailAddress);
        let threads: ThreadPartsFragment[] = [];

        for (const email of emails) {
          const customerRes = await client.getCustomerByEmail({
            email,
          });
          //
          // Ignore if the customer doesn't yet exist in Plain
          if (customerRes.error || !customerRes.data?.id) {
            continue;
          }

          const threadsRes = await client.getThreads({
            filters: {
              customerIds: [customerRes.data.id],
            },
            first: 10,
          });
          if (threadsRes.error) {
            continue;
          }
          const oneMonthAgo = getTimestampDaysAgo({
            currentDate: new Date(),
            days: 30,
          });
          threads = threads.concat(
            threadsRes.data.threads.filter(
              (thread) =>
                parseInt(thread.updatedAt.unixTimestamp, 10) >
                Math.floor(oneMonthAgo.getTime() / 1000),
            ),
          );
        }

        return new Response(
          JSON.stringify({
            data: threads,
          }),
          {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          },
        );
      },
    },
  },
});
