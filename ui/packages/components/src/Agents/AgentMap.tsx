import {
  Fragment,
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type ReactNode,
} from 'react';
import { cn } from '@inngest/components/utils/classNames';
import { Link, type LinkComponentProps } from '@tanstack/react-router';

import { AgentIcon } from './AgentIcon';
import { Path } from './Timeline';
import type { AgentMapData, MapAgent, MapTool } from './agentMapTypes';
import { Panel, focusRing, hairline, percent } from './primitives';
import { historyKey } from './threadShared';

export type { AgentMapData, MapAgent, MapHelper, MapTool } from './agentMapTypes';

// The design's 900px canvas. Under `columns` there is no room for a side each,
// so everything hangs below the agent instead.
const widest = 900;
const columns = 560;
const narrowest = 200;
// Under this the tree takes less of an indent, to leave the names room.
const tight = 280;
const top = 30;
const toolPitch = 50;
const helperPitch = 66;
const sizes = { centre: 64, helper: 44, tool: 36, more: 36 };
// With more than one over this, the rest are folded away.
const cap = 5;
const popWidth = 293;

const ease = 'cubic-bezier(.2,.8,.2,1)';
const moving = `left .32s ${ease}, top .32s ${ease}`;
const tileMoving = `${moving}, width .32s, height .32s, border-radius .32s, background-color .2s, color .2s, opacity .15s, border-color .15s`;
const labelMoving = `${moving}, opacity .15s`;

// Which helpers have been stepped into, and whether the tools are unfolded.
type View = { down: string[]; expanded: boolean };

// Kept per history entry, so Back returns to the same view.
const views = new Map<string, View>();

// The maps already shown: one of these does not make its entrance again.
const seen = new Set<string>();

export type ToolAction = { label: string; run: () => void };

type Props = {
  // Nothing when the page is narrowed to where there is no agent.
  data: AgentMapData | undefined;
  title?: string;
  // Makes a tool's tile pick its calls on the page around the map.
  onPickTool?: (tool: MapTool) => void;
  // The key of what that page has selected.
  selected?: string;
  // What a tool's popover offers instead of its link to the threads.
  toolAction?: (tool: MapTool) => ToolAction | undefined;
  id?: string;
};

type Tile = {
  // Stays with an agent or tool wherever it moves, so that it slides there.
  key: string;
  role: 'centre' | 'helper' | 'tool' | 'more';
  name: string;
  x: number;
  y: number;
  calls: number;
  failed: number;
  running: number;
  hot: boolean;
  node?: string;
  tool?: MapTool;
  label: LabelPlace;
};

type LabelPlace = {
  left: number;
  top: number;
  transform: string;
  maxWidth: number;
  align: 'items-start' | 'items-center' | 'items-end';
};

type Heading = { text: string; left: number; top: number; end: boolean };

type Edge = { key: string; tile: string; d: string; width: number; kind: 'line' | 'hot' | 'more' };

const agentKey = (id: string) => `agent:${id.slice(id.lastIndexOf('>') + 1)}`;

const singular = (unit: string, count: number) => (count === 1 ? unit.slice(0, -1) : unit);

// Always the same commands, level or not, so that a line can be moved smoothly.
function elbow(x1: number, y1: number, x2: number, y2: number, mx: number): string {
  const down = Math.sign(y2 - y1);
  const side = Math.sign(x2 - x1);
  const r = Math.min(12, Math.abs(y2 - y1) / 2);
  return `M${x1} ${y1}L${mx - side * r} ${y1}Q${mx} ${y1} ${mx} ${y1 + down * r}L${mx} ${
    y2 - down * r
  }Q${mx} ${y2} ${mx + side * r} ${y2}L${x2} ${y2}`;
}

// A line down from the agent and across to what hangs below it, with the same
// commands as `elbow` so that one can turn into the other.
function drop(x1: number, y1: number, x2: number, y2: number): string {
  const r = 12;
  return `M${x1} ${y1}L${x1} ${y2 - r}Q${x1} ${y2} ${
    x1 + r
  } ${y2}L${x2} ${y2}Q${x2} ${y2} ${x2} ${y2}L${x2} ${y2}`;
}

const counted = (count: number, what: string) => `${count} ${count === 1 ? what : `${what}S`}`;

function layoutOf(agent: MapAgent, centre: string, hotRate: number, width: number, open: boolean) {
  const tools = [...agent.tools].sort((a, b) => b.calls - a.calls);
  const folded = tools.length > cap + 1 && !open;
  const shown = folded ? tools.slice(0, cap) : tools;
  const hidden = tools.slice(shown.length);
  const rows = shown.length + (folded ? 1 : 0);
  const helpers = agent.helpers;
  const unfolded = open && tools.length > cap + 1;
  const tree = width < columns;
  const headings: Heading[] = [];

  // Where everything goes.
  let cx: number;
  let cy: number;
  let height: number;
  let helperX: number;
  let toolX: number;
  let helperY: (i: number) => number;
  let toolY: (i: number) => number;
  // How far each column stands from the agent; less when there is less room.
  const side = Math.min(188, Math.max(116, width / 2 - 214));
  if (tree) {
    cx = width < tight ? 36 : 52;
    cy = 34;
    helperX = toolX = width < tight ? 72 : 116;
    let below = cy + 46;
    const group = (count: number, pitch: number, what: string) => {
      if (count)
        headings.push({
          text: counted(what === 'TOOL' ? tools.length : count, what),
          left: helperX - 18,
          top: below,
          end: false,
        });
      const first = below + 24 + pitch / 2;
      if (count) below = first + (count - 0.5) * pitch + 12;
      return (i: number) => first + i * pitch;
    };
    helperY = group(helpers.length, 56, 'HELPER');
    toolY = group(rows, 46, 'TOOL');
    height = below + (unfolded ? 32 : 0);
  } else {
    const tall = Math.max(rows * toolPitch, helpers.length * helperPitch, 200);
    cy = top + tall / 2 - 14;
    height = top + tall + (unfolded ? 40 : 0);
    // With one column only, the pair of them is centred rather than the agent.
    const lopsided = Math.sign(helpers.length) - Math.sign(tools.length);
    cx = width / 2 + (lopsided * side) / 2;
    helperX = cx - side;
    toolX = cx + side;
    toolY = (i) => cy + (i - (rows - 1) / 2) * toolPitch;
    helperY = (i) => cy + (i - (helpers.length - 1) / 2) * helperPitch;
    if (helpers.length) {
      headings.push({
        text: counted(helpers.length, 'HELPER'),
        left: helperX - 36,
        top: 0,
        end: true,
      });
    }
    if (tools.length) {
      headings.push({ text: counted(tools.length, 'TOOL'), left: toolX + 32, top: 0, end: false });
    }
  }

  // Where the lines turn up and down, and the room between them.
  const bend = 32 + (side - 50) * 0.4855;
  const between = 2 * Math.floor(bend - 8);

  const after = (x: number, y: number): LabelPlace => ({
    left: x,
    top: y,
    transform: 'translateY(-50%)',
    maxWidth: width - x - 4,
    align: 'items-start',
  });
  const labels = {
    centre: tree
      ? after(cx + 46, cy)
      : {
          left: cx,
          top: cy + 40,
          transform: 'translateX(-50%)',
          maxWidth: between,
          align: 'items-center' as const,
        },
    helper: (y: number) =>
      tree
        ? after(helperX + 34, y)
        : {
            left: helperX - 36,
            top: y,
            transform: 'translate(-100%, -50%)',
            maxWidth: helperX - 44,
            align: 'items-end' as const,
          },
    tool: (y: number) => after(toolX + (tree ? 34 : 32), y),
  };

  const hot = (calls: number, failed: number) => calls > 0 && failed / calls >= hotRate;
  const most = Math.max(1, ...shown.map((t) => t.calls), ...helpers.map((h) => h.calls));
  const weight = (calls: number) => 1 + (calls / most) * 4;

  const tiles: Tile[] = [
    {
      key: agentKey(centre),
      role: 'centre',
      name: agent.name,
      x: cx,
      y: cy,
      calls: agent.count,
      failed: agent.failed,
      running: agent.running,
      hot: false,
      node: centre,
      label: labels.centre,
    },
    ...helpers.map(
      (helper, i): Tile => ({
        ...helper,
        // An agent may ask another of itself.
        key: agentKey(helper.id) === agentKey(centre) ? `self:${helper.id}` : agentKey(helper.id),
        role: 'helper',
        x: helperX,
        y: helperY(i),
        hot: hot(helper.calls, helper.failed),
        node: helper.id,
        label: labels.helper(helperY(i)),
      })
    ),
    ...shown.map(
      (tool, i): Tile => ({
        ...tool,
        key: `tool:${tool.name}`,
        role: 'tool',
        x: toolX,
        y: toolY(i),
        hot: hot(tool.calls, tool.failed),
        tool,
        label: labels.tool(toolY(i)),
      })
    ),
  ];
  const moreY = rows ? toolY(rows - 1) : cy;
  if (folded) {
    tiles.push({
      key: 'more',
      role: 'more',
      name: `${hidden.length} more tools`,
      x: toolX,
      y: moreY,
      calls: hidden.length,
      failed: hidden.reduce((sum, t) => sum + t.failed, 0),
      running: 0,
      hot: false,
      label: labels.tool(moreY),
    });
  }

  // Where a line meets a tile.
  const meets = (tile: Tile) =>
    tree || tile.x > cx ? tile.x - sizes[tile.role] / 2 : tile.x + sizes[tile.role] / 2;
  const route = (tile: Tile) => {
    if (tree) return drop(cx, cy + 32, meets(tile), tile.y);
    const direction = Math.sign(tile.x - cx);
    return elbow(cx + direction * 32, cy, meets(tile), tile.y, cx + direction * bend);
  };
  const hotFrom = (tile: Tile) => (tree ? cx + 14 : cx + Math.sign(tile.x - cx) * (bend + 14));
  // Thinner lines first, so that the heavier ones lie on top.
  const byWeight = (a: Tile, b: Tile) => a.calls - b.calls;
  const lines = (role: Tile['role']): Edge[] => {
    const own = tiles.filter((tile) => tile.role === role);
    return [
      ...[...own].sort(byWeight).map(
        (tile): Edge => ({
          key: tile.key,
          tile: tile.key,
          kind: 'line',
          width: weight(tile.calls),
          d: route(tile),
        })
      ),
      ...own
        .filter((tile) => tile.hot)
        .map(
          (tile): Edge => ({
            key: `${tile.key}:hot`,
            tile: tile.key,
            kind: 'hot',
            width: weight(tile.calls),
            d: `M${hotFrom(tile)} ${tile.y}L${meets(tile)} ${tile.y}`,
          })
        ),
    ];
  };
  const more = tiles.find((tile) => tile.role === 'more');
  const edges: Edge[] = [
    ...(more
      ? [{ key: 'more', tile: 'more', kind: 'more' as const, width: 1, d: route(more) }]
      : []),
    ...lines('tool'),
    ...lines('helper'),
  ];

  return {
    tiles,
    edges,
    height,
    headings,
    linkLeft: toolX + (tree ? 34 : 32),
    toolCount: tools.length,
    hidden,
    folded,
    moreY,
  };
}

function useReducedMotion(): boolean {
  const query = '(prefers-reduced-motion: reduce)';
  const [reduced, setReduced] = useState(
    () => typeof window !== 'undefined' && window.matchMedia(query).matches
  );
  useEffect(() => {
    const media = window.matchMedia(query);
    const update = () => setReduced(media.matches);
    media.addEventListener('change', update);
    return () => media.removeEventListener('change', update);
  }, []);
  return reduced;
}

function scrollerOf(element: Element): Element | null {
  let at = element.parentElement;
  while (at && !/auto|scroll/.test(getComputedStyle(at).overflowY)) at = at.parentElement;
  return at;
}

// The tiles that have just left, kept long enough to fade out.
function useLeaving(tiles: Tile[], still: boolean): Tile[] {
  const last = useRef(new Map<string, Tile>());
  const [, drop] = useState(0);
  const present = new Set(tiles.map((tile) => tile.key));
  const gone = still ? [] : [...last.current.values()].filter((tile) => !present.has(tile.key));
  const names = gone.map((tile) => tile.key).join(' ');
  useLayoutEffect(() => {
    for (const tile of tiles) last.current.set(tile.key, tile);
  });
  useEffect(() => {
    if (!names) return;
    const timer = setTimeout(() => {
      for (const key of names.split(' ')) last.current.delete(key);
      drop((n) => n + 1);
    }, 180);
    return () => clearTimeout(timer);
  }, [names]);
  return gone;
}

function fade(duration: number, delay = 0) {
  return (element: Element | null) => {
    if (!element || window.matchMedia('(prefers-reduced-motion: reduce)').matches) return;
    element.animate([{ opacity: 0, offset: 0 }], { duration, delay, fill: 'backwards' });
  };
}
const fadeTile = fade(150);
const fadeLabel = fade(280, 80);

// An in-app link for an href that may carry a query string.
function AppLink({
  href,
  ...props
}: React.PropsWithChildren<{
  href: string;
  className?: string;
  onFocus?: () => void;
  onBlur?: () => void;
}>) {
  const [to, query] = href.split('?');
  const link = {
    ...props,
    to,
    search: query ? Object.fromEntries(new URLSearchParams(query)) : undefined,
  } as unknown as LinkComponentProps;
  return <Link {...link} />;
}

function Stat({ label, value, bad }: { label: string; value: string; bad?: boolean }) {
  return (
    <div className="flex flex-col gap-0.5">
      <span className="text-muted text-xs leading-4">{label}</span>
      <strong className={cn('font-medium', bad && 'text-error')}>{value}</strong>
    </div>
  );
}

const separator = <span aria-hidden="true">{'\u00a0 | \u00a0'}</span>;

function Metric({
  tile,
  unit,
  room,
  align,
}: {
  tile: Tile;
  unit: string;
  room: number;
  align: LabelPlace['align'];
}) {
  const parts = [
    <span key="calls">
      {tile.calls.toLocaleString('en-US')} {singular(unit, tile.calls)}
    </span>,
    tile.failed > 0 && (
      <span key="failed" className="text-error">
        {tile.failed.toLocaleString('en-US')} failed
      </span>
    ),
    tile.running > 0 && <span key="running">{tile.running.toLocaleString('en-US')} running</span>,
  ].filter((part): part is JSX.Element => Boolean(part));
  const joined = (list: JSX.Element[]) =>
    list.map((part, i) => (
      <Fragment key={part.key}>
        {i > 0 && separator}
        {part}
      </Fragment>
    ));
  const measured = useRef<HTMLSpanElement>(null);
  const [long, setLong] = useState(false);
  useLayoutEffect(() => {
    setLong((measured.current?.offsetWidth ?? 0) > room);
  });
  // The agent's own has room below it for a line each.
  const column = long && align === 'items-center';
  // Beside a tile, what is running goes under the rest, outside the label's
  // box, so that the name does not move as it comes and goes.
  const under = long && !column && tile.running > 0 ? parts[parts.length - 1] : undefined;
  return (
    <div className="text-muted relative max-w-full text-xs leading-4">
      <span ref={measured} aria-hidden="true" className="invisible absolute w-max">
        {joined(parts)}
      </span>
      {column ? (
        <div className="flex flex-col items-center">{parts}</div>
      ) : (
        <div className="truncate">{joined(under ? parts.slice(0, -1) : parts)}</div>
      )}
      {under && (
        <div className={cn('absolute top-full', align === 'items-end' ? 'right-0' : 'left-0')}>
          {under}
        </div>
      )}
    </div>
  );
}

const tileShadow =
  'shadow-[0_0_0_1px_#0e3f7e0a,0_1px_1px_-.5px_#2a33450a,0_3px_3px_-1.5px_#2a33450a,0_6px_6px_-3px_#2a33450a,0_12px_12px_-6px_#0e3f7e0a]';
// Two more tiles peeping out from behind.
const stacked =
  'shadow-[3px_-3px_0_-1px_rgb(var(--color-background-canvas-subtle)),3px_-3px_0_0_rgb(var(--color-border-muted)),6px_-6px_0_-1px_rgb(var(--color-background-canvas-subtle)),6px_-6px_0_0_rgb(var(--color-border-muted))]';

export function AgentMap({
  data,
  title = 'Agent map',
  onPickTool,
  selected,
  toolAction,
  id,
}: Props) {
  const still = useReducedMotion();
  const [entry] = useState(() => historyKey(`map:${id ?? data?.root ?? ''}`));
  const [view, setView] = useState<View>(
    () => (entry ? views.get(entry) : undefined) ?? { down: [], expanded: false }
  );
  useEffect(() => {
    if (entry) views.set(entry, view);
  }, [entry, view]);

  // The way down to the agent in the middle, as far as it is still in view.
  const path: string[] = [];
  if (data?.agents[data.root]) {
    path.push(data.root);
    for (const next of view.down) {
      const at = data.agents[path[path.length - 1] as string];
      if (!at?.helpers.some((helper) => helper.id === next) || !data.agents[next]) break;
      path.push(next);
    }
  }
  const centre = path[path.length - 1];
  const agent = centre ? data?.agents[centre] : undefined;

  const [width, setWidth] = useState<number>();
  const observer = useRef<ResizeObserver>();
  const measure = useCallback((element: HTMLDivElement | null) => {
    observer.current?.disconnect();
    if (!element) return;
    const read = () => {
      // Nothing to measure while it is not being shown.
      if (element.clientWidth === 0) return;
      setWidth(Math.min(widest, Math.max(narrowest, element.clientWidth)));
    };
    read();
    observer.current = new ResizeObserver(read);
    observer.current.observe(element);
  }, []);

  const layout =
    data && agent && centre && width
      ? layoutOf(agent, centre, data.hotRate, width, view.expanded)
      : undefined;
  const gone = useLeaving(layout?.tiles ?? [], still);

  const arrival = useRef<{ key: string; back: boolean }>();
  const arrived = useRef(false);
  if (layout && !arrival.current) {
    const key = `${window.location.pathname} ${data?.root}`;
    arrival.current = { key, back: seen.has(key) };
  }
  // The first drawing of a map that has been seen before has no motion.
  const quiet = Boolean(arrival.current?.back) && !arrived.current;
  useLayoutEffect(() => {
    if (!arrival.current) return;
    arrived.current = true;
    seen.add(arrival.current.key);
  });
  const arrive = (fadeIn: (element: Element) => void) => (element: Element | null) => {
    if (!element || element.hasAttribute('data-shown')) return;
    element.setAttribute('data-shown', '');
    if (!quiet) fadeIn(element);
  };

  // Lines fade out, and are drawn again once the tiles are nearly there.
  const shape = layout
    ? `${centre} ${view.expanded} ${layout.tiles.map((t) => `${t.key}@${t.y}`).join(' ')} ${Number(
        width && width < columns
      )}`
    : '';
  const [drawn, setDrawn] = useState('');
  if (quiet && !drawn) setDrawn(shape);
  const swapping = !still && drawn !== shape;
  const lastEdges = useRef<Edge[]>([]);
  if (!swapping) lastEdges.current = layout?.edges ?? [];
  useEffect(() => {
    if (!swapping) return;
    const timer = setTimeout(() => setDrawn(shape), 160);
    return () => clearTimeout(timer);
  }, [shape, swapping]);
  const edges = swapping ? lastEdges.current : layout?.edges ?? [];

  const [hover, setHover] = useState<string>();
  const leaving = useRef<ReturnType<typeof setTimeout>>();
  // What the popover is about; it outlives the hover while it fades.
  const popped = useRef<string>();
  const enter = (key: string) => {
    clearTimeout(leaving.current);
    setHover(key);
  };
  const stay = () => clearTimeout(leaving.current);
  const leave = () => {
    clearTimeout(leaving.current);
    leaving.current = setTimeout(() => setHover(undefined), 110);
  };
  useEffect(() => () => clearTimeout(leaving.current), []);
  const active = layout?.tiles.find((tile) => tile.key === hover && tile.role !== 'more');
  if (active) popped.current = active.key;
  const popTile = layout?.tiles.find((tile) => tile.key === popped.current);

  const buttons = useRef(new Map<string, HTMLButtonElement>());
  // Set on a click, as what was clicked may move or go. Ringed only for the keyboard.
  const focusNext = useRef<{ key: string; ring: boolean }>();
  const focusTile = (key: string, ring: boolean) => {
    focusNext.current = { key, ring };
  };
  useLayoutEffect(() => {
    const next = focusNext.current;
    const button = next && buttons.current.get(next.key);
    if (!button) return;
    focusNext.current = undefined;
    button.focus({ preventScroll: true, focusVisible: next.ring } as FocusOptions);
  });

  const stepInto = (down: string[]) => {
    stay();
    setHover(undefined);
    popped.current = undefined;
    setView({ down, expanded: false });
  };
  const unfold = (expanded: boolean, keyboard: boolean) => {
    stay();
    setHover(undefined);
    popped.current = undefined;
    if (agent) {
      const tools = [...agent.tools].sort((a, b) => b.calls - a.calls);
      focusTile(expanded ? `tool:${tools[cap]?.name}` : 'more', keyboard);
    }
    setView((current) => ({ ...current, expanded }));
  };
  const act = (tile: Tile, keyboard: boolean) => {
    if (tile.role === 'more') unfold(true, keyboard);
    else if (tile.role === 'tool' && onPickTool) {
      focusTile(tile.key, keyboard);
      onPickTool(tile.tool as MapTool);
    } else if (tile.role === 'helper' && tile.node && data?.agents[tile.node]) {
      // Back up to it when it is already on the way down.
      const at = path.indexOf(tile.node);
      focusTile(agentKey(tile.node), keyboard);
      stepInto(at >= 0 ? path.slice(1, at + 1) : [...path.slice(1), tile.node]);
    }
  };
  const clickable = (tile: Tile) =>
    tile.role === 'helper' || tile.role === 'more' || (tile.role === 'tool' && Boolean(onPickTool));
  const picked = (tile: Tile) => {
    const key = selected?.replace(/:attempt:\d+$/, '');
    return Boolean(key && tile.tool?.keys?.includes(key));
  };
  const dim = (key: string) =>
    Boolean(active && active.key !== key && layout?.tiles[0]?.key !== key);
  const transition = (value: string) => (still ? 'none' : value);

  const popover = (tile: Tile, open: boolean) => {
    const own = tile.node ? data?.agents[tile.node] : undefined;
    const label =
      tile.role === 'centre' && agent
        ? `${agent.unit[0]?.toUpperCase()}${agent.unit.slice(1)}`
        : 'Calls';
    const action = tile.tool && toolAction?.(tile.tool);
    const link =
      tile.role === 'tool'
        ? tile.tool?.href && { href: tile.tool.href, label: 'View threads' }
        : tile.role === 'centre' && own?.threadsHref
        ? { href: own.threadsHref, label: 'View threads' }
        : own?.href && { href: own.href, label: 'View agent' };
    const footer = cn('text-link rounded font-medium hover:underline', focusRing);
    const holds = { onFocus: stay, onBlur: leave };
    return (
      <div
        ref={(element) => {
          if (!element || !layout || !width) return;
          const half = sizes[tile.role] / 2;
          const tall = element.offsetHeight;
          let x: number;
          // The designed side first, and the other should that be off screen.
          let y: number;
          let other: number;
          if (tile.role === 'centre') {
            x = tile.x - popWidth / 2;
            y = tile.y - half - 10 - tall;
            other = tile.y + half + 12 + 38 + 10;
            if (y < 0) [y, other] = [other, y];
          } else {
            x = tile.role === 'helper' ? tile.x + half - popWidth : tile.x - half;
            y = tile.y + half + 8;
            other = tile.y - half - 8 - tall;
            if (y + tall > layout.height + 24) [y, other] = [other, y];
          }
          const view = scrollerOf(element)?.getBoundingClientRect();
          const origin = element.offsetParent?.getBoundingClientRect().top;
          if (view && origin !== undefined) {
            const fits = (at: number) =>
              origin + at >= view.top && origin + at + tall <= view.bottom;
            if (!fits(y) && fits(other)) y = other;
          }
          element.style.left = `${Math.max(-16, Math.min(width - element.offsetWidth + 16, x))}px`;
          element.style.top = `${y}px`;
        }}
        key={`pop:${tile.key}`}
        role="group"
        aria-label={tile.name}
        onMouseEnter={stay}
        onMouseLeave={leave}
        className={cn(
          'bg-canvasBase text-basis absolute z-10 cursor-auto rounded-lg border text-left text-sm shadow-[0_1px_2px_#0000001a,0_1px_1px_#0000000f]',
          hairline
        )}
        style={{
          width: Math.min(popWidth, (width ?? popWidth) + 16),
          opacity: open ? 1 : 0,
          visibility: open ? 'visible' : 'hidden',
          transition: transition(`opacity .12s, visibility 0s linear ${open ? '0s' : '.12s'}`),
        }}
      >
        <div className="flex flex-col gap-3 p-3">
          <div className="truncate font-mono" title={tile.name}>
            {tile.name}
          </div>
          <div className="flex justify-between gap-6">
            <Stat label={label} value={tile.calls.toLocaleString('en-US')} />
            <Stat
              label="Failed"
              value={tile.failed.toLocaleString('en-US')}
              bad={tile.failed > 0}
            />
            <Stat
              label="Failure rate"
              value={`${(tile.calls ? (tile.failed / tile.calls) * 100 : 0).toFixed(1)}%`}
            />
          </div>
        </div>
        {(action || link) && (
          <div className={cn('flex border-t px-3 py-2', hairline)}>
            {action ? (
              <button
                type="button"
                className={footer}
                onClick={(event) => {
                  action.run();
                  // The popover goes, and what it was about may have moved.
                  focusTile(tile.key, event.detail === 0);
                  stay();
                  setHover(undefined);
                }}
                {...holds}
              >
                {action.label}
              </button>
            ) : link ? (
              <AppLink href={link.href} className={footer} {...holds}>
                {link.label}
              </AppLink>
            ) : null}
          </div>
        )}
      </div>
    );
  };

  const tileButton = (tile: Tile, left: boolean) => {
    const size = sizes[tile.role];
    const hovered = active?.key === tile.key;
    return (
      <button
        key={tile.key}
        ref={(element) => {
          if (left) return;
          if (element) {
            if (!buttons.current.has(tile.key) && !quiet) fadeTile(element);
            buttons.current.set(tile.key, element);
          }
        }}
        type="button"
        tabIndex={left ? -1 : undefined}
        aria-hidden={left || undefined}
        aria-label={tile.role === 'more' ? `Show ${tile.name}` : tile.name}
        aria-pressed={tile.role === 'tool' && onPickTool ? picked(tile) : undefined}
        data-tile={left ? undefined : tile.key}
        // Not on enter, which also fires when a tile arrives under a still pointer.
        onMouseMove={() => enter(tile.key)}
        onMouseLeave={leave}
        onFocus={(event) => event.target.matches(':focus-visible') && enter(tile.key)}
        onBlur={leave}
        onClick={(event) => {
          // A click also reads the tile: no need to wait for the pointer to move.
          if (event.detail > 0 && tile.role === 'tool') enter(tile.key);
          act(tile, event.detail === 0);
        }}
        className={cn(
          'absolute grid place-items-center border',
          focusRing,
          clickable(tile) ? 'cursor-pointer' : 'cursor-default',
          tile.role === 'centre'
            ? 'bg-contrast text-onContrast border-transparent'
            : 'bg-canvasBase text-basis',
          tile.role === 'more' ? cn('text-muted text-xs font-medium', stacked) : tileShadow,
          tile.role !== 'centre' && hairline,
          tile.role !== 'centre' && hovered && 'border-[#636363] dark:border-[#b0b0b0]',
          tile.role === 'tool' &&
            picked(tile) &&
            'border-contrast ring-1 ring-[rgb(var(--color-border-contrast))]',
          tile.hot && 'border-[1.5px] border-[#e5574d] dark:border-[#cb2a1d]'
        )}
        style={{
          left: tile.x - size / 2,
          top: tile.y - size / 2,
          width: size,
          height: size,
          borderRadius: Math.round(size * 0.27),
          opacity: left ? 0 : dim(tile.key) ? 0.3 : 1,
          pointerEvents: left ? 'none' : undefined,
          transition: transition(tileMoving),
        }}
      >
        {tile.role === 'more' ? (
          `+${tile.calls}`
        ) : (
          <AgentIcon name={tile.role === 'tool' ? 'tool' : 'agent'} className="h-[48%] w-[48%]" />
        )}
      </button>
    );
  };

  const label = (tile: Tile) => {
    if (!layout || !width || tile.role === 'more' || !agent) return null;
    const { align, ...style } = tile.label;
    return (
      <div
        // A new one for each view, so that it fades in where it now belongs.
        key={`${centre}:${view.expanded}:${tile.key}`}
        ref={arrive(fadeLabel)}
        onMouseMove={() => enter(tile.key)}
        onMouseLeave={leave}
        onClick={clickable(tile) ? () => act(tile, false) : undefined}
        // Or the press takes focus from the tile before the click gives it back.
        onMouseDown={(event) => clickable(tile) && event.preventDefault()}
        className={cn(
          'absolute flex w-max flex-col gap-0.5 whitespace-nowrap text-sm',
          align,
          clickable(tile) && 'cursor-pointer'
        )}
        style={{ ...style, opacity: dim(tile.key) ? 0.3 : 1, transition: transition(labelMoving) }}
      >
        <span className="text-basis max-w-full truncate font-mono" title={tile.name}>
          {tile.name}
        </span>
        <Metric
          tile={tile}
          unit={tile.role === 'centre' ? agent.unit : 'calls'}
          room={style.maxWidth}
          align={align}
        />
      </div>
    );
  };

  return (
    <Panel
      title={
        <span className="flex min-w-0 flex-wrap items-center gap-x-3">
          {title}
          {path.length > 1 && (
            <span className="min-w-0 font-normal">
              <Path
                crumbs={path.map((node, i) => ({
                  id: node,
                  content: (
                    <>
                      <AgentIcon name="agent" className="h-3.5 w-3.5" />
                      {data?.agents[node]?.name}
                    </>
                  ),
                  go:
                    i < path.length - 1
                      ? (event) => {
                          // At the root the breadcrumb goes, and focus with it.
                          if (i === 0) focusTile(agentKey(node), event.detail === 0);
                          stepInto(path.slice(1, i + 1));
                        }
                      : undefined,
                }))}
              />
            </span>
          )}
        </span>
      }
      flush
    >
      <div
        id={id}
        className={cn('bg-canvasBase rounded-[10px] border pb-5 pt-4', hairline)}
        onKeyDown={(event) => {
          if (event.key !== 'Escape' || !active) return;
          // The page around would otherwise take it to mean its selection.
          event.preventDefault();
          buttons.current.get(active.key)?.focus({ preventScroll: true });
          stay();
          setHover(undefined);
        }}
      >
        <div ref={measure} className="flex w-full justify-center">
          {!layout ? (
            // Keyed apart from the map, which would otherwise ease from this height.
            <div
              key="empty"
              className="text-muted flex items-center text-sm"
              style={{ height: top + 200 }}
            >
              {data ? null : 'Nothing in view'}
            </div>
          ) : (
            <div
              key="map"
              className="relative shrink-0"
              style={{
                width,
                height: layout.height,
                transition: transition(`height .32s ${ease}`),
              }}
            >
              <svg
                aria-hidden="true"
                width={width}
                height={layout.height}
                className="absolute left-0 top-0 overflow-visible fill-none"
                strokeLinecap="round"
                strokeLinejoin="round"
                style={{ opacity: swapping ? 0 : 1, transition: transition('opacity .18s') }}
              >
                {edges.map((edge) => {
                  const on = !active || edge.tile === active.key;
                  return (
                    <path
                      // New lines for a new shape, so that none travels from an old one.
                      key={`${drawn}|${edge.key}`}
                      data-edge={edge.key}
                      d={edge.d}
                      strokeWidth={edge.width}
                      strokeDasharray={edge.kind === 'more' ? '3 4' : undefined}
                      className={
                        edge.kind === 'hot'
                          ? 'stroke-[#fa8d86] dark:stroke-[#cb2a1d]'
                          : active && on
                          ? 'stroke-[rgb(var(--color-foreground-base))]'
                          : 'stroke-[rgb(var(--color-background-canvas-muted))]'
                      }
                      style={{
                        opacity: on ? 1 : 0.3,
                        transition: transition(
                          'd .32s cubic-bezier(.2,.8,.2,1), stroke-width .32s, opacity .15s, stroke .15s'
                        ),
                      }}
                    />
                  );
                })}
              </svg>
              {layout.headings.map((heading) => (
                <div
                  key={heading.text.replace(/[0-9]+ (\w+?)S?$/, '$1')}
                  className="text-muted absolute whitespace-nowrap text-[11px] font-semibold leading-4 tracking-[.04em]"
                  style={{
                    left: heading.left,
                    top: heading.top,
                    transform: heading.end ? 'translateX(-100%)' : undefined,
                    transition: transition(moving),
                  }}
                >
                  {heading.text}
                </div>
              ))}
              {/* One list, so that a tile that is leaving stays the same element. */}
              {[...layout.tiles, ...gone].map((tile) => {
                const left = gone.includes(tile);
                return (
                  <Fragment key={tile.key}>
                    {tileButton(tile, left)}
                    {!left &&
                      popTile?.key === tile.key &&
                      popover(popTile, active?.key === tile.key)}
                  </Fragment>
                );
              })}
              {layout.tiles.map(label)}
              {layout.folded && (
                <button
                  key="more-link"
                  type="button"
                  ref={arrive(fadeLabel)}
                  className={cn('text-link absolute rounded text-sm font-medium', focusRing)}
                  style={{
                    left: layout.linkLeft,
                    top: layout.moreY,
                    transform: 'translateY(-50%)',
                  }}
                  onClick={(event) => unfold(true, event.detail === 0)}
                >
                  {layout.hidden.length} more tools
                  {layout.hidden.some((tool) => tool.failed > 0) && (
                    <span className="text-muted text-xs font-normal">
                      {separator}
                      <span className="text-error">
                        {layout.hidden.reduce((sum, tool) => sum + tool.failed, 0)} failed
                      </span>
                    </span>
                  )}
                </button>
              )}
              {view.expanded && layout.toolCount > cap + 1 && (
                <button
                  type="button"
                  className={cn('text-link absolute rounded text-sm font-medium', focusRing)}
                  style={{
                    left: layout.linkLeft,
                    top: layout.moreY + (width && width < columns ? 36 : 42),
                    transform: 'translateY(-50%)',
                    transition: transition(moving),
                  }}
                  onClick={(event) => unfold(false, event.detail === 0)}
                >
                  Show fewer
                </button>
              )}
            </div>
          )}
        </div>
      </div>
    </Panel>
  );
}
