import { useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { AboutCard, describeAgent } from './AboutCard';
import { AppLink } from './AppLink';
import type { AgentConfig } from './agentTypes';
import {
  Field,
  Panel,
  PanelCard,
  Pill,
  buttonClass,
  focusRing,
  hairline,
  linkClass,
} from './primitives';

export type AgentTab = 'overview' | 'threads' | 'configuration';

function Instructions({ system }: { system: string }) {
  const [open, setOpen] = useState(false);
  const paragraphs = system.trim().split(/\n\s*\n/);
  const words = system.trim().split(/\s+/).length;
  const long = system.split('\n').length > 12 || system.length > 1200;
  return (
    <div className="flex flex-col gap-3 p-4">
      <div
        className={cn(
          'text-basis whitespace-pre-wrap break-words text-sm',
          long && !open && 'line-clamp-[12]'
        )}
      >
        {paragraphs.map((paragraph, i) => (
          <p key={i} className={cn(i > 0 && 'mt-3')}>
            {paragraph}
          </p>
        ))}
      </div>
      {long && (
        <button
          type="button"
          onClick={() => setOpen(!open)}
          aria-expanded={open}
          className={cn('self-start rounded text-sm', linkClass)}
        >
          {open ? 'Show less' : `Show all ${words.toLocaleString()} words`}
        </button>
      )}
    </div>
  );
}

// A heading above a tray with a column header row and an inner card of rows.
function ToolsTable({ tools }: { tools: AgentConfig['tools'] }) {
  return (
    <>
      <h2 className="text-basis text-base font-medium">Tools ({tools.length})</h2>
      <div className="bg-canvasSubtle rounded-xl px-1 pb-1" role="table">
        <div role="row" className="text-muted flex px-px text-sm">
          <span role="columnheader" className="w-[200px] shrink-0 py-2.5 pl-4 pr-2">
            Name
          </span>
          <span role="columnheader" className="flex-1 py-2.5 pl-2 pr-4">
            What it does
          </span>
        </div>
        <PanelCard>
          {tools.map((tool, i) => (
            <div key={tool.name} role="row" className={cn('flex', i > 0 && ['border-t', hairline])}>
              <span
                role="cell"
                className="text-basis w-[200px] shrink-0 break-all py-3 pl-4 pr-2 font-mono text-sm"
              >
                {tool.name}
              </span>
              <span role="cell" className="text-basis min-w-0 flex-1 py-3 pl-2 pr-4 text-sm">
                {tool.description}
              </span>
            </div>
          ))}
        </PanelCard>
      </div>
    </>
  );
}

function KeyValues({ rows }: { rows: Array<[string, React.ReactNode]> }) {
  return (
    <dl>
      {rows.map(([label, value], i) => (
        <div key={label} className={cn('flex text-sm', i > 0 && ['border-t', hairline])}>
          <dt className="text-muted w-[200px] shrink-0 py-3 pl-4 pr-2">{label}</dt>
          <dd className="text-basis min-w-0 flex-1 py-3 pl-2 pr-4">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

function Tabs({
  tabs,
  active,
  onChange,
}: {
  tabs: Array<[AgentTab, string]>;
  active: AgentTab;
  onChange?: (tab: AgentTab) => void;
}) {
  return (
    <nav aria-label="Agent" className={cn('flex gap-4 border-b', hairline)}>
      {tabs.map(([id, label]) => (
        <button
          key={id}
          type="button"
          aria-current={id === active ? 'page' : undefined}
          onClick={() => onChange?.(id)}
          className={cn(
            '-mb-px h-8 cursor-pointer border-b-2 px-0.5 text-sm',
            id === active ? 'text-basis border-current' : 'text-muted border-transparent',
            focusRing
          )}
        >
          {label}
        </button>
      ))}
    </nav>
  );
}

type Props = {
  agent: AgentConfig;
  functionHref: string;
  // The threads list, filtered to the threads this agent leads.
  threadsHref: string;
  appHref?: string;
  tab?: AgentTab;
  onTabChange?: (tab: AgentTab) => void;
  // The Overview and Threads tabs' content. Without them there is only the
  // configuration.
  overview?: React.ReactNode;
  threads?: React.ReactNode;
  needsAttention?: boolean;
  // Agents this one has asked.
  helpers?: Array<{ name: string; href: string }>;
};

export function AgentConfiguration({
  agent,
  functionHref,
  threadsHref,
  appHref,
  tab = 'configuration',
  onTabChange,
  overview,
  threads,
  needsAttention = false,
  helpers,
}: Props) {
  const words = agent.system ? agent.system.trim().split(/\s+/).length : 0;
  const { does, use, avoid } = describeAgent(agent.description);

  const reach: Array<[string, React.ReactNode]> = [
    ['Tools', agent.tools.length > 0 ? `${agent.tools.length}, listed above` : 'None listed'],
    [
      'Sandboxes',
      agent.sandboxes.length > 0 ? (
        <span className="font-mono">{agent.sandboxes.join(', ')}</span>
      ) : (
        'None'
      ),
    ],
  ];
  if (agent.share) {
    reach.push([
      'Shared with',
      agent.share === 'team'
        ? 'agents in any app in this environment'
        : `agents in ${agent.app || 'its own app'}`,
    ]);
  }

  const persona: Array<[string, React.ReactNode]> = [];
  if (does) persona.push(['Does', `${does}.`]);
  if (use) persona.push(['Use', use]);
  if (avoid) persona.push(['Avoid', avoid]);
  if (agent.tags.length > 0) persona.push(['Tags', agent.tags.join(', ')]);
  const traits: Array<[string, string]> = [];
  if (agent.effects) traits.push(['Effects', agent.effects]);
  if (agent.share) traits.push(['Share', agent.share]);
  if (agent.speed) traits.push(['Speed', agent.speed]);
  if (agent.owner) traits.push(['Owner', agent.owner]);

  const tabs: Array<[AgentTab, string]> = [['configuration', 'Configuration']];
  if (threads !== undefined) tabs.unshift(['threads', 'Threads']);
  if (overview !== undefined) tabs.unshift(['overview', 'Overview']);
  const content = tab === 'overview' ? overview : tab === 'threads' ? threads : undefined;

  return (
    <div className="flex justify-center px-8 pb-14 pt-8 text-sm">
      <div className="flex w-full min-w-0 max-w-[1158px] flex-col gap-4">
        <div className="flex items-center gap-3">
          <h1
            title={agent.name}
            className="text-basis min-w-0 truncate font-mono text-base font-normal"
          >
            {agent.name}
          </h1>
          {needsAttention && (
            <Pill tone="error" className="shrink-0">
              Needs attention
            </Pill>
          )}
          <span className="flex-1" />
          {agent.app && appHref && (
            <AppLink href={appHref} className={cn(buttonClass(), 'max-w-[45%] shrink-0')}>
              <span className="truncate" title={agent.app}>
                App: {agent.app}
              </span>
            </AppLink>
          )}
        </div>
        <Tabs tabs={tabs} active={tab} onChange={onTabChange} />

        {content !== undefined ? (
          content
        ) : (
          <div className="flex flex-col gap-4 [overflow-wrap:anywhere] lg:flex-row lg:items-start">
            <div className="flex min-w-0 flex-1 flex-col gap-4">
              <Panel
                title="Instructions"
                action={agent.system ? `${words.toLocaleString()} words` : undefined}
              >
                {agent.system ? (
                  <Instructions key={agent.slug} system={agent.system} />
                ) : (
                  <p className="text-muted p-4 text-sm">
                    Instructions are computed per run, so they are not shown here.
                  </p>
                )}
              </Panel>

              {agent.tools.length > 0 && <ToolsTable tools={agent.tools} />}

              <Panel title="What this agent can reach">
                <KeyValues rows={reach} />
              </Panel>
            </div>

            <div className="flex w-full shrink-0 flex-col gap-4 lg:w-[320px]">
              <AboutCard agent={agent} helpers={helpers}>
                {threads === undefined && (
                  <AppLink href={threadsHref} className={cn('rounded', linkClass)}>
                    View threads
                  </AppLink>
                )}
                <AppLink href={functionHref} className={cn('rounded', linkClass)}>
                  View function
                </AppLink>
              </AboutCard>

              {persona.length + traits.length > 0 && (
                <Panel title="Persona">
                  <div className="flex flex-col gap-4 p-4">
                    {persona.map(([label, value]) => (
                      <Field key={label} label={label}>
                        {value}
                      </Field>
                    ))}
                    {traits.length > 0 && (
                      <div className="grid grid-cols-2 gap-4">
                        {traits.map(([label, value]) => (
                          <Field key={label} label={label}>
                            {value}
                          </Field>
                        ))}
                      </div>
                    )}
                  </div>
                </Panel>
              )}

              {agent.skills.length > 0 && (
                <Panel title={`Skills (${agent.skills.length})`}>
                  <div className="flex flex-col gap-4 p-4">
                    {agent.skills.map((skill) => (
                      <div key={skill.name} className="flex flex-col gap-1">
                        <span className="text-basis break-all font-mono text-sm leading-4">
                          {skill.name}
                        </span>
                        {skill.description && (
                          <span className="text-muted text-sm">{skill.description}</span>
                        )}
                      </div>
                    ))}
                  </div>
                </Panel>
              )}
            </div>
          </div>
        )}
      </div>
    </div>
  );
}
