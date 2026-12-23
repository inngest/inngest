import { useEffect, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { AgentIcon, type AgentIconName } from './AgentIcon';
import { Button, IconBox, buttonClass, focusRing, hairline, linkClass } from './primitives';

const docs = 'https://www.inngest.com/docs/labs/agents/overview';

const install = 'npm install inngest@agents @anthropic-ai/sdk';

const agentSource = `import Anthropic from "@anthropic-ai/sdk";
import { anthropic, createAgents } from "inngest/experimental/agents";
import { inngest } from "./client";

const agents = createAgents(inngest);

export const support = agents.agent({
  id: "support",
  triggers: {
    event: "support/message.sent",
    thread: (event) => event.data.ticket,
  },
  model: anthropic({ client: new Anthropic(), model: "claude-sonnet-5-5" }),
  system: "You help customers with their orders.",
});`;

const prompt = `Add an Inngest agent to this project: install inngest@agents, define the agent with createAgents from "inngest/experimental/agents", and serve agents.functions(). Docs: ${docs}`;

const features: { icon: AgentIconName; title: string; detail: string }[] = [
  { icon: 'agent', title: 'Agents that hand off', detail: 'One agent can give work to another' },
  { icon: 'tool', title: 'Tools in your code', detail: 'The model calls functions you write' },
  { icon: 'code', title: 'Durable steps', detail: 'Model and tool calls retry on their own' },
  { icon: 'branch', title: 'Threads', detail: 'Each conversation keeps its history' },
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
      {open && <p className="text-muted py-2 font-mono text-xs">{prompt}</p>}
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
            An agent is a model with tools that runs as an Inngest function. Agents appear here once
            an app that defines them syncs.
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
          detail="Agents are experimental and ship under the agents tag."
        >
          <CodeCard title="Terminal" source={install} />
        </Step>
        <Step
          number={2}
          title="Define an agent"
          detail="The trigger says which event starts it and which thread the event belongs to."
        >
          <CodeCard title="agent.ts" source={agentSource} />
          <CodingAgentPrompt />
        </Step>
        <Step
          number={3}
          title="Serve and sync"
          detail="Serve agents.functions() from your app and sync it. The agent then shows up on this page."
        />
      </div>
    </div>
  );
}

// The threads page when there is no agent that could have started one.
export function NoThreads({ setupHref, onSetup }: { setupHref: string; onSetup: () => void }) {
  return (
    <div className="text-basis flex justify-center px-8 pb-14 pt-10 text-sm">
      <div className="flex w-full max-w-[640px] flex-col items-start gap-3">
        <h1 className="text-base font-medium">No threads yet</h1>
        <p className="text-muted">
          A thread is one conversation with an agent. Threads appear here once an agent receives its
          first message. This environment has no agents yet.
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
            Set up an agent
          </a>
        </div>
        <DocsLink>Learn more about threads</DocsLink>
      </div>
    </div>
  );
}
