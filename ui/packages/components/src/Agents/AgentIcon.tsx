import { cn } from '@inngest/components/utils/classNames';

// The icons of the agents design, drawn on a 24px grid.
const paths = {
  agent: (
    <>
      <path d="M9 11.1a3.6 3.6 0 1 0 0-7.2 3.6 3.6 0 0 0 0 7.2Z" />
      <path d="M2.5 20v-1.2a4.8 4.8 0 0 1 4.8-4.8h3.4a4.8 4.8 0 0 1 4.8 4.8V20" />
      <path d="M15.6 4.2a3.6 3.6 0 0 1 0 6.6" />
      <path d="M18.4 14.4a4.8 4.8 0 0 1 3.1 4.4V20" />
    </>
  ),
  tool: (
    <>
      <circle cx="12" cy="12" r="8.2" strokeWidth="2.4" strokeDasharray="3.2 3.24" />
      <circle cx="12" cy="12" r="6.3" />
      <circle cx="12" cy="12" r="2.4" />
    </>
  ),
  user: (
    <>
      <circle cx="12" cy="8" r="3.8" />
      <path d="M4.5 20v-.8a5.2 5.2 0 0 1 5.2-5.2h4.6a5.2 5.2 0 0 1 5.2 5.2v.8" />
    </>
  ),
  info: (
    <>
      <circle cx="12" cy="12" r="9" />
      <path d="M12 11v6M12 7.5v.2" />
    </>
  ),
  right: (
    <>
      <path d="M9 5l7 7-7 7" />
    </>
  ),
  left: (
    <>
      <path d="M15 5l-7 7 7 7" />
    </>
  ),
  down: (
    <>
      <path d="M5 9l7 7 7-7" />
    </>
  ),
  search: (
    <>
      <circle cx="11" cy="11" r="7" />
      <path d="M20 20l-3.5-3.5" />
    </>
  ),
  branch: (
    <>
      <circle cx="6" cy="12" r="2.2" />
      <circle cx="18" cy="6" r="2.2" />
      <circle cx="18" cy="18" r="2.2" />
      <path d="M8.2 12h3.3a3 3 0 0 0 3-3V8.2M11.5 12a3 3 0 0 1 3 3v.8" />
    </>
  ),
  code: (
    <>
      <path d="M9 8l-4 4 4 4M15 8l4 4-4 4M13 5l-2 14" />
    </>
  ),
  wrap: (
    <>
      <path d="M4 7h16M4 12h12a3 3 0 0 1 0 6h-3M4 17h5M15 15.5 12.5 18l2.5 2.5" />
    </>
  ),
  fold: (
    <>
      <path d="M5 7h14M5 12h10M5 17h6" />
    </>
  ),
};

export type AgentIconName = keyof typeof paths;

export function AgentIcon({ name, className }: { name: AgentIconName; className?: string }) {
  return (
    <svg
      viewBox="0 0 24 24"
      aria-hidden="true"
      className={cn('h-4 w-4 shrink-0 fill-none stroke-current', className)}
      strokeWidth={1.6}
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      {paths[name]}
    </svg>
  );
}
