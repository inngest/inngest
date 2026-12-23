import { memo, useEffect, useState } from 'react';
import { Tooltip, TooltipContent, TooltipTrigger } from '@inngest/components/Tooltip';
import { cn } from '@inngest/components/utils/classNames';
import { RiTeamLine } from '@remixicon/react';

import type { PlannedBlock } from './buildThread';
import { Panel, duration } from './primitives';
import type { Selection } from './threadShared';
import type { Thread } from './threadTypes';
import { useLiveTimeline } from './useLiveTimeline';

const ROW = 24;

function blockClass(block: PlannedBlock): string {
  if (block.tone === 'failed') {
    return block.kind === 'agent'
      ? 'border-error text-error bg-canvasBase border'
      : 'bg-status-failed text-onContrast';
  }
  if (block.tone === 'cancelled') return 'border-status-cancelled text-muted bg-canvasBase border';
  if (block.tone === 'retried') return 'bg-accent-xSubtle border-warning text-warning border';
  if (block.tone === 'running') {
    return block.kind === 'agent'
      ? 'border-status-running text-status-running bg-canvasBase border'
      : 'bg-status-running text-onContrast animate-pulse';
  }
  if (block.kind === 'agent') return 'border-muted text-basis bg-canvasBase border';
  if (block.kind === 'model') return 'border-subtle bg-canvasSubtle text-muted border';
  return 'bg-canvasMuted text-basis border border-subtle';
}

const ticks = [0, 0.25, 0.5, 0.75, 1];

// Blocks grow in a row at a time when the timeline first draws. Where they
// sit after that is eased frame by frame in useLiveTimeline; only the move
// between rows is left to CSS.
const timelineMotion = `
.agents-block[data-fit="0"] > *, .agents-block[data-fit="1"] > [data-duration] { display: none; }
@keyframes agents-block-in { from { opacity: 0; transform: scaleX(0.5); } }
.agents-block { transform-origin: left center; transition: top 320ms cubic-bezier(0.2, 0.8, 0.2, 1); }
.agents-block-in { animation: agents-block-in 420ms cubic-bezier(0.2, 0.8, 0.2, 1) both; }
.agents-rows { transition: height 320ms cubic-bezier(0.2, 0.8, 0.2, 1); }
@media (prefers-reduced-motion: reduce) { .agents-block, .agents-block-in, .agents-rows { transition: none; animation: none; } }
`;

type BlockProps = { block: PlannedBlock; selected: boolean; entering: boolean };

// Drawn once and then left alone: useLiveTimeline moves the element itself, so
// a thread that is still going does not render every block on every frame.
const Block = memo(
  function Block({ block, selected, entering }: BlockProps) {
    return (
      <button
        type="button"
        aria-label={block.label}
        data-block={block.id}
        style={{
          animationDelay: entering ? `${80 + block.depth * 110}ms` : undefined,
          top: block.depth * ROW,
          height: ROW - 3,
        }}
        className={cn(
          entering && 'agents-block-in',
          'agents-block absolute flex min-w-[3px] items-center justify-between gap-2 overflow-hidden rounded-sm font-mono text-[11px]',
          blockClass(block),
          selected && 'ring-contrast ring-1'
        )}
      >
        <span className="flex min-w-0 items-center gap-1 pl-1.5">
          {block.kind === 'agent' && <RiTeamLine className="h-3 w-3 shrink-0" />}
          <span className="truncate">{block.label}</span>
        </span>
        {!block.starting && (
          <span data-duration className="shrink-0 pr-1.5 opacity-80">
            {duration(block.durationMs)}
          </span>
        )}
      </button>
    );
  },
  (a, b) =>
    a.selected === b.selected &&
    a.entering === b.entering &&
    a.block.id === b.block.id &&
    a.block.label === b.block.label &&
    a.block.tone === b.block.tone &&
    a.block.depth === b.block.depth &&
    a.block.starting === b.block.starting &&
    // The duration of live work is written straight to the element.
    a.block.live === b.block.live &&
    (a.block.live !== undefined || a.block.durationMs === b.block.durationMs)
);

export function Timeline({ thread, selected, onSelect }: { thread: Thread } & Selection) {
  const { plan, ref } = useLiveTimeline(thread, duration);
  const [entering, setEntering] = useState(true);
  const [hovered, setHovered] = useState<{ id: string; style: React.CSSProperties }>();
  useEffect(() => {
    const timer = setTimeout(() => setEntering(false), 1400);
    return () => clearTimeout(timer);
  }, []);

  const blockAt = (target: EventTarget): HTMLElement | null =>
    target instanceof Element ? target.closest<HTMLElement>('[data-block]') : null;
  const hover = (target: EventTarget) => {
    const el = blockAt(target);
    const id = el?.dataset.block;
    if (!el || !id) return setHovered(undefined);
    const { left, width, top, height } = el.style;
    setHovered((current) =>
      current?.id === id ? current : { id, style: { left, width, top, height } }
    );
  };
  const tip = hovered && plan.blocks.find((block) => block.id === hovered.id);

  return (
    <Panel title="Timeline" action="Working time only - waits between steps are not drawn">
      <div className="px-4 pb-4 pt-3" ref={ref}>
        <style>{timelineMotion}</style>
        <div className="text-muted relative mb-1 h-4 font-mono text-[11px]">
          {ticks.map((tick) => (
            <span
              key={tick}
              data-tick={tick}
              className={cn(
                'absolute',
                tick === 1 ? '-translate-x-full' : tick > 0 && '-translate-x-1/2'
              )}
              style={{ left: `${tick * 100}%` }}
            />
          ))}
        </div>
        <div
          data-rows
          className="agents-rows relative"
          style={{ height: Math.max(plan.rows, 2) * ROW }}
          onClick={(event) => {
            const id = blockAt(event.target)?.dataset.block;
            const block = plan.blocks.find((b) => b.id === id);
            if (block) onSelect(block.key);
          }}
          onMouseOver={(event) => hover(event.target)}
          onMouseLeave={() => setHovered(undefined)}
          onFocus={(event) => hover(event.target)}
          onBlur={() => setHovered(undefined)}
        >
          {ticks.map((tick) => (
            <span
              key={tick}
              className="border-subtle absolute bottom-0 top-0 border-l"
              style={{ left: `${tick * 100}%` }}
            />
          ))}
          {plan.blocks.map((block) => (
            <Block
              key={block.id}
              block={block}
              selected={selected === block.key}
              entering={entering}
            />
          ))}
          {hovered && tip && (
            <Tooltip open key={tip.id}>
              <TooltipTrigger asChild>
                <span className="pointer-events-none absolute" style={hovered.style} />
              </TooltipTrigger>
              <TooltipContent className="text-xs">
                <span className="font-mono">{tip.label}</span>
                {!tip.starting &&
                  ` · ${duration(
                    tip.durationMs + (tip.live === undefined ? 0 : Date.now() - tip.live)
                  )}`}
                {tip.live !== undefined && ' · in progress'}
                {tip.tone === 'retried' && ' · failed, retried'}
                {tip.tone === 'failed' && ' · failed'}
                {tip.tone === 'cancelled' && ' · cancelled'}
              </TooltipContent>
            </Tooltip>
          )}
        </div>
      </div>
    </Panel>
  );
}
