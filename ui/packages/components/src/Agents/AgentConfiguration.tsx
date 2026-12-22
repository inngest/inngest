import { useState } from 'react';
import { Link } from '@inngest/components/Link';
import { Pill } from '@inngest/components/Pill';
import { RiPauseCircleLine } from '@remixicon/react';

import type { AgentConfig } from './agentTypes';
import { Field, Panel } from './primitives';

function formatLimits(limits: NonNullable<AgentConfig['limits']>): string {
  return Object.entries(limits)
    .map(([key, value]) => `${value} ${key}`)
    .join(', ');
}

function RowList({ rows }: { rows: Array<[string, React.ReactNode]> }) {
  return (
    <div className="divide-subtle divide-y">
      {rows.map(([label, value]) => (
        <div key={label} className="flex gap-4 px-4 py-2.5 text-sm">
          <span className="text-muted w-40 shrink-0">{label}</span>
          <span className="text-basis min-w-0">{value}</span>
        </div>
      ))}
    </div>
  );
}

function Instructions({ system }: { system: string }) {
  const [open, setOpen] = useState(false);
  const words = system.trim().split(/\s+/).length;
  const long = system.split('\n').length > 12 || system.length > 1200;
  return (
    <div className="px-4 py-3">
      <div
        className={`text-basis whitespace-pre-wrap text-sm leading-relaxed ${
          long && !open ? 'line-clamp-[12]' : ''
        }`}
      >
        {system}
      </div>
      {long && (
        <button
          type="button"
          onClick={() => setOpen(!open)}
          className="text-link mt-3 text-sm hover:underline"
        >
          {open ? 'Show less' : `Show all ${words.toLocaleString()} words`}
        </button>
      )}
    </div>
  );
}

type Props = {
  agent: AgentConfig;
  functionHref: string;
  // The threads list, filtered to the threads this agent leads.
  threadsHref: string;
};

export function AgentConfiguration({ agent, functionHref, threadsHref }: Props) {
  const words = agent.system ? agent.system.trim().split(/\s+/).length : 0;
  const limits = agent.limits && Object.keys(agent.limits).length > 0 ? agent.limits : null;
  // A card written as does / use / avoid reaches us as one string:
  // "<does>. Use it <use>. Don't use it <avoid>."
  const card = agent.description?.match(/^(.*?)\. Use it (.*?)\. Don't use it (.*?)\.?$/s);
  const [does, use, avoid] = card ? card.slice(1) : [];
  const wide: Array<[string, React.ReactNode]> = [];
  if (does) wide.push(['Does', `${does}.`]);
  if (use) wide.push(['Use', use]);
  if (avoid) wide.push(['Avoid', avoid]);
  const persona: Array<[string, React.ReactNode]> = [];
  if (agent.tags.length > 0) persona.push(['Tags', agent.tags.join(', ')]);
  if (agent.effects) persona.push(['Effects', agent.effects]);
  if (agent.share) persona.push(['Share', agent.share]);
  if (agent.owner) persona.push(['Owner', agent.owner]);
  if (agent.speed) persona.push(['Speed', agent.speed]);

  const reach: Array<[string, React.ReactNode]> = [
    ['Tools', agent.tools.length > 0 ? `${agent.tools.length}, listed above` : 'None'],
    ['Sandboxes', agent.sandboxes.length > 0 ? agent.sandboxes.join(', ') : 'None'],
  ];

  return (
    <div className="flex flex-col gap-6 p-6">
      <div className="flex items-center gap-3">
        <h1 className="text-basis font-mono text-2xl">{agent.name}</h1>
        {agent.paused && (
          <Pill kind="warning" icon={<RiPauseCircleLine className="h-4 w-4" />} iconSide="left">
            Paused
          </Pill>
        )}
      </div>
      <div className="flex flex-col gap-4 lg:flex-row lg:items-start">
        <div className="flex min-w-0 flex-1 flex-col gap-4">
          <Panel
            title="Instructions"
            action={agent.system ? `${words.toLocaleString()} words` : undefined}
          >
            {agent.system ? (
              <Instructions system={agent.system} />
            ) : (
              <p className="text-muted px-4 py-3 text-sm">
                Instructions are computed per run, so they are not shown here.
              </p>
            )}
          </Panel>

          {agent.tools.length > 0 && (
            <Panel title={`Tools (${agent.tools.length})`}>
              <table className="w-full text-left">
                <thead>
                  <tr className="text-muted text-xs">
                    <th className="w-56 px-4 py-2 font-normal">Name</th>
                    <th className="px-4 py-2 font-normal">What it does</th>
                  </tr>
                </thead>
                <tbody>
                  {agent.tools.map((tool) => (
                    <tr key={tool.name} className="border-subtle border-t align-top">
                      <td className="text-basis px-4 py-2.5 font-mono text-sm">{tool.name}</td>
                      <td className="text-basis px-4 py-2.5 text-sm">{tool.description ?? '-'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </Panel>
          )}

          <Panel title="What this agent can reach">
            <RowList rows={reach} />
          </Panel>
        </div>

        <div className="flex w-full shrink-0 flex-col gap-4 lg:w-[320px]">
          <Panel title="About">
            <div className="flex flex-col gap-4 px-4 py-3">
              {agent.description && (
                <p className="text-basis text-sm">{does ? `${does}.` : agent.description}</p>
              )}
              <div className="grid grid-cols-2 gap-4">
                {agent.model && (
                  <div className="col-span-2">
                    <Field label="Model">
                      <span className="break-all font-mono">{agent.model}</span>
                    </Field>
                  </div>
                )}
                {agent.triggers.length > 0 && (
                  <div className="col-span-2">
                    <Field label="Started by">
                      <span className="flex flex-col gap-0.5 break-all font-mono">
                        {agent.triggers.map((t) => (
                          <span key={t}>{t}</span>
                        ))}
                      </span>
                    </Field>
                  </div>
                )}
                {limits && <Field label="Limits">{formatLimits(limits)}</Field>}
                {agent.app && <Field label="App">{agent.app}</Field>}
              </div>
              <div className="flex gap-4">
                <Link href={threadsHref}>View threads</Link>
                <Link href={functionHref}>View function</Link>
              </div>
            </div>
          </Panel>

          {persona.length + wide.length > 0 && (
            <Panel title="Persona">
              <div className="grid grid-cols-2 gap-4 px-4 py-3">
                {wide.map(([label, value]) => (
                  <div key={label} className="col-span-2">
                    <Field label={label}>{value}</Field>
                  </div>
                ))}
                {persona.map(([label, value]) => (
                  <Field key={label} label={label}>
                    {value}
                  </Field>
                ))}
              </div>
            </Panel>
          )}

          {agent.skills.length > 0 && (
            <Panel title={`Skills (${agent.skills.length})`}>
              <div className="flex flex-col gap-3 px-4 py-3">
                {agent.skills.map((skill) => (
                  <div key={skill.name}>
                    <div className="text-basis font-mono text-sm">{skill.name}</div>
                    {skill.description && (
                      <div className="text-muted text-sm">{skill.description}</div>
                    )}
                  </div>
                ))}
              </div>
            </Panel>
          )}
        </div>
      </div>
    </div>
  );
}
