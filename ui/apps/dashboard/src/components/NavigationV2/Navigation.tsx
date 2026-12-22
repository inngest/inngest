import type { Environment as EnvType } from '@/utils/environments';
import { useBooleanFlag } from '@/components/FeatureFlags/hooks';
import { useComputeOverviewAccess } from '@/components/Compute/useComputeOverviewAccess';
import KeysNavItem from './KeysNavItem';
import NavSection from './NavSection';
import {
  agentsItem,
  aiOverviewItem,
  deploy,
  experimentsItem,
  manage,
  monitor,
  sandboxesItem,
  scoresItem,
  threadsItem,
  workflow,
  type NavGroupConfig,
  type NavItemConfig,
} from './navItems';
import type { FileRouteTypes } from '@tanstack/react-router';

export type NavProps = {
  collapsed: boolean;
  envs?: EnvType[];
  activeEnv?: EnvType;
};

export const getNavRoute = (activeEnv: EnvType, link: string) =>
  `/env/${activeEnv.slug}/${link}` as FileRouteTypes['to'];

export default function Navigation({ collapsed, activeEnv }: NavProps) {
  const { compute, branch } = useComputeOverviewAccess(activeEnv);
  const isAIOverviewEnabled = useBooleanFlag('ai-overview-dashboard', false);
  const isLegacyScoresPageEnabled = useBooleanFlag(
    'legacy-scores-page-enabled',
    false,
  );

  const aiItems: NavItemConfig[] = [
    ...(isAIOverviewEnabled.value ? [aiOverviewItem] : []),
    agentsItem,
    threadsItem,
    experimentsItem,
    ...(isLegacyScoresPageEnabled.value ? [scoresItem] : []),
    sandboxesItem,
  ];

  const ai: NavGroupConfig = {
    heading: 'AI',
    items: aiItems,
    beta: true,
  };

  if (!activeEnv) {
    return null;
  }

  return (
    <div
      className={`text-basis flex h-full flex-col pl-3 pr-3 pt-1 ${
        collapsed ? 'gap-6' : 'gap-4'
      }`}
    >
      <NavSection
        group={workflow}
        activeEnv={activeEnv}
        collapsed={collapsed}
        first
      />
      {compute && !branch && (
        <NavSection
          group={deploy}
          activeEnv={activeEnv}
          collapsed={collapsed}
        />
      )}
      <NavSection group={monitor} activeEnv={activeEnv} collapsed={collapsed} />
      <NavSection group={ai} activeEnv={activeEnv} collapsed={collapsed} />
      <NavSection
        group={manage}
        activeEnv={activeEnv}
        collapsed={collapsed}
        footer={<KeysNavItem activeEnv={activeEnv} collapsed={collapsed} />}
      />
    </div>
  );
}
