import { useEffect, useLayoutEffect, useMemo, useRef } from 'react';

import { blockPosition, measureTimeline, planTimeline, type PlannedBlock } from './buildThread';
import type { Thread } from './threadTypes';

// Stiffness of the spring that carries a block to where the latest read puts
// it. Critically damped: it sets off gently and settles without overshoot, in
// about half a second.
const omega = 11;
const settled = 0.0002;
// Moves smaller than this many pixels cannot be seen, so they are not made.
const visiblePx = 0.25;

type Spring = { x: number; v: number };

function advance(spring: Spring, target: number, dt: number): boolean {
  const offset = spring.x - target;
  const pull = spring.v + omega * offset;
  const decay = Math.exp(-omega * dt);
  spring.x = target + (offset + pull * dt) * decay;
  spring.v = (spring.v - omega * pull * dt) * decay;
  if (Math.abs(spring.x - target) > settled || Math.abs(spring.v) > settled) return true;
  spring.x = target;
  spring.v = 0;
  return false;
}

type Placed = {
  block: PlannedBlock;
  el: HTMLElement;
  time: HTMLElement | null;
  left: Spring;
  width: Spring;
  drawnLeft: number;
  drawnWidth: number;
  fit: string;
};

// Draws the thread's timeline and keeps it moving while anything is running.
// Live work grows with the clock between reads, and when a read moves things -
// a step lands, the scope narrows - blocks ease to their new places.
//
// React only draws the blocks when a read changes them. Every frame in between
// is written straight to the elements, and only to those that moved by enough
// to see, so a long thread costs little more to animate than a short one.
export function useLiveTimeline(thread: Thread, formatMs: (ms: number) => string) {
  const ref = useRef<HTMLDivElement>(null);
  const plan = useMemo(() => planTimeline(thread), [thread]);
  // Kept from one read to the next, so a block already on the move bends
  // towards its new place instead of stopping and restarting.
  const placed = useRef(new Map<string, Placed>());
  const work = useRef<Spring>();
  const frameRef = useRef<(at: number) => boolean>(() => false);

  useLayoutEffect(() => {
    const root = ref.current;
    const rows = root?.querySelector<HTMLElement>('[data-rows]');
    if (!root || !rows) return;
    const instant = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    const ticks = [...root.querySelectorAll<HTMLElement>('[data-tick]')];
    const elements = new Map(
      [...rows.querySelectorAll<HTMLElement>('[data-block]')].map((el) => [el.dataset.block, el])
    );
    const first = placed.current.size === 0;
    const initial = measureTimeline(plan, Date.now());

    const next = new Map<string, Placed>();
    for (const block of plan.blocks) {
      const el = elements.get(block.id);
      if (!el) continue;
      const before = placed.current.get(block.id);
      const [left, width] = blockPosition(block, initial.offsets);
      const same = before?.el === el;
      next.set(block.id, {
        block,
        el,
        time: el.querySelector<HTMLElement>('[data-duration]'),
        left: before?.left ?? { x: left, v: 0 },
        // A block that has just appeared grows out from its left edge.
        width: before?.width ?? { x: first || instant ? width : 0, v: 0 },
        drawnLeft: same ? before.drawnLeft : NaN,
        drawnWidth: same ? before.drawnWidth : NaN,
        fit: same ? before.fit : '',
      });
    }
    placed.current = next;
    work.current ??= { x: initial.workMs, v: 0 };

    let size = rows.clientWidth || 1000;
    const observer = new ResizeObserver(() => {
      size = rows.clientWidth || size;
    });
    observer.observe(rows);
    const live = plan.blocks.some((block) => block.live !== undefined);

    let last = performance.now();
    const draw = (at: number): boolean => {
      const dt = Math.min(Math.max(at - last, 0), 100) / 1000;
      last = at;
      const now = Date.now();
      const { offsets, workMs } = measureTimeline(plan, now);
      const step = visiblePx / size;
      let moving = false;

      for (const item of placed.current.values()) {
        const [left, width] = blockPosition(item.block, offsets);
        if (instant) {
          item.left.x = left;
          item.width.x = width;
        } else {
          if (advance(item.left, left, dt)) moving = true;
          if (advance(item.width, width, dt)) moving = true;
        }
        // Written on a visible move, and once more where the block comes to rest.
        const rest = item.left.v === 0 && item.width.v === 0;
        if (
          !(Math.abs(item.left.x - item.drawnLeft) < step) ||
          (rest && item.left.x !== item.drawnLeft && !live)
        ) {
          item.drawnLeft = item.left.x;
          item.el.style.left = `${item.left.x * 100}%`;
        }
        if (
          !(Math.abs(item.width.x - item.drawnWidth) < step) ||
          (rest && item.width.x !== item.drawnWidth && !live)
        ) {
          item.drawnWidth = item.width.x;
          item.el.style.width = `calc(${Math.max(item.width.x, 0) * 100}% - 2px)`;
          // How much of the label there is room for.
          const fit = item.width.x > 0.12 ? '2' : item.width.x > 0.02 ? '1' : '0';
          if (fit !== item.fit) {
            item.fit = fit;
            item.el.dataset.fit = fit;
          }
        }
        if (item.block.live !== undefined && item.time) {
          write(item.time, formatMs(item.block.durationMs + Math.max(now - item.block.live, 0)));
        }
      }

      const spring = work.current as Spring;
      if (instant) spring.x = workMs;
      // Work is in milliseconds, so it is eased as a share of itself.
      else {
        const share = { x: spring.x / (workMs || 1), v: spring.v / (workMs || 1) };
        if (advance(share, workMs ? 1 : 0, dt)) moving = true;
        spring.x = share.x * (workMs || 1);
        spring.v = share.v * (workMs || 1);
      }
      for (const tick of ticks) write(tick, formatMs(spring.x * Number(tick.dataset.tick)));
      return live || moving;
    };
    frameRef.current = draw;
    draw(last);
    return () => observer.disconnect();
  }, [plan, formatMs]);

  useEffect(() => {
    let frame = requestAnimationFrame(function step(at) {
      if (frameRef.current(at)) frame = requestAnimationFrame(step);
    });
    return () => cancelAnimationFrame(frame);
  }, [plan]);

  return { plan, ref };
}

function write(el: HTMLElement, text: string) {
  if (el.textContent !== text) el.textContent = text;
}
