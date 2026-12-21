import CommandBlock from '@inngest/components/CodeBlock/CommandBlock';

const docs =
  'https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute';

const prompt = `Deploy this project's Inngest functions to Inngest Compute. Use the official docs below as the source of truth. Check the target account and environment with me before deploying.

Read these first
- ${docs}/quick-start.md
- ${docs}/reference.md (see "Deploy from an agent or CI")
- ${docs}/troubleshooting.md

1. Find the Inngest client and its app ID. Determine whether the app uses serve() over HTTP or connect(). For serve(), identify the port and path. Compute runs Inngest functions only and provides no public URL. If this app also serves web traffic, flag that before making changes.
2. Check for an existing inngest.toml in the project root. Use "npx inngest-cli@latest deploy example-config" as a template. Preserve existing settings, match the app name to the client’s app ID and configure serve with the correct port and path, or configure connect.
3. Check that Docker is running. If the project has no Dockerfile, add one that builds and starts the app. Limit changes to inngest.toml and the Dockerfile unless another change is necessary. Inngest sets the signing key.
4. If the CLI has access to multiple environments, set INNGEST_ENV to the agreed environment. Run "npx inngest-cli@latest deploy" and wait for it to finish. If it exits with a nonzero status, read the error on standard output and check the troubleshooting guide before retrying.

Pause for my help when needed
- Login: If the CLI prints a link and code, show me both and wait for approval. For a first login without a browser, run "npx inngest-cli@latest login --no-browser".
- Verification or access: If verification is required or early access is unavailable, show me the message and any link, then wait.
- Secrets: Tell me which variable names are needed and wait for me to configure them. Never put secrets in the Dockerfile or image.

For serve(), confirm the CLI says "is synced and ready to run functions". For connect(), report when workers are starting and distinguish that from a completed rollout. Give me the app name, the link printed by the CLI if available, and one way to trigger a function to test it.`;

export function ComputeAgentPrompt({ onCopy }: { onCopy: () => void }) {
  return (
    <section aria-labelledby="compute-agent-title" className="mb-6">
      <h3 id="compute-agent-title" className="mb-3 text-base leading-6">
        Start with an agent
      </h3>
      <CommandBlock.Wrapper>
        <CommandBlock.Header className="flex items-center justify-between gap-3 px-4 py-2.5">
          <p className="text-subtle text-sm">
            Copy this prompt into your coding agent to deploy your app.
          </p>
          <CommandBlock.CopyButton content={prompt} onCopy={onCopy} />
        </CommandBlock.Header>
        <pre
          tabIndex={0}
          aria-label="Deployment prompt"
          className="bg-canvasSubtle text-subtle max-h-[156px] overflow-y-auto whitespace-pre-wrap break-words px-4 py-3 font-mono text-sm leading-6"
        >
          {prompt}
        </pre>
      </CommandBlock.Wrapper>
    </section>
  );
}
