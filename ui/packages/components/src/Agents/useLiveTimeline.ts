import { useEffect, useRef, useState } from 'react';

import { layoutTimeline, type Timeline } from './buildThread';
import type { Thread } from './threadTypes';

// Stiffness of the spring that carries a block to where the latest read puts
// it. Critically damped: it sets off gently and settles without overshoot, in
// about half a second.
const OMEGA = 11;
const STEP = 1 / 120;
const SETTLED = 0.0005;
// Laying out a very long thread every frame costs too much.
const HEAVY_BLOCKS = 400;
const HEAVY_INTERVAL = 500;

type Spring = { x: number; v: number };

// Advances a spring towards its target by dt seconds, in small fixed steps.
function advance(spring: Spring, target: number, dt: number): Spring {
  let { x, v } = spring;
  for (let left = dt; left > 0; left -= STEP) {
    const h = Math.min(STEP, left);
    v += (-OMEGA * OMEGA * (x - target) - 2 * OMEGA * v) * h;
    x += v * h;
  }
  return { x, v };
}

const reducedMotion = () =>
  typeof window !== 'undefined' && window.matchMedia('(prefers-reduced-motion: reduce)').matches;

// The thread's timeline, redrawn every frame while anything in it is running.
// Running work grows with the clock between reads, and when a read moves
// things - a step lands, the scope narrows - blocks ease to their new places.
export function useLiveTimeline(thread: Thread): Timeline {
  const [shown, setShown] = useState(() => layoutTimeline(thread));
  const shownRef = useRef(shown);
  // Velocities carry over from one read to the next, so a block already on
  // the move bends towards its new place instead of stopping and restarting.
  const speeds = useRef(new Map<string, { left: number; width: number }>());
  const workSpeed = useRef(0);
  const live = thread.runs.some((run) => run.status === 'RUNNING');

  useEffect(() => {
    let frame = 0;
    let last = performance.now();
    let target = layoutTimeline(thread);
    let targetAt = last;
    const instant = reducedMotion();

    const step = (at: number) => {
      const dt = Math.min(at - last, 100) / 1000;
      last = at;
      const interval = target.blocks.length > HEAVY_BLOCKS ? HEAVY_INTERVAL : 0;
      if (live && at - targetAt >= interval) {
        target = layoutTimeline(thread);
        targetAt = at;
      }
      const from = new Map(shownRef.current.blocks.map((block) => [block.id, block]));
      const nextSpeeds = new Map<string, { left: number; width: number }>();
      let moving = false;
      const blocks = target.blocks.map((block) => {
        if (instant) return block;
        const prev = from.get(block.id);
        const speed = speeds.current.get(block.id) ?? { left: 0, width: 0 };
        // A block that has just appeared grows out from its left edge.
        const left = advance({ x: prev?.left ?? block.left, v: speed.left }, block.left, dt);
        const width = advance({ x: prev?.width ?? 0, v: speed.width }, block.width, dt);
        const settled =
          Math.abs(block.left - left.x) < SETTLED &&
          Math.abs(block.width - width.x) < SETTLED &&
          Math.abs(left.v) < SETTLED &&
          Math.abs(width.v) < SETTLED;
        if (settled) return block;
        moving = true;
        nextSpeeds.set(block.id, { left: left.v, width: width.v });
        return { ...block, left: left.x, width: Math.max(width.x, 0) };
      });
      speeds.current = nextSpeeds;

      let workMs = target.workMs;
      if (!instant) {
        const work = advance(
          { x: shownRef.current.workMs, v: workSpeed.current },
          target.workMs,
          dt
        );
        if (Math.abs(target.workMs - work.x) >= 1 || Math.abs(work.v) >= 1) {
          workMs = work.x;
          workSpeed.current = work.v;
          moving = true;
        } else {
          workSpeed.current = 0;
        }
      }

      const next = { blocks, rows: target.rows, workMs };
      shownRef.current = next;
      setShown(next);
      if (live || moving) frame = requestAnimationFrame(step);
    };
    frame = requestAnimationFrame(step);
    return () => cancelAnimationFrame(frame);
  }, [thread, live]);

  return shown;
}
