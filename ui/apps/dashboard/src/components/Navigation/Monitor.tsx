import { MenuItem } from '@inngest/components/Menu/MenuItem';
import { FunctionsIcon } from '@inngest/components/icons/sections/Functions';
import { EventLogsIcon } from '@inngest/components/icons/sections/EventLogs';
import { ExperimentsIcon } from '@inngest/components/icons/sections/Experiments';
import { InsightsIcon } from '@inngest/components/icons/sections/Insights';
import { MetricsIcon } from '@inngest/components/icons/sections/Metrics';
import { RunsIcon } from '@inngest/components/icons/sections/Runs';
import { SessionsIcon } from '@inngest/components/icons/sections/Sessions';

import type { Environment as EnvType } from '@/utils/environments';
import { getNavRoute } from './Navigation';

export default function Monitor({
  activeEnv,
  collapsed,
}: {
  activeEnv: EnvType;
  collapsed: boolean;
}) {
  return (
    <div className={`flex w-full flex-col  ${collapsed ? 'mt-2' : 'mt-5'}`}>
      {collapsed ? (
        <hr className="border-subtle mx-auto mb-1 w-6" />
      ) : (
        <div className="text-muted leading-4.5 mb-1 text-xs font-medium">
          Monitor
        </div>
      )}
      <MenuItem
        to={getNavRoute(activeEnv, 'metrics')}
        collapsed={collapsed}
        text="Metrics"
        icon={<MetricsIcon className="h-[18px] w-[18px]" />}
      />
      <MenuItem
        to={getNavRoute(activeEnv, 'runs')}
        collapsed={collapsed}
        text="Runs"
        icon={<RunsIcon className="h-[18px] w-[18px]" />}
      />
      <MenuItem
        to={getNavRoute(activeEnv, 'events')}
        collapsed={collapsed}
        text="Events"
        icon={<EventLogsIcon className="h-[18px] w-[18px]" />}
      />
      <MenuItem
        to={getNavRoute(activeEnv, 'insights')}
        beta
        collapsed={collapsed}
        text="Insights"
        icon={<InsightsIcon className="h-[18px] w-[18px]" />}
      />
      <MenuItem
        to={getNavRoute(activeEnv, 'experiments')}
        beta
        collapsed={collapsed}
        text="Experiments"
        icon={<ExperimentsIcon className="h-[18px] w-[18px]" />}
      />
      <MenuItem
        to={getNavRoute(activeEnv, 'agents')}
        beta
        collapsed={collapsed}
        text="Agents"
        icon={<FunctionsIcon className="h-[18px] w-[18px]" />}
      />
      <MenuItem
        to={getNavRoute(activeEnv, 'threads')}
        beta
        collapsed={collapsed}
        text="Threads"
        icon={<SessionsIcon className="h-[18px] w-[18px]" />}
      />
      <MenuItem
        to={getNavRoute(activeEnv, 'sessions')}
        beta
        collapsed={collapsed}
        text="Sessions"
        icon={<SessionsIcon className="h-[18px] w-[18px]" />}
      />
    </div>
  );
}
