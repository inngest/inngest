import { CodeLine } from '@inngest/components/CodeLine';
import { Link } from '@inngest/components/Link';

export function ComputeSetupInstructions({
  track,
  guideHref = 'https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute/quick-start?ref=cloud-apps-empty-state#1-create-an-app',
}: {
  track: (action: string) => void;
  guideHref?: string;
}) {
  return (
    <>
      <div>
        <h3 className="text-base leading-6">Deploy your app</h3>
        <p className="text-subtle mb-3 mt-0.5 text-sm leading-[21px]">
          Start Docker, open your app folder, and run this command. The first
          time, it opens your browser so you can log in.{' '}
          <Link
            className="inline-block"
            href={guideHref}
            onClick={() => track('setup_guide_clicked')}
          >
            Set up your Dockerfile and inngest.toml
          </Link>
        </p>
        <CodeLine
          variant="outlined"
          code="npx inngest-cli@latest deploy"
          onCopyClick={() => track('deploy_copy_clicked')}
        />
      </div>
    </>
  );
}
