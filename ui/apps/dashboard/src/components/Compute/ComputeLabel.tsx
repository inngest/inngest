import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@inngest/components/Tooltip';
import { RiInformationLine } from '@remixicon/react';

const definitions = new Map([
  [
    'Build time',
    'Time from deployment creation to build completion. This excludes the subsequent sync.',
  ],
  [
    'Tag',
    'The image tag provided when deploying. It may differ from the app version.',
  ],
  [
    'Build status',
    'Ready means the image was published. Open the deployment to check its sync result.',
  ],
  [
    'Deployment ID',
    'Identifies this deployment and its build. Copy it when troubleshooting or contacting support.',
  ],
  [
    'Stage',
    'Build packages your code into an image. Sync registers your functions with Inngest.',
  ],
  [
    'Stream',
    'stdout is standard output. stderr can include errors, warnings, and routine messages.',
  ],
  [
    'Instance',
    'The virtual machine that produced this log line. One app can run on multiple instances.',
  ],
]);

export function ComputeLabel({ label }: { label: string }) {
  const definition = definitions.get(label);
  if (!definition) return <>{label}</>;
  return (
    <span className="inline-flex items-center gap-1">
      {label}
      <Tooltip delayDuration={200}>
        <TooltipTrigger asChild>
          <button
            type="button"
            aria-label={`About ${label}`}
            className="text-muted hover:text-basis cursor-help rounded-full"
          >
            <RiInformationLine size={14} aria-hidden="true" />
          </button>
        </TooltipTrigger>
        <TooltipContent
          collisionPadding={12}
          className="max-w-64 whitespace-normal text-xs font-normal leading-5"
        >
          {definition}
        </TooltipContent>
      </Tooltip>
    </span>
  );
}
