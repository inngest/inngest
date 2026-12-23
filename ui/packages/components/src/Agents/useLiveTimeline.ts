import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';

import {
  advancePlayhead,
  axisTicks,
  crumbsFor,
  cubicBezier,
  easeCorrection,
  fitLabel,
  ingestMs,
  keepApart,
  measureTimeline,
  newHistory,
  panView,
  placesOf,
  planTimeline,
  playheadDelay,
  runBlocks,
  sameView,
  startDelayMs,
  tickStep,
  timeLabel,
  visit,
  visitPan,
  windowOf,
  zoomTo,
  type AxisWindow,
  type Correction,
  type PlannedBlock,
  type Playhead,
  type Spot,
  type TimelineItem,
  type TimelineView,
} from './buildThread';
import type { Thread } from './threadTypes';

export const zoomMs = 380;
const ease = cubicBezier(0.2, 0.8, 0.2, 1);

const visiblePx = 0.25;
const cutGapPx = 6;
// The thread has to have been over this long for late news to be applied fast.
const overMs = 1500;
// Frames further apart than this were not being watched.
const unwatchedMs = 1000;
// A starting bar stands for no time, so it is given this much of the width.
const startingWidth = 0.12;
const still = (): Correction => ({ x: 0, v: 0 });

type Drawn = { x: number; width: number; label: string };

type Placed = {
  block: PlannedBlock;
  el: HTMLElement;
  label: HTMLElement;
  icon: HTMLElement | null;
  name: HTMLElement;
  time: HTMLElement;
  left: Correction;
  right: Correction;
  // Where it was last put, to spare writes that could not be seen.
  drawn: Drawn;
  hidden: boolean;
};

export type Chrome = {
  view: TimelineView;
  canBack: boolean;
  canForward: boolean;
  // Ids of the bars whose end the timeline has not reached yet.
  going: ReadonlySet<string>;
};

type Elements = {
  root: HTMLElement | null;
  chart: HTMLElement | null;
  ticks: HTMLElement | null;
  grid: HTMLElement | null;
  band: HTMLElement | null;
  edges: [HTMLElement | null, HTMLElement | null];
  cursor: HTMLElement | null;
  // The time chips of the pointer, and of the two ends of a range.
  chips: [HTMLElement | null, HTMLElement | null, HTMLElement | null];
  thumb: HTMLElement | null;
  tip: HTMLElement | null;
};

// Owns the timeline's view: which work is on screen, what is selected, and the
// history of both. React draws each block once per read; every frame after that
// is written straight to the elements, and only to those that moved by enough to
// see, so live work grows and the view zooms without rendering.
function createController(onChrome: (chrome: Chrome) => void, initial: TimelineView) {
  const els: Elements = {
    root: null,
    chart: null,
    ticks: null,
    grid: null,
    band: null,
    edges: [null, null],
    cursor: null,
    chips: [null, null, null],
    thumb: null,
    tip: null,
  };
  let plan = planTimeline({ runs: [] } as unknown as Thread);
  let runs: Thread['runs'] = [];
  let placed = new Map<string, Placed>();
  let cutEls: HTMLElement[] = [];
  // The blocks row by row, earliest first within each.
  let rows: Placed[] = [];
  let view = initial;
  let history = visit(newHistory(), initial);
  // The stretch of work on screen as of the last frame; none is all of it.
  let shown: AxisWindow | undefined;
  // Ids of the blocks of the run being followed.
  let runIds: string[] = [];
  let width = 1000;
  let charWidth = 7.2;
  let measured = measureTimeline(plan, 0);
  // All the work so far, as drawn: the measure plus any correction under way.
  let total = 0;
  let totalFix = still();
  let growing = 0;
  // Set while a read is taken in, when the total changes for other reasons.
  let loading = false;
  let head: Playhead = { at: 0, delay: startDelayMs };
  let running = false;
  // How far the playhead may go, and when the read that said so was made.
  let horizon = Infinity;
  let readAt: number | undefined;
  // When the playhead passed the end of a thread with nothing open.
  let overSince: number | undefined;
  let lateness: number[] = [];
  let going: ReadonlySet<string> = new Set();
  let nextEnd = Infinity;
  // The screen shows fraction `p` of the axis at `(p * s - o) * width`.
  let transform = { s: 1, o: 0 };
  let tween: { s: number; o: number; start: number } | undefined;
  let frame = 0;
  let last = 0;
  let pointer: { x: number; y: number } | undefined;
  let hovered: HTMLElement | null = null;
  let focused: string | undefined;
  let press: { x: number; block?: string; dragging: boolean; now: number } | undefined;
  let thumbPress: { x: number; place: number } | undefined;

  const reduced = () => window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  const screenX = (place: number) => (place * transform.s - transform.o) * width;
  const placeOfX = (x: number) => (x / width + transform.o) / transform.s;

  function publish() {
    const { at, entries } = history;
    onChrome({ view, canBack: at > 0, canForward: at < entries.length - 1, going });
  }

  function show(el: HTMLElement | null, x?: number, text?: string) {
    if (!el) return;
    el.style.display = x === undefined ? 'none' : 'block';
    if (x !== undefined) el.style.left = `${x}px`;
    if (text !== undefined) write(el, text);
  }

  // Where the axis's labels and the chips over them are, in pixels.
  let tickSpans: AxisWindow[] = [];
  const chipSpans: Array<AxisWindow | undefined> = [undefined, undefined, undefined];
  const chipWidth = (text: string) => text.length * charWidth + 12;

  // Chips are centred on `x`, and stay whole and inside the chart.
  function showChip(i: 0 | 1 | 2, x?: number, text = '') {
    if (x === undefined) {
      chipSpans[i] = undefined;
      return show(els.chips[i]);
    }
    const half = chipWidth(text) / 2;
    const at = Math.max(half, Math.min(width - half, x));
    chipSpans[i] = [at - half, at + half];
    show(els.chips[i], at, text);
  }

  // A label that a chip would cover, or half cover, gives way to it.
  function uncover() {
    if (!els.ticks) return;
    tickSpans.forEach(([left, right], i) => {
      const el = els.ticks?.children[i] as HTMLElement | undefined;
      const covered = chipSpans.some((chip) => chip && left < chip[1] + 4 && right > chip[0] - 4);
      if (el) el.style.visibility = covered ? 'hidden' : 'visible';
    });
  }

  // How finely the pointer and the ends of the axis need telling apart.
  function resolution() {
    const [a, b] = placesOf(total, shown);
    return tickStep((b - a) * total);
  }

  const timeUnder = (x: number) => timeLabel(placeOfX(x) * total, resolution());

  function drawRange() {
    let from: number | undefined;
    let to: number | undefined;
    if (press?.dragging) {
      from = Math.min(press.x, press.now);
      to = Math.max(press.x, press.now);
    } else if (view.mode !== 'item' && view.band) {
      from = screenX(view.band[0] / (total || 1));
      to = screenX(view.band[1] / (total || 1));
    }
    const [edgeA, edgeB] = els.edges;
    const off = from === undefined || to === undefined || to <= 0 || from >= width;
    if (els.band) {
      els.band.style.display = off ? 'none' : 'block';
      if (!off) {
        const left = Math.max(from as number, 0);
        els.band.style.left = `${left}px`;
        els.band.style.width = `${Math.min(to as number, width) - left}px`;
      }
    }
    // An end that sits on the edge is still on screen, however the sums round.
    const inside = (x?: number) =>
      !off && x !== undefined && x >= -0.5 && x <= width + 0.5 ? x : undefined;
    const a = inside(from);
    const b = inside(to);
    show(edgeA, a);
    show(edgeB, b === undefined ? undefined : Math.min(b, width - 1));
    const startText = a === undefined ? '' : timeUnder(a);
    const endText = b === undefined ? '' : timeUnder(b);
    // Two ends close together have their chips side by side.
    const apart = (chipWidth(startText) + chipWidth(endText)) / 2 + 2;
    const short = a !== undefined && b !== undefined ? Math.max(apart - (b - a), 0) / 2 : 0;
    let startAt = a === undefined ? undefined : a - short;
    let endAt = b === undefined ? undefined : b + short;
    if (startAt !== undefined && endAt !== undefined) {
      startAt = Math.max(startAt, chipWidth(startText) / 2);
      endAt = Math.min(Math.max(endAt, startAt + apart), width - chipWidth(endText) / 2);
      startAt = Math.min(startAt, endAt - apart);
    }
    showChip(1, startAt, startText);
    showChip(2, endAt, endText);
    uncover();
  }

  function drawAxis() {
    const [a, b] = placesOf(total, shown);
    const marks = axisTicks(total, shown, width, charWidth);
    const empty = total <= 0;
    const step = resolution();
    const labels = empty
      ? []
      : [
          { label: timeLabel(a * total, step), x: 0 },
          ...marks,
          { label: timeLabel(b * total, step), x: undefined },
        ];
    if (els.ticks) {
      sync(els.ticks, labels.length, 'absolute top-0 whitespace-nowrap', (el, i) => {
        const tick = labels[i] as { label: string; x?: number };
        write(el, tick.label);
        el.style.left = tick.x === undefined ? 'auto' : `${tick.x}px`;
        el.style.right = tick.x === undefined ? '0' : 'auto';
      });
    }
    tickSpans = labels.map(({ label, x }) => {
      const wide = label.length * charWidth;
      return x === undefined ? [width - wide, width] : [x, x + wide];
    });
    if (els.grid) {
      const lines = empty ? [] : [0, ...marks.map((m) => m.x), width - 1];
      sync(els.grid, lines.length, gridClass, (el, i) => {
        el.style.left = `${lines[i]}px`;
      });
    }
    if (els.thumb) {
      const track = els.thumb.parentElement;
      const thumbWidth = Math.max((b - a) * width, 24);
      els.thumb.style.left = `${Math.min(a * width, width - thumbWidth)}px`;
      els.thumb.style.width = `${thumbWidth}px`;
      if (track) {
        track.style.visibility = shown ? 'visible' : 'hidden';
        els.thumb.setAttribute('aria-valuenow', String(Math.round(a * 100)));
      }
    }
  }

  // The work a bar stands for, as far as the timeline has got.
  const length = (block: PlannedBlock) =>
    (measured.work[block.to] ?? measured.total) - (measured.work[block.from] ?? 0);
  const reached = (block: PlannedBlock) => (plan.times[block.from] ?? 0) <= head.at;

  // Where a bar is drawn, in work: what was measured, plus any correction.
  function drawnSpan({ block, left, right }: Placed): AxisWindow {
    const start = measured.work[block.from] ?? 0;
    const from = start + left.x;
    return [from, Math.max(start + length(block) + right.x, from)];
  }

  // Where an item is now. A run that was starting has since taken its own id.
  function span({ type, id }: TimelineItem): AxisWindow | undefined {
    const ids = type === 'run' ? runIds : [id, id.replace(/:queued$/, '')];
    let from = Infinity;
    let to = -Infinity;
    for (const each of ids) {
      const item = placed.get(each);
      if (!item || item.block.starting || !reached(item.block)) continue;
      const [a, b] = drawnSpan(item);
      from = Math.min(from, a);
      to = Math.max(to, b);
    }
    return to >= from ? [from, to] : undefined;
  }

  function drawTip() {
    const tip = els.tip;
    if (!tip) return;
    const el = hovered ?? (focused ? placed.get(focused)?.el : undefined);
    const item = el && placed.get(el.dataset.block ?? '');
    if (!el || !item || press?.dragging) {
      tip.style.display = 'none';
      return;
    }
    const [name, time] = tip.children as unknown as HTMLElement[];
    if (!name || !time) return;
    write(name, item.block.label);
    write(time, item.block.starting ? '' : timeLabel(length(item.block)));
    tip.style.display = 'block';
    let x: number;
    let y: number;
    if (hovered && pointer) {
      x = pointer.x;
      y = pointer.y + 18;
    } else {
      const box = el.getBoundingClientRect();
      const chart = els.chart?.getBoundingClientRect();
      x = chart
        ? (Math.max(box.left, chart.left) + Math.min(box.right, chart.right)) / 2
        : box.left;
      y = box.bottom + 8;
    }
    const half = tip.offsetWidth / 2;
    tip.style.left = `${Math.max(8, Math.min(window.innerWidth - half * 2 - 8, x - half))}px`;
    tip.style.top = `${y}px`;
  }

  // Which bars the timeline is still growing, told to React when that changes.
  function follow() {
    const next: string[] = [];
    nextEnd = Infinity;
    for (const { block } of placed.values()) {
      const end = plan.times[block.to] ?? Infinity;
      if (block.starting || end <= head.at) continue;
      next.push(block.id);
      nextEnd = Math.min(nextEnd, end);
    }
    if (next.length === going.size && next.every((id) => going.has(id))) return;
    going = new Set(next);
    publish();
  }

  function hide(item: Placed, off: boolean) {
    if (off === item.hidden) return;
    item.hidden = off;
    item.el.style.visibility = off ? 'hidden' : '';
  }

  function draw(stamp: number): boolean {
    const dt = Math.min(Math.max(stamp - last, 0), 100) / 1000;
    const unwatched = stamp - last > unwatchedMs;
    last = stamp;
    head = advancePlayhead(head, Date.now(), dt, playheadDelay(lateness), horizon);
    // Back from a hidden tab or an idle spell: show how things stand, at once.
    if (unwatched) {
      head = { ...head, at: caughtUp() };
      totalFix = still();
      for (const item of placed.values()) item.left = item.right = still();
    }
    const was = measured.total;
    measured = measureTimeline(plan, head.at);
    const ended = !running && head.at >= (plan.times[plan.times.length - 1] ?? 0);
    overSince = ended ? overSince ?? stamp : undefined;
    const over = overSince !== undefined && stamp - overSince >= overMs;
    growing +=
      ((dt > 0 && !loading ? (measured.total - was) / (dt * 1000) : growing) - growing) * 0.2;
    const growth = over ? undefined : Math.max(Math.min(growing, 1), 0);
    totalFix = easeCorrection(totalFix, dt, growth);
    let moving = totalFix.x !== 0;
    total = measured.total + totalFix.x;
    const whole = total || 1;
    for (const item of placed.values()) {
      item.left = easeCorrection(item.left, dt, growth);
      item.right = easeCorrection(item.right, dt, growth);
      if (item.left.x !== 0 || item.right.x !== 0) moving = true;
    }
    shown = windowOf(view, total, span);
    const [a, b] = placesOf(total, shown);
    const target = { s: 1 / (b - a), o: a / (b - a) };
    if (tween) {
      const k = ease((stamp - tween.start) / zoomMs);
      transform = {
        s: tween.s + (target.s - tween.s) * k,
        o: tween.o + (target.o - tween.o) * k,
      };
      if (stamp - tween.start >= zoomMs) tween = undefined;
      else moving = true;
    } else transform = target;
    if (head.at >= nextEnd) follow();

    const spots: Spot<Placed>[] = [];
    for (const item of rows) {
      const { block } = item;
      // Before the playhead gets to a new thread, what opens it is all there is.
      const opening = block.from === 0 && block.kind === 'agent';
      if (!reached(block) && !opening) {
        hide(item, true);
        continue;
      }
      const [start, end] = drawnSpan(item);
      let place = start / whole;
      let share = opening && total <= 0 ? 1 : (end - start) / whole;
      if (block.starting) {
        place = Math.min(place, 1 - startingWidth);
        share = startingWidth;
      }
      spots.push({ item, row: block.depth, place, end: place + share });
    }

    // The last frame before coming to rest is written exactly.
    const exact = over && !moving && !tween;
    for (const { item, place, end, next } of keepApart(spots)) {
      const { block } = item;
      const x = screenX(place);
      // Never into its neighbour, however either is being eased.
      const room = (next - place) * transform.s * width - 1;
      const w = Math.max(Math.min(Math.max((end - place) * transform.s * width - 1, 3), room), 0);

      const off = w <= 0 || x + w <= 0 || x >= width;
      hide(item, off);
      if (off) continue;

      const duration = block.starting || !reached(block) ? '' : timeLabel(length(block));
      const unmoved =
        !exact &&
        Math.abs(x - item.drawn.x) < visiblePx &&
        Math.abs(w - item.drawn.width) < visiblePx &&
        duration === item.drawn.label;
      if (unmoved) continue;
      item.drawn = { x, width: w, label: duration };
      item.el.style.left = `${x}px`;
      item.el.style.width = `${w}px`;

      // The label keeps to the part of the block that is on screen.
      const from = Math.max(x, 0);
      const fit = fitLabel({
        visible: Math.min(x + w, width) - from,
        name: item.block.label,
        time: duration,
        agent: item.block.kind === 'agent',
        endVisible: x + w <= width + 0.5,
        charWidth,
      });
      item.label.style.display = fit ? '' : 'none';
      item.time.style.display = fit?.time ? '' : 'none';
      if (!fit) continue;
      item.label.style.left = `${from - x + 8}px`;
      if (item.icon) item.icon.style.display = fit.icon ? '' : 'none';
      write(item.name, fit.text);
      if (fit.time) write(item.time, duration);
    }

    // Runs over in an instant would leave a pair of lines: the first stands for both.
    let lastCut = -Infinity;
    cutEls.forEach((cut, i) => {
      const moment = plan.cuts[i] as number;
      const x = screenX((measured.work[moment] ?? 0) / whole);
      const seen = (plan.times[moment] ?? 0) <= head.at && x - lastCut >= cutGapPx;
      if (seen) lastCut = x;
      cut.style.visibility = seen ? '' : 'hidden';
      cut.style.left = `${x}px`;
    });
    drawAxis();
    drawRange();
    if (!press) point();
    drawTip();
    if (els.chart) {
      els.chart.dataset.total = String(Math.round(total));
      els.chart.dataset.delay = String(Math.round(Date.now() - head.at));
      els.chart.dataset.window = shown ? shown.map((ms) => Math.round(ms)).join(' ') : '';
    }
    return !over || moving;
  }

  function step(stamp: number) {
    frame = 0;
    if (draw(stamp) && !frame) frame = requestAnimationFrame(step);
  }
  // Where the playhead belongs after time in which nothing was drawn.
  const caughtUp = () => Math.max(head.at, Math.min(Date.now() - head.delay, horizon));

  function kick() {
    if (frame) return;
    // Nothing moved while idle, so the playhead takes its place again.
    head = { ...head, at: caughtUp() };
    last = performance.now();
    frame = requestAnimationFrame(step);
  }

  // The line, its time and the block under the pointer, wherever they are now:
  // live work moves beneath a pointer that is standing still.
  function point() {
    if (!pointer) return;
    const x = chartX(pointer.x);
    show(els.cursor, x);
    showChip(0, x, timeUnder(x));
    uncover();
    const under = blockUnder(document.elementFromPoint(pointer.x, pointer.y));
    if (under !== hovered) {
      hovered?.removeAttribute('data-hov');
      under?.setAttribute('data-hov', '');
      hovered = under;
    }
  }

  function hideHover() {
    hovered?.removeAttribute('data-hov');
    hovered = null;
    pointer = undefined;
    show(els.cursor);
    showChip(0);
    uncover();
    if (els.tip) els.tip.style.display = 'none';
  }

  const blocksOf = (next: TimelineView) =>
    next.mode === 'item' && next.item.type === 'run' ? runBlocks(plan, runs, next.item.id) : [];

  // Moves to a new view, easing the window there. `keep` is for a change that
  // leaves the window alone, so what is under the pointer stays lit.
  function apply(next: TimelineView, keep?: boolean) {
    const moved = !sameView(next, view);
    view = next;
    runIds = blocksOf(view);
    if (moved) {
      if (!reduced()) tween = { ...transform, start: performance.now() };
      if (!keep) hideHover();
    }
    publish();
    kick();
  }

  function go(next: TimelineView, keep?: boolean) {
    history = visit(history, next);
    apply(next, keep);
  }

  function travel(by: number) {
    const next = history.entries[history.at + by];
    if (!next) return;
    history = { ...history, at: history.at + by };
    apply(next);
  }

  function zoomBlock(id: string) {
    go({ mode: 'item', item: { type: 'block', id } });
  }

  function zoomRun(id: string) {
    go({ mode: 'item', item: { type: 'run', id } });
  }

  function reset() {
    go({ mode: 'all' });
  }

  // A range as if dragged over, with a little of what is either side of it.
  function zoomRange(band: AxisWindow) {
    const pad = (band[1] - band[0]) * 0.08;
    const window = zoomTo(total, (band[0] - pad) / (total || 1), (band[1] + pad) / (total || 1));
    go(window ? { mode: 'range', window, band } : { mode: 'all' });
  }

  function pan(delta: number) {
    const next = panView(view, total, shown, delta);
    if (next === view || next.mode !== 'range') return;
    history = visitPan(history, next);
    view = next;
    shown = next.window;
    tween = undefined;
    hideHover();
    publish();
    kick();
  }

  // The chart's width and the width of a character of its labels.
  function size() {
    width = els.chart?.clientWidth || width;
    const probe = document.createElement('span');
    probe.style.cssText = 'position:absolute;visibility:hidden';
    probe.textContent = '0000000000';
    els.ticks?.parentElement?.appendChild(probe);
    charWidth = probe.offsetWidth / 10 || charWidth;
    probe.remove();
  }

  const chartX = (clientX: number) => {
    const box = els.chart?.getBoundingClientRect();
    return box ? Math.max(0, Math.min(box.width, clientX - box.left)) : 0;
  };
  const blockUnder = (target: Element | null) =>
    target?.closest<HTMLElement>('[data-block]') ?? null;

  return {
    els,
    zoomBlock,
    zoomRun,
    zoomRange,
    reset,
    pan,
    back: () => travel(-1),
    forward: () => travel(1),
    isZoomed: () => view.mode !== 'all' || !!view.band,

    down(event: React.PointerEvent) {
      if (event.button) return;
      press = {
        x: chartX(event.clientX),
        now: chartX(event.clientX),
        block: blockUnder(event.target as Element)?.dataset.block,
        dragging: false,
      };
      event.currentTarget.setPointerCapture(event.pointerId);
    },
    move(event: React.PointerEvent) {
      const x = chartX(event.clientX);
      if (press) {
        press.now = x;
        if (!press.dragging && Math.abs(x - press.x) > 4) {
          press.dragging = true;
          hideHover();
        }
        if (press.dragging) drawRange();
        return;
      }
      if (event.pointerType === 'touch') return;
      pointer = { x: event.clientX, y: event.clientY };
      point();
      drawTip();
    },
    up(event: React.PointerEvent) {
      if (!press) return;
      const x = chartX(event.clientX);
      const done = press;
      press = undefined;
      if (done.dragging) {
        const a = placeOfX(Math.min(x, done.x));
        const b = placeOfX(Math.max(x, done.x));
        if (Math.abs(x - done.x) > width * 0.004) {
          const pad = (b - a) * 0.08;
          const band: AxisWindow = [a * total, b * total];
          const window = zoomTo(total, a - pad, b + pad);
          go(window ? { mode: 'range', window, band } : { mode: 'all', band });
        }
        kick();
      } else if (done.block) zoomBlock(done.block);
      else if (view.mode !== 'item' && view.band) go({ ...view, band: undefined }, true);
    },
    cancel() {
      press = undefined;
      hideHover();
      kick();
    },
    // The page moved under the pointer, so what it pointed at is unknown.
    scroll() {
      if (pointer && !press) hideHover();
    },
    leave() {
      if (!press) hideHover();
    },
    focus(id: string | undefined) {
      focused = id;
      drawTip();
    },

    thumbDown(event: React.PointerEvent) {
      thumbPress = { x: event.clientX, place: placesOf(total, shown)[0] };
      event.currentTarget.setAttribute('data-drag', '');
      event.currentTarget.setPointerCapture(event.pointerId);
      event.stopPropagation();
    },
    thumbMove(event: React.PointerEvent) {
      if (!thumbPress) return;
      const place = thumbPress.place + (event.clientX - thumbPress.x) / width;
      pan(place - placesOf(total, shown)[0]);
    },
    thumbUp(event: React.PointerEvent) {
      thumbPress = undefined;
      event.currentTarget.removeAttribute('data-drag');
    },

    wheel(event: WheelEvent) {
      if (!shown) return;
      const delta =
        Math.abs(event.deltaX) > Math.abs(event.deltaY)
          ? event.deltaX
          : event.shiftKey
          ? event.deltaY
          : 0;
      if (!delta) return;
      event.preventDefault();
      const [a, b] = placesOf(total, shown);
      pan((delta / width) * (b - a));
    },

    resize() {
      size();
      for (const item of placed.values()) item.drawn.x = NaN;
      kick();
    },

    // Takes the blocks React has just drawn. What the playhead has already
    // passed and a read now says differently is eased to where it belongs.
    load(nextPlan: typeof plan, thread: Thread) {
      const first = placed.size === 0;
      const now = Date.now();
      const wasRunning = running;
      running = thread.status === 'RUNNING';
      // How old the last read's news had become when this one landed.
      if (wasRunning && readAt !== undefined && thread.readAt !== readAt) {
        lateness = [...lateness.slice(-19), now - readAt + ingestMs + 300];
      }
      readAt = thread.readAt;
      const lastMoment = nextPlan.times[nextPlan.times.length - 1] ?? 0;
      // What is over is all known, so it can be played to its end.
      horizon =
        readAt === undefined
          ? Infinity
          : running
          ? readAt - ingestMs
          : Math.max(lastMoment + 2000, readAt - ingestMs);
      // A thread is opened where the playhead is, and a finished one complete.
      if (first) {
        head = { at: Math.min(now - head.delay, horizon), delay: head.delay };
        if (!running) head.at = Math.max(head.at, lastMoment);
      }

      const before = measureTimeline(plan, head.at);
      const after = measureTimeline(nextPlan, head.at);
      const ease = !first && !reduced();
      // Carries what is still being eased, and adds how far this read moves it.
      const carry = (old: Correction, was: number, is: number) =>
        ease ? { x: was + old.x - is, v: old.v } : still();
      totalFix = carry(totalFix, before.total, after.total);
      total = after.total + totalFix.x;

      const elements = els.chart?.querySelectorAll<HTMLElement>('[data-block]') ?? [];
      const byId = new Map(nextPlan.blocks.map((block) => [block.id, block]));
      // Whether any bar already drawn is changing rows.
      const moving = nextPlan.blocks.some((block) => {
        const old = placed.get(block.id);
        return !!old && old.block.depth !== block.depth;
      });
      const next = new Map<string, Placed>();
      elements.forEach((el) => {
        const id = el.dataset.block ?? '';
        const block = byId.get(id);
        const label = el.querySelector<HTMLElement>('[data-label]');
        const name = el.querySelector<HTMLElement>('[data-name]');
        const time = el.querySelector<HTMLElement>('[data-time]');
        if (!block || !label || !name || !time) return;
        const old = placed.get(id);
        let left = still();
        let right = still();
        if (old) {
          const span = (b: PlannedBlock, m: typeof before) => {
            const from = m.work[b.from] ?? m.total;
            return [from, m.work[b.to] ?? m.total] as const;
          };
          const [wasLeft, wasRight] = span(old.block, before);
          const [isLeft, isRight] = span(block, after);
          // Each end on its own, so that one which has not moved stays put.
          left = carry(old.left, wasLeft, isLeft);
          right = carry(old.right, wasRight, isRight);
        } else if (ease) {
          // A new bar shares the correction under way, so that it fits the axis.
          const from = after.work[block.from] ?? after.total;
          const share = totalFix.x / (after.total || 1);
          left = { x: share * from, v: 0 };
          right = { x: share * (after.work[block.to] ?? after.total), v: 0 };
        }
        const late = (nextPlan.times[block.from] ?? 0) < head.at - 300;
        if (!old && ease && moving) {
          // A new bar may take the row another is leaving, so it waits for that.
          el.animate?.([{ opacity: 0 }, { opacity: 0, offset: 0.5 }, { opacity: 1 }], zoomMs * 2);
        } else if (!old && ease && late) {
          // Told of too late to grow in its turn, so it fades in where it is.
          el.animate?.([{ opacity: 0 }, { opacity: 1 }], 500);
        }
        next.set(id, {
          block,
          el,
          label,
          icon: el.querySelector<HTMLElement>('[data-icon]'),
          name,
          time,
          left,
          right,
          // An element already in place is only written again if it has moved.
          ...(old?.el === el
            ? { drawn: old.drawn, hidden: old.hidden }
            : { drawn: { x: NaN, width: NaN, label: '' }, hidden: false }),
        });
      });
      placed = next;
      rows = [...next.values()].sort(
        (a, b) => a.block.depth - b.block.depth || a.block.from - b.block.from
      );
      cutEls = [...(els.chart?.querySelectorAll<HTMLElement>('[data-cut]') ?? [])];
      plan = nextPlan;
      runs = thread.runs;
      runIds = blocksOf(view);
      hovered = hovered?.isConnected ? hovered : null;
      follow();
      cancelAnimationFrame(frame);
      frame = 0;
      const stamp = performance.now();
      // Sized before the first frame, so that it is not seen to move.
      if (first) {
        size();
        last = stamp;
      }
      loading = true;
      const more = draw(stamp);
      loading = false;
      if (more) frame = requestAnimationFrame(step);
    },

    // Forgets everything, for another thread.
    clear() {
      placed = new Map();
      rows = [];
      view = { mode: 'all' };
      history = newHistory();
      shown = undefined;
      runIds = [];
      transform = { s: 1, o: 0 };
      tween = undefined;
      totalFix = still();
      growing = 0;
      overSince = undefined;
      head = { at: 0, delay: startDelayMs };
      lateness = [];
      horizon = Infinity;
      readAt = undefined;
      running = false;
      going = new Set();
      publish();
    },

    stop() {
      cancelAnimationFrame(frame);
      frame = 0;
    },
  };
}

export const gridClass = 'bg-canvasMuted absolute inset-y-0 w-px';

function sync(
  parent: HTMLElement,
  count: number,
  className: string,
  update: (el: HTMLElement, i: number) => void
) {
  while (parent.children.length > count) parent.lastElementChild?.remove();
  while (parent.children.length < count) {
    const el = document.createElement('span');
    el.className = className;
    parent.appendChild(el);
  }
  for (let i = 0; i < count; i++) update(parent.children[i] as HTMLElement, i);
}

function write(el: HTMLElement, text: string) {
  if (el.textContent !== text) el.textContent = text;
}

export type LiveTimeline = ReturnType<typeof useLiveTimeline>;

export function useLiveTimeline(thread: Thread, initial: TimelineView = { mode: 'all' }) {
  const plan = useMemo(() => planTimeline(thread), [thread]);
  const [chrome, setChrome] = useState<Chrome>({
    view: initial,
    canBack: initial.mode !== 'all',
    canForward: false,
    going: new Set(),
  });
  const [controller] = useState(() => createController(setChrome, initial));
  const key = useRef(thread.key);
  const item = chrome.view.mode === 'all' ? undefined : chrome.view.item;
  const trail =
    item?.type === 'block'
      ? crumbsFor(plan, thread.runs, item.id) ??
        crumbsFor(plan, thread.runs, item.id.replace(/:queued$/, ''))
      : undefined;

  useLayoutEffect(() => {
    if (key.current !== thread.key) controller.clear();
    key.current = thread.key;
    controller.load(plan, thread);
  }, [controller, plan, thread]);

  useEffect(() => {
    const chart = controller.els.chart;
    if (!chart) return;
    const observer = new ResizeObserver(() => controller.resize());
    observer.observe(chart);
    void document.fonts?.ready.then(() => controller.resize());
    chart.addEventListener('wheel', controller.wheel, { passive: false });
    // Escape also works once a click has left nothing focused.
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== 'Escape' || event.target !== document.body || !controller.isZoomed())
        return;
      controller.reset();
    };
    window.addEventListener('keydown', onKey);
    window.addEventListener('scroll', controller.scroll, true);
    return () => {
      observer.disconnect();
      chart.removeEventListener('wheel', controller.wheel);
      window.removeEventListener('keydown', onKey);
      window.removeEventListener('scroll', controller.scroll, true);
      controller.stop();
    };
  }, [controller]);

  return { plan, chrome, trail, controller };
}
