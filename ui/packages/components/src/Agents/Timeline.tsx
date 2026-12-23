import { Fragment, memo, useLayoutEffect, useRef } from 'react';
import { cn } from '@inngest/components/utils/classNames';
import * as Portal from '@radix-ui/react-portal';

import { AgentIcon } from './AgentIcon';
import { timeLabel, type CrumbTrail, type PlannedBlock } from './buildThread';
import { focusRing } from './primitives';
import { rangeShown } from './scope';
import { helperName, shortId, type Matching } from './threadShared';
import type { ItemStatus, Thread } from './threadTypes';
import { zoomMs, type LiveTimeline } from './useLiveTimeline';

// A lane is a block and the gap under it.
const blockHeight = 26;
const lane = blockHeight + 3;

const inset = {
  muted: 'shadow-[inset_0_0_0_1px_rgb(var(--color-border-muted))]',
  contrast: 'shadow-[inset_0_0_0_2px_rgb(var(--color-background-contrast))]',
};

// The fill and outline of a block, at rest, under the pointer and selected.
function blockClass({ kind, tone, starting }: PlannedBlock, selected: boolean): string {
  const lift = !selected && 'data-[hov]:brightness-[.96]';
  const hoverLine =
    !selected && 'data-[hov]:shadow-[inset_0_0_0_1px_rgb(var(--color-border-contrast))]';

  if (starting) {
    return cn(
      'border-link text-muted animate-pulse border border-dashed bg-[#e8f2fe] dark:bg-[#0f2a47] motion-reduce:animate-none',
      selected && 'shadow-[inset_0_0_0_1px_rgb(var(--color-foreground-link))]',
      lift
    );
  }
  if (tone === 'running') {
    return cn(
      'text-basis',
      kind === 'agent' ? 'bg-canvasBase' : 'bg-[#e8f2fe] dark:bg-[#0f2a47]',
      selected
        ? 'shadow-[inset_0_0_0_2px_rgb(var(--color-foreground-link))]'
        : kind === 'agent'
        ? 'shadow-[inset_0_0_0_1.5px_rgb(var(--color-foreground-link))]'
        : 'shadow-[inset_0_0_0_1px_rgb(var(--color-foreground-link))]',
      lift
    );
  }
  if (tone === 'failed') {
    if (kind === 'agent') {
      return cn(
        'text-error',
        selected
          ? 'bg-[#fef4f3] shadow-[inset_0_0_0_2px_#e5574d] dark:bg-[#3a1411] dark:shadow-[inset_0_0_0_2px_#cb2a1d]'
          : 'bg-canvasBase shadow-[inset_0_0_0_1.5px_#e5574d] dark:shadow-[inset_0_0_0_1.5px_#cb2a1d]',
        lift
      );
    }
    return cn(
      'bg-status-failed text-basis',
      selected && 'shadow-[inset_0_0_0_2px_rgb(var(--color-foreground-base))]',
      lift
    );
  }
  if (tone === 'retried') {
    return cn(
      'bg-warning text-warning',
      selected
        ? 'shadow-[inset_0_0_0_2px_rgb(var(--color-foreground-warning))]'
        : 'shadow-[inset_0_0_0_1px_rgb(var(--color-foreground-warning))]',
      lift
    );
  }
  if (tone === 'cancelled') {
    return cn(
      'bg-canvasBase text-muted border-contrast border border-dashed',
      selected && inset.contrast,
      lift
    );
  }
  if (kind === 'agent') {
    return cn('bg-canvasBase text-basis', selected ? inset.contrast : inset.muted, hoverLine);
  }
  return cn(
    'text-subtle bg-[rgb(var(--color-border-subtle))]',
    selected && inset.contrast,
    hoverLine
  );
}

type BlockProps = { block: PlannedBlock; selected: boolean; going: boolean; dimmed: boolean };

// Drawn once and then left alone: the controller places it and writes its label,
// so a thread that is still going does not render its blocks on every frame.
const Block = memo(
  function Block({ block, selected, going, dimmed }: BlockProps) {
    // Until the timeline reaches its end a bar is still running, however it ends.
    const tone = going ? 'running' : block.tone;
    return (
      <button
        type="button"
        aria-label={`${block.label}${block.starting || tone === 'default' ? '' : `, ${tone}`}`}
        aria-pressed={selected}
        data-block={block.id}
        style={{ top: block.depth * lane, height: blockHeight }}
        className={cn(
          focusRing,
          'agents-block absolute cursor-zoom-in overflow-hidden whitespace-nowrap rounded-[5px] p-0 text-left font-mono text-xs leading-[26px] focus-visible:-outline-offset-2',
          selected && 'z-[1]',
          dimmed && 'opacity-30',
          blockClass({ ...block, tone }, selected)
        )}
      >
        <span data-label className="absolute top-0 flex h-full items-center gap-[5px]">
          {block.kind === 'agent' && (
            <span data-icon className="flex">
              <AgentIcon name="agent" className="h-[13px] w-[13px] [stroke-width:1.7]" />
            </span>
          )}
          <span data-name />
        </span>
        <span data-time className="absolute right-2 top-0 opacity-75" />
      </button>
    );
  },
  (a, b) =>
    a.selected === b.selected &&
    a.going === b.going &&
    a.dimmed === b.dimmed &&
    a.block.id === b.block.id &&
    a.block.label === b.block.label &&
    a.block.kind === b.block.kind &&
    a.block.tone === b.block.tone &&
    a.block.depth === b.block.depth &&
    a.block.starting === b.block.starting
);

// Slower than a zoom: the conversation below moves with it.
const growMs = 600;

const motion = `
.agents-block { transition: top ${zoomMs}ms cubic-bezier(0.2, 0.8, 0.2, 1); }
.agents-rows { transition: height ${growMs}ms cubic-bezier(0.4, 0, 0.2, 1); }
@media (prefers-reduced-motion: reduce) { .agents-block, .agents-rows { transition: none; } }
`;

const chip =
  'bg-contrast text-onContrast pointer-events-none absolute -top-px z-[3] hidden -translate-x-1/2 whitespace-nowrap rounded px-1.5 py-px leading-[18px]';

const navButton = cn(
  focusRing,
  'enabled:hover:bg-[rgb(var(--color-border-subtle))] grid h-6 w-6 place-items-center rounded-md disabled:cursor-default disabled:opacity-30'
);

const dot: Record<ItemStatus, string> = {
  COMPLETED: 'bg-[#5fb98b] dark:bg-[#3f9a6d]',
  FAILED: 'bg-status-failed',
  RUNNING: 'border-link border-2',
  CANCELLED: 'bg-[#a3a3a3] dark:bg-[#7a7a7a]',
};

type Crumb = { id: string; content: React.ReactNode; go?: (event: React.MouseEvent) => void };

export function Path({ crumbs }: { crumbs: Crumb[] }) {
  const item = 'inline-flex items-center gap-1.5';
  return (
    <nav
      aria-label="Timeline position"
      className="text-muted flex min-h-[18px] flex-wrap items-center gap-1.5 font-mono text-xs leading-[18px]"
    >
      {crumbs.map((crumb, i) => (
        <Fragment key={crumb.id}>
          {i > 0 && (
            <AgentIcon name="right" className="h-3 w-3 text-[rgb(var(--color-border-muted))]" />
          )}
          {/* Always a button, so that the keyboard keeps its place when one becomes current. */}
          <button
            type="button"
            aria-current={crumb.go ? undefined : 'true'}
            onClick={crumb.go}
            className={cn(
              item,
              focusRing,
              crumb.go ? 'hover:text-basis' : 'text-basis cursor-default'
            )}
          >
            {crumb.content}
          </button>
        </Fragment>
      ))}
    </nav>
  );
}

function blockCrumb(block: PlannedBlock) {
  return (
    <>
      <AgentIcon name={block.kind === 'agent' ? 'agent' : 'tool'} className="h-3.5 w-3.5" />
      {block.label}
    </>
  );
}

function runCrumb(run: CrumbTrail['run']) {
  return (
    <>
      <span
        role="img"
        aria-label={run.status}
        className={cn('h-2.5 w-2.5 rounded-full', dot[run.status])}
      />
      {shortId(run.id)}
    </>
  );
}

export function Timeline({
  thread,
  selected,
  timeline: { plan, chrome, trail, controller },
  matching,
}: {
  thread: Thread;
  selected?: string;
  timeline: LiveTimeline;
  // What the page's filters leave in; the rest is dimmed.
  matching: Matching;
}) {
  const { els } = controller;

  const { view } = chrome;
  const section = useRef<HTMLElement>(null);
  const held = useRef<Element>();
  // A button that has just been used up hands the keyboard to the breadcrumb.
  // React sends no blur for what its own update disables, so `held` still has it.
  useLayoutEffect(() => {
    if (!held.current?.matches(':disabled')) return;
    held.current = undefined;
    section.current?.querySelector<HTMLElement>('nav button')?.focus({ preventScroll: true });
  });
  const item = view.mode === 'all' ? undefined : view.item;
  const band = view.mode === 'item' ? undefined : rangeShown(view);
  const run = item?.type === 'run' ? thread.runs.find((r) => r.id === item.id) : undefined;
  const picked = item?.type === 'block' ? item.id : undefined;
  const root: Crumb = {
    id: 'thread',
    content: (
      <>
        <AgentIcon name="branch" className="h-3.5 w-3.5" />
        {helperName(thread.key) ?? thread.key}
      </>
    ),
    go: trail || run || (band && view.mode === 'range') ? controller.reset : undefined,
  };
  const crumbs: Crumb[] = [root];
  if (trail) {
    crumbs.push({
      id: trail.run.id,
      content: runCrumb(trail.run),
      go: () => controller.zoomRun(trail.run.id),
    });
    for (const parent of trail.parents) {
      crumbs.push({
        id: parent.id,
        content: blockCrumb(parent),
        go: () => controller.zoomBlock(parent.id),
      });
    }
    crumbs.push({ id: trail.block.id, content: blockCrumb(trail.block) });
  } else if (run) crumbs.push({ id: run.id, content: runCrumb(run) });
  else if (band && view.mode === 'range') {
    crumbs.push({ id: 'range', content: `${timeLabel(band[0])} to ${timeLabel(band[1])}` });
  }

  const rows = Math.max(plan.rows * lane - 3, blockHeight);

  return (
    <section
      ref={section}
      onFocus={(event) => (held.current = event.target)}
      onBlur={() => (held.current = undefined)}
      aria-label="Timeline"
      className="bg-canvasSubtle rounded-xl px-1 pb-1"
      onKeyDown={(event) => {
        if (event.key !== 'Escape' || !controller.isZoomed()) return;
        event.preventDefault();
        event.stopPropagation();
        // The thumb goes away with the zoom, so it hands the keyboard on first.
        const at = event.target as Element;
        if (at.getAttribute('role') === 'scrollbar') {
          event.currentTarget.querySelector<HTMLElement>('nav button')?.focus();
        }
        controller.reset();
      }}
    >
      <style>{motion}</style>
      <div className="flex min-h-[48px] flex-col gap-1.5 pb-2.5 pl-4 pr-3 pt-3">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
          <h2
            className="text-basis text-base font-medium leading-6"
            title="Working time only: waits between runs are not drawn"
          >
            Timeline
          </h2>
          <span className="flex-1" />
          <div className="text-basis flex gap-0.5">
            <button
              type="button"
              aria-label="Back"
              disabled={!chrome.canBack}
              onClick={controller.back}
              className={navButton}
            >
              <AgentIcon name="left" />
            </button>
            <button
              type="button"
              aria-label="Forward"
              disabled={!chrome.canForward}
              onClick={controller.forward}
              className={navButton}
            >
              <AgentIcon name="right" />
            </button>
          </div>
          <button
            type="button"
            disabled={view.mode === 'all' && !band}
            onClick={controller.reset}
            className={cn(
              focusRing,
              'border-muted bg-canvasBase text-basis hover:bg-canvasSubtle ml-auto inline-flex h-6 items-center whitespace-nowrap rounded-md border px-2 text-xs font-medium disabled:cursor-default disabled:opacity-40'
            )}
          >
            View full thread
          </button>
        </div>
        <Path crumbs={crumbs} />
      </div>

      <div className="bg-canvasBase rounded-[10px] border border-[rgb(var(--color-background-canvas-muted))] px-5 pb-5 pt-4">
        <div className="text-muted relative mb-3 h-[18px] font-mono text-xs leading-[18px]">
          <div
            ref={(el) => {
              els.ticks = el;
            }}
          />
          {[0, 1, 2].map((i) => (
            <div
              key={i}
              ref={(el) => {
                els.chips[i] = el;
              }}
              className={chip}
            />
          ))}
        </div>
        <div
          ref={(el) => {
            els.chart = el;
          }}
          className="agents-rows relative cursor-crosshair touch-pan-y select-none overflow-clip"
          style={{ height: rows }}
          onPointerDown={controller.down}
          onPointerMove={controller.move}
          onPointerUp={controller.up}
          onPointerCancel={controller.cancel}
          onPointerLeave={controller.leave}
          // Pointers are handled above; this is Enter and Space on a focused block.
          onClick={(event) => {
            const id = (event.target as Element).closest<HTMLElement>('[data-block]')?.dataset
              .block;
            if (id && event.detail === 0) controller.zoomBlock(id);
          }}
          onFocus={(event) => {
            if (event.target.matches(':focus-visible')) {
              controller.focus((event.target as HTMLElement).dataset.block);
            }
          }}
          onBlur={() => controller.focus(undefined)}
        >
          <div
            ref={(el) => {
              els.grid = el;
            }}
          />
          {plan.cuts.map((moment, i) => (
            <div
              key={moment}
              data-cut={i}
              className="absolute inset-y-0 border-l border-dashed border-[rgb(var(--color-border-muted))]"
            />
          ))}
          {plan.blocks.map((block) => (
            <Block
              key={block.id}
              block={block}
              going={chrome.going.has(block.id)}
              dimmed={!!matching && !matching.has(block.key)}
              selected={picked ? picked === block.id : selected === block.key}
            />
          ))}
          <div
            ref={(el) => {
              els.band = el;
            }}
            className="pointer-events-none absolute inset-y-0 hidden bg-[rgb(var(--color-foreground-base))] opacity-[.07]"
          />
          {[0, 1].map((i) => (
            <div
              key={i}
              ref={(el) => {
                els.edges[i] = el;
              }}
              className="pointer-events-none absolute inset-y-0 hidden w-px bg-[rgb(var(--color-border-contrast))]"
            />
          ))}
          <div
            ref={(el) => {
              els.cursor = el;
            }}
            className="pointer-events-none absolute inset-y-0 z-[2] hidden w-px bg-[rgb(var(--color-foreground-base))]"
          />
        </div>
        <div className="bg-canvasSubtle invisible relative mt-3 h-1.5 touch-none rounded-[3px]">
          <div
            ref={(el) => {
              els.thumb = el;
            }}
            role="scrollbar"
            aria-label="Visible part of the timeline"
            aria-orientation="horizontal"
            aria-valuemin={0}
            aria-valuemax={100}
            aria-valuenow={0}
            tabIndex={0}
            className={cn(
              focusRing,
              'absolute top-0 h-1.5 cursor-grab rounded-[3px] bg-[rgb(var(--color-border-muted))] hover:bg-[rgb(var(--color-border-contrast))] data-[drag]:bg-[rgb(var(--color-border-contrast))]'
            )}
            onPointerDown={controller.thumbDown}
            onPointerMove={controller.thumbMove}
            onPointerUp={controller.thumbUp}
            onPointerCancel={controller.thumbUp}
            onKeyDown={(event) => {
              if (event.key === 'ArrowLeft') controller.pan(-0.02);
              else if (event.key === 'ArrowRight') controller.pan(0.02);
              else return;
              event.preventDefault();
            }}
          />
        </div>
      </div>

      <Portal.Root>
        <div
          ref={(el) => {
            els.tip = el;
          }}
          role="tooltip"
          className="bg-contrast text-onContrast pointer-events-none fixed z-50 hidden whitespace-nowrap rounded px-2.5 py-1.5 font-mono text-xs shadow-[0_1px_2px_#0000001a]"
        >
          <span />
          <b className="ml-2.5 font-normal opacity-70" />
        </div>
      </Portal.Root>
    </section>
  );
}
