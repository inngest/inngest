import type { ComponentType } from 'react';

export type FeatureEmptyStateValueProp = {
  icon: ComponentType<{ className?: string }>;
  iconClassName?: string;
  title: string;
  description: string;
};

export function ValuePropItem({
  icon: Icon,
  iconClassName,
  title,
  description,
}: FeatureEmptyStateValueProp) {
  return (
    <div className="flex items-start gap-3">
      <div className="border-subtle bg-canvasSubtle text-basis flex h-10 w-10 shrink-0 items-center justify-center rounded-md border">
        <Icon className={`h-5 w-5 ${iconClassName ?? ''}`} />
      </div>
      <div className="flex flex-col gap-0.5">
        <p className="text-basis text-sm font-medium">{title}</p>
        <p className="text-muted text-sm leading-relaxed">{description}</p>
      </div>
    </div>
  );
}
