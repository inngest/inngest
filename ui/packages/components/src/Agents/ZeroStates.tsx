import { useEffect, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { AgentIcon, type AgentIconName } from './AgentIcon';
import { Button, IconBox, buttonClass, focusRing, hairline, linkClass } from './primitives';

const docs = 'https://www.inngest.com/docs/labs/agents/overview';

const install = 'npm install inngest @anthropic-ai/sdk';

const agentSource = `import Anthropic from "@anthropic-ai/sdk";
import { anthropic, createAgents } from "inngest/experimental/agents";
import { inngest } from "./client";

export const agents = createAgents(inngest);

agents.agent({
  id: "support",
  model: anthropic({
    client: new Anthropic(),
    model: "claude-sonnet-5-5",
  }),
  system: "You help customers with their orders.",
  triggers: {
    event: "support/message.sent",
    thread: (event) => event.data.ticket,
  },
});`;

const serveSource = `serve({ client: inngest, functions: agents.functions() });

await inngest.send({
  name: "support/message.sent",
  data: { ticket: "T-1042", text: "Where is my order?" },
});`;

const prompt = `Add an Inngest agent to this project.

1. Install inngest and @anthropic-ai/sdk.
2. Define an agent with createAgents() from "inngest/experimental/agents": give it an id, a model, a system prompt and a trigger whose thread function returns the conversation's key.
3. Pass agents.functions() to serve() or connect() with any other functions.
4. Send the trigger's event once to check that it answers.

Docs: ${docs}`;

const features: { icon: AgentIconName; title: string; detail: string }[] = [
  { icon: 'agent', title: 'Work as a team', detail: 'Agents find each other and share the work' },
  { icon: 'tool', title: 'Use your code', detail: 'Tools are your functions, with your data' },
  {
    icon: 'code',
    title: 'Survive failures',
    detail: 'Every model and tool call is a durable step',
  },
  { icon: 'branch', title: 'Remember', detail: 'Each conversation is a thread they pick back up' },
];

function DocsLink({ children }: { children: string }) {
  return (
    <a href={docs} target="_blank" rel="noreferrer" className={cn('self-start rounded', linkClass)}>
      {children}
    </a>
  );
}

function CopyButton({ text, small = false }: { text: string; small?: boolean }) {
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    if (!copied) return;
    const timer = setTimeout(() => setCopied(false), 1800);
    return () => clearTimeout(timer);
  }, [copied]);
  return (
    <Button
      size={small ? 'small' : 'base'}
      onClick={() => void navigator.clipboard.writeText(text).then(() => setCopied(true))}
    >
      <span aria-live="polite">{copied ? 'Copied' : 'Copy'}</span>
    </Button>
  );
}

function CodeCard({ title, source }: { title: string; source: string }) {
  const lines = source.split('\n');
  return (
    <div className={cn('overflow-hidden rounded-md border', hairline)}>
      <div
        className={cn(
          'flex h-11 items-center justify-between border-b pl-3 pr-2 font-medium',
          hairline
        )}
      >
        {title}
        <CopyButton text={source} />
      </div>
      <pre className="bg-canvasSubtle m-0 flex gap-4 overflow-auto p-4 font-mono text-[13px] leading-6">
        <span aria-hidden="true" className="text-muted select-none text-right">
          {lines.map((_, i) => i + 1).join('\n')}
        </span>
        <code>
          {/* Odd parts are the quoted strings. */}
          {source.split(/("[^"\n]*")/).map((part, i) =>
            i % 2 ? (
              <span key={i} className="text-[#1a7f4b] dark:text-[#7fd6a8]">
                {part}
              </span>
            ) : (
              part
            )
          )}
        </code>
      </pre>
    </div>
  );
}

function Step({
  number,
  title,
  detail,
  children,
}: {
  number: number;
  title: string;
  detail: string;
  children?: React.ReactNode;
}) {
  return (
    <div className="flex flex-col gap-2">
      <div>
        <span className="font-mono">{number}.</span> <span className="font-medium">{title}</span>
      </div>
      <div className="text-muted">{detail}</div>
      {children}
    </div>
  );
}

function CodingAgentPrompt() {
  const [open, setOpen] = useState(false);
  return (
    <div className={cn('rounded-md border py-1.5 pl-3 pr-2', hairline)}>
      <div className="flex items-center gap-2">
        <button
          type="button"
          aria-expanded={open}
          onClick={() => setOpen(!open)}
          className={cn('flex flex-1 items-center gap-2 rounded text-left', focusRing)}
        >
          <AgentIcon name={open ? 'down' : 'right'} />
          <span className="font-mono text-xs">Prompt for coding agent</span>
        </button>
        <CopyButton text={prompt} small />
      </div>
      {open && (
        <p className="text-muted whitespace-pre-wrap py-2 pl-6 font-mono text-xs">{prompt}</p>
      )}
    </div>
  );
}

// The agents page before any app has synced an agent.
export function NoAgents() {
  return (
    <div className="text-basis flex justify-center px-8 pb-14 pt-8 text-sm">
      <div className="flex w-full max-w-[640px] flex-col gap-6">
        <div className="flex flex-col gap-1.5">
          <h1 className="text-xl font-normal leading-7">Agents</h1>
          <p className="text-muted">
            Agents that wake up on your events, use your code as tools and carry on through failures
            and deploys. Define one and it shows up here.
          </p>
          <DocsLink>Learn more about agents</DocsLink>
        </div>
        <div className="grid gap-4 sm:grid-cols-2">
          {features.map((feature) => (
            <div key={feature.title} className="flex items-center gap-3">
              <IconBox kind={feature.icon} size="large" />
              <div>
                <div className="font-medium">{feature.title}</div>
                <div className="text-muted text-xs">{feature.detail}</div>
              </div>
            </div>
          ))}
        </div>
        <div className="h-px bg-[rgb(var(--color-background-canvas-muted))]" />
        <h2 className="text-base font-medium">Get started</h2>
        <Step
          number={1}
          title="Install the SDK"
          detail="Agents are part of the Inngest SDK, and still experimental. Bring any model; this uses Claude."
        >
          <CodeCard title="Terminal" source={install} />
        </Step>
        <Step
          number={2}
          title="Define an agent"
          detail="Say what it is for and which event wakes it. Events with the same thread share a conversation."
        >
          <CodeCard title="agent.ts" source={agentSource} />
          <CodingAgentPrompt />
        </Step>
        <Step
          number={3}
          title="Say hello"
          detail="Serve it with your other functions and send its event. Then watch it answer in Threads."
        >
          <CodeCard title="app.ts" source={serveSource} />
        </Step>
      </div>
    </div>
  );
}

// The threads page before the first thread: with no agent to start one, or with
// agents that nothing has woken yet.
export function NoThreads({
  setupHref,
  onSetup,
  hasAgents = false,
}: {
  setupHref: string;
  onSetup: () => void;
  hasAgents?: boolean;
}) {
  return (
    <div className="text-basis flex justify-center px-8 pb-14 pt-10 text-sm">
      <div className="flex w-full max-w-[640px] flex-col items-start gap-3">
        <h1 className="text-base font-medium">No threads yet</h1>
        <p className="text-muted">
          A thread is one conversation with an agent: every message, tool call and helper it brought
          in.{' '}
          {hasAgents
            ? 'Send an event that wakes one of your agents and its thread shows up here.'
            : 'You need an agent first, and its first message starts one.'}
        </p>
        <div className="py-1">
          <a
            href={setupHref}
            className={buttonClass({ kind: 'primary' })}
            onClick={(event) => {
              if (event.metaKey || event.ctrlKey || event.shiftKey) return;
              event.preventDefault();
              onSetup();
            }}
          >
            {hasAgents ? 'View your agents' : 'Set up an agent'}
          </a>
        </div>
        <DocsLink>Learn more about threads</DocsLink>
      </div>
    </div>
  );
}
