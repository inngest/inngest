import { useCallback, useEffect, useId, useRef, useState } from 'react';
import { Button } from '@inngest/components/Button';
import { Link } from '@inngest/components/Link';
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from '@inngest/components/Popover';
import { RiCheckLine, RiCloudLine, RiFileCopy2Line } from '@remixicon/react';
import { useTracking } from '@/hooks/useTracking';

type Action =
  | 'viewed'
  | 'opened'
  | 'login_copied'
  | 'deploy_copied'
  | 'signup_clicked'
  | 'setup_guide_clicked'
  | 'hosting_options_clicked';

function Command({
  command,
  onCopied,
}: {
  command: 'login' | 'deploy';
  onCopied: () => void;
}) {
  const code = `npx inngest-cli@latest ${
    command === 'login' ? 'login --force' : command
  }`;
  const [state, setState] = useState<'idle' | 'copied' | 'failed'>('idle');
  useEffect(() => {
    if (state !== 'copied') return;
    const timer = setTimeout(() => setState('idle'), 2000);
    return () => clearTimeout(timer);
  }, [state]);

  async function copy() {
    try {
      await navigator.clipboard.writeText(code);
    } catch {
      setState('failed');
      return;
    }
    setState('copied');
    onCopied();
  }

  return (
    <>
      <div className="bg-codeEditor border-subtle text-basis flex items-center justify-between gap-2 rounded-md border py-[5px] pl-2.5 pr-[5px]">
        <code className="min-w-0 select-all break-words">{code}</code>
        <Button
          kind="secondary"
          appearance="outlined"
          size="small"
          aria-label={`Copy ${command} command`}
          iconSide="left"
          icon={state === 'copied' ? <RiCheckLine /> : <RiFileCopy2Line />}
          label={state === 'copied' ? 'Copied!' : 'Copy'}
          onClick={copy}
        />
      </div>
      {state === 'failed' && (
        <p role="alert">Select the command and copy it manually.</p>
      )}
    </>
  );
}

export function DeployToCloudPopover() {
  const titleID = useId();
  const descriptionID = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const { trackEvent } = useTracking();
  const track = useCallback(
    (action: Action) => {
      void trackEvent('cli/dev_ui.deploy_to_cloud.action', {
        surface: 'dev_server',
        action,
      });
    },
    [trackEvent],
  );

  useEffect(() => {
    const button = trigger.current;
    if (!button) return;
    const observer = new IntersectionObserver((entries, currentObserver) => {
      if (entries.some((entry) => entry.isIntersecting)) {
        track('viewed');
        currentObserver.disconnect();
      }
    });
    observer.observe(button);
    return () => observer.disconnect();
  }, [track]);

  return (
    <Popover
      onOpenChange={(open) => {
        if (open) track('opened');
      }}
    >
      <PopoverTrigger asChild>
        <Button
          ref={trigger}
          kind="secondary"
          appearance="outlined"
          icon={<RiCloudLine />}
          iconSide="left"
          label="Move to cloud"
        />
      </PopoverTrigger>
      <PopoverContent
        align="end"
        sideOffset={8}
        collisionPadding={12}
        className="border-subtle text-muted w-[400px] max-w-[calc(100vw-24px)] space-y-3 rounded-lg py-4 text-xs leading-[18px] shadow-lg"
        aria-labelledby={titleID}
        aria-describedby={descriptionID}
      >
        <div className="border-subtle space-y-[5px] border-b px-4 pb-3">
          <h2 id={titleID} className="text-basis text-lg font-medium leading-6">
            Move to cloud
          </h2>
          <p id={descriptionID} className="text-[13px]">
            Compute is available to select accounts.
          </p>
        </div>
        <div className="space-y-6 px-4">
          <div className="space-y-3">
            <div className="space-y-[5px]">
              <h3 className="text-basis text-[13px] font-medium">1. Log in</h3>
              <p>
                Choose only Production in your browser.{' '}
                <span className="inline-block">
                  New to Inngest Cloud?{' '}
                  <Link
                    className="inline text-xs"
                    href="https://app.inngest.com/sign-up?utm_source=dev_server&utm_medium=product&utm_campaign=move_to_cloud"
                    onClick={() => track('signup_clicked')}
                  >
                    Sign up
                  </Link>
                </span>
              </p>
            </div>
            <Command command="login" onCopied={() => track('login_copied')} />
          </div>
          <div className="space-y-3">
            <div className="space-y-[5px]">
              <h3 className="text-basis text-[13px] font-medium">
                2. Deploy to Inngest Compute
              </h3>
              <p>
                Start Docker and open your app folder.{' '}
                <Link
                  className="inline text-xs"
                  href="https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute/quick-start?ref=dev-server-move-to-cloud"
                  onClick={() => track('setup_guide_clicked')}
                >
                  View setup guide
                </Link>
              </p>
            </div>
            <Command command="deploy" onCopied={() => track('deploy_copied')} />
          </div>
        </div>
        <div className="border-subtle border-t px-4 pt-3">
          <Link
            className="inline text-xs"
            href="https://www.inngest.com/docs/durable-execution/deploying-functions/platforms?ref=dev-server-move-to-cloud"
            onClick={() => track('hosting_options_clicked')}
          >
            Other hosting options
          </Link>
        </div>
      </PopoverContent>
    </Popover>
  );
}
