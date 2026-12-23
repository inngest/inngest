import { useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { AppLink } from './AppLink';
import type { AgentConfig } from './agentTypes';
import { Field, Panel, focusRing } from './primitives';

function formatLimits({ depth, idle, ...rest }: NonNullable<AgentConfig['limits']>): string {
  const parts = Object.entries(rest).map(([key, value]) => `${value} ${key}`);
  if (depth !== undefined) parts.push(`Sub-agent depth ${depth}`);
  if (idle !== undefined) parts.push(`Idle ${typeof idle === 'number' ? `${idle}s` : idle}`);
  return parts.join(', ');
}

// A card written as does / use / avoid reaches us as one string:
// "<does>. Use it <use>. Don't use it <avoid>."
export function describeAgent(description: string | undefined) {
  const card = description?.match(/^(.*?)\. Use it (.*?)\. Don't use it (.*?)\.?$/s);
  const [does, use, avoid] = card ? card.slice(1) : [];
  return { summary: does ? `${does}.` : description, does, use, avoid };
}

const chipClass = 'bg-canvasSubtle text-basis break-all rounded px-1.5 py-0.5';
const shownTools = 5;

function Chips({ label, names, limit }: { label: string; names: string[]; limit?: number }) {
  const [open, setOpen] = useState(false);
  // Folding away one chip would save nothing.
  const folds = limit !== undefined && names.length > limit + 1;
  const shown = folds && !open ? names.slice(0, limit) : names;
  return (
    <div className="flex flex-col gap-1">
      <span className="text-muted text-xs">
        {label} ({names.length})
      </span>
      <div className="flex flex-wrap gap-1.5 font-mono text-xs leading-[18px]">
        {shown.map((name) => (
          <span key={name} className={chipClass}>
            {name}
          </span>
        ))}
        {folds && (
          <button
            type="button"
            aria-expanded={open}
            onClick={() => setOpen(!open)}
            className={cn(
              chipClass,
              'text-muted hover:text-basis cursor-pointer hover:bg-[rgb(var(--color-background-canvas-muted))]',
              focusRing
            )}
          >
            {open ? 'Show fewer' : `+${names.length - shown.length} more`}
          </button>
        )}
      </div>
    </div>
  );
}

export function AboutCard({
  agent,
  helpers,
  full = false,
  children,
}: {
  agent: AgentConfig;
  // Agents this one has asked.
  helpers?: Array<{ name: string; href: string }>;
  // Lists tools and skills, where nothing else on the page does.
  full?: boolean;
  // The links along the bottom.
  children?: React.ReactNode;
}) {
  const limits = agent.limits && Object.keys(agent.limits).length > 0 ? agent.limits : null;
  const { summary } = describeAgent(agent.description);
  return (
    <Panel title="About">
      <div className="flex flex-col gap-4 p-4 [overflow-wrap:anywhere]">
        {/* The full definition has all of a long one. */}
        {summary && <p className={cn('text-basis text-sm', full && 'line-clamp-[8]')}>{summary}</p>}
        {(agent.model || limits) && (
          <div className="flex gap-4 [&>*]:flex-1">
            {agent.model && (
              <Field label="Model">
                <span className="break-all">{agent.model}</span>
              </Field>
            )}
            {limits && <Field label="Limits">{formatLimits(limits)}</Field>}
          </div>
        )}
        {agent.triggers.length > 0 && (
          <Field label="Started by" mono>
            <span className="flex flex-col break-all">
              {agent.triggers.map((t) => (
                <span key={t}>{t}</span>
              ))}
            </span>
          </Field>
        )}
        {helpers && helpers.length > 0 && (
          <Field label="Helpers" mono>
            {helpers.map((helper, i) => (
              <span key={helper.href}>
                {i > 0 && ', '}
                <AppLink
                  href={helper.href}
                  className={cn('hover:text-link rounded hover:underline', focusRing)}
                >
                  {helper.name}
                </AppLink>
              </span>
            ))}
          </Field>
        )}
        {full && agent.tools.length > 0 && (
          <Chips label="Tools" names={agent.tools.map((t) => t.name)} limit={shownTools} />
        )}
        {full && agent.skills.length > 0 && (
          <Chips label="Skills" names={agent.skills.map((s) => s.name)} />
        )}
        {children && <div className="flex gap-4 text-sm">{children}</div>}
      </div>
    </Panel>
  );
}
