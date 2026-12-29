import { usePermissions } from '@/queries/usePermissions';
import { permissionDeniedMessage } from '@inngest/components/Button/PermissionButton';
import type { ExperimentScoringMetric } from '@inngest/components/Experiments';
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from '@inngest/components/Popover';
import { RiSettings3Line } from '@remixicon/react';

import { MetricConfigForm } from '@/components/Experiments/ScoringFormulaSidebar';

import type { MetricStats } from './metricStats';

export function MetricSubLabel({
  variantName,
  avg,
  stats,
  metric,
}: {
  variantName: string;
  avg: number;
  stats: MetricStats | null;
  metric: ExperimentScoringMetric;
}) {
  if (!stats) return null;

  if (variantName === stats.bestVariant) {
    return (
      <span className="text-success text-[10px]">
        {metric.labelBest || 'Best'}
      </span>
    );
  }

  if (variantName === stats.worstVariant) {
    return (
      <span className="text-error text-[10px]">
        {metric.labelWorst || 'Worst'}
      </span>
    );
  }

  // Middle variant: delta vs best. Sign is flipped for inverted metrics so
  // "higher % vs best" always reads as "worse".
  if (stats.bestAvg === 0) return null;

  const rawDelta = ((avg - stats.bestAvg) / stats.bestAvg) * 100;
  const delta = rawDelta * (metric.invert ? -1 : 1);
  const sign = delta >= 0 ? '+' : '';
  return (
    <span className="text-muted text-[10px] tabular-nums">
      {sign}
      {delta.toFixed(1)}% vs best
    </span>
  );
}

export function MetricColumnHeader({
  metric,
  onUpdateMetric,
  range,
}: {
  metric: ExperimentScoringMetric;
  onUpdateMetric: (
    key: string,
    patch: Partial<ExperimentScoringMetric>,
  ) => void;
  range?: { min: number; max: number };
}) {
  const can = usePermissions();
  const canConfigure = can('experiments:write:configure');
  const onUpdate = (patch: Partial<ExperimentScoringMetric>) =>
    onUpdateMetric(metric.key, patch);

  return (
    <div className="flex w-full items-center gap-1">
      <span className="text-muted min-w-0 flex-1 truncate text-xs font-medium">
        {metric.displayName}
      </span>
      <Popover>
        <PopoverTrigger asChild>
          <button
            type="button"
            disabled={!canConfigure}
            title={canConfigure ? undefined : permissionDeniedMessage}
            aria-label="Edit metric settings"
            className="text-muted hover:text-basis ml-auto flex shrink-0 items-center disabled:text-disabled disabled:cursor-not-allowed"
          >
            <RiSettings3Line className="h-3.5 w-3.5" />
          </button>
        </PopoverTrigger>
        <PopoverContent align="start" className="w-[340px] p-4">
          <MetricConfigForm
            disabled={!canConfigure}
            metric={metric}
            range={range}
            onUpdate={onUpdate}
          />
        </PopoverContent>
      </Popover>
    </div>
  );
}
