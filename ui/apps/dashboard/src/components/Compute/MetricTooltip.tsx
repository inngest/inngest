export function MetricTooltip({
  time,
  metrics,
}: {
  time: string;
  metrics: { name: string; value: string; color?: string }[];
}) {
  return (
    <div className="bg-canvasBase border-subtle text-basis min-w-40 rounded-lg border px-3 py-2.5 text-xs shadow-lg">
      <div className="text-muted mb-2">{time}</div>
      {metrics.map(({ name, value, color }) => (
        <div key={name} className="mt-1 flex items-center gap-2">
          <span
            className="h-2 w-2 rounded-full"
            style={{ backgroundColor: color }}
          />
          <span>
            {name === 'stdout' || name === 'stderr'
              ? name
              : name.charAt(0).toUpperCase() + name.slice(1)}
          </span>
          <span className="ml-auto pl-4 font-medium tabular-nums">{value}</span>
        </div>
      ))}
    </div>
  );
}
