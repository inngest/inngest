import { useBooleanFlag } from '@inngest/components/SharedContext/useBooleanFlag';

import { useAppsSyncingError } from '@/hooks/useAppsSyncingError';
import NavSection from './NavSection';
import {
  agentsNavItem,
  ai,
  insightsNavItem,
  sessionsNavItem,
  threadsNavItem,
  workflow,
} from './navItems';

export default function Navigation({ collapsed }: { collapsed: boolean }) {
  const hasSyncingError = useAppsSyncingError();
  const { booleanFlag } = useBooleanFlag();
  const { value: duckdbInsightsEnabled } = booleanFlag(
    'duckdb-insights',
    false,
  );
  const { value: clickhouseInsightsEnabled } = booleanFlag(
    'clickhouse-insights',
    false,
  );
  const { value: clickhouseSessionsEnabled } = booleanFlag(
    'clickhouse-sessions',
    false,
  );
  const sessionsEnabled = duckdbInsightsEnabled || clickhouseSessionsEnabled;
  const insightsEnabled = duckdbInsightsEnabled || clickhouseInsightsEnabled;

  const extraItems = [
    ...(sessionsEnabled ? [sessionsNavItem] : []),
    ...(insightsEnabled ? [insightsNavItem] : []),
  ];
  const workflowGroup =
    extraItems.length > 0
      ? {
          ...workflow,
          items: [...workflow.items, ...extraItems],
        }
      : workflow;

  return (
    <div
      className={`text-basis flex h-full flex-col pl-3 pr-3 pt-1 ${
        collapsed ? 'gap-6' : 'gap-4'
      }`}
    >
      <NavSection
        group={workflowGroup}
        collapsed={collapsed}
        errors={{ '/apps': hasSyncingError }}
        first
      />
      <NavSection
        group={
          insightsEnabled
            ? {
                ...ai,
                items: [agentsNavItem, threadsNavItem, ...ai.items],
              }
            : ai
        }
        collapsed={collapsed}
      />
    </div>
  );
}
