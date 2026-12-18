import type {
  RerunPayload,
  RerunResult,
} from '@inngest/components/SharedContext/useRerun';
import { useMutation } from 'urql';

import { useEnvironment } from '@/components/Environments/environment-context';
import { graphql } from '@/gql';
import { RerunDocument } from '@/gql/graphql';
import { pathCreator } from '@/utils/urls';

const mutation = graphql(`
  mutation RerunFunctionRun($environmentID: ID!, $functionID: ID!, $functionRunID: ULID!) {
    retryWorkflowRun(
      input: { workspaceID: $environmentID, workflowID: $functionID }
      workflowRunID: $functionRunID
    ) {
      id
    }
  }
`);

export const useRerun = () => {
  const env = useEnvironment();
  const [, mutate] = useMutation(mutation);
  const [, rerunByID] = useMutation(RerunDocument);

  async function rerun({ fnID, runID }: RerunPayload): Promise<RerunResult> {
    try {
      if (!runID) throw new Error('A run ID is required');

      const { data, error } = fnID
        ? await mutate({
            environmentID: env.id,
            functionID: fnID,
            functionRunID: runID,
          })
        : await rerunByID({ envID: env.id, runID, fromStep: null });
      const newRunID =
        data && ('rerun' in data ? data.rerun : data.retryWorkflowRun?.id);
      return {
        error,
        data: { newRunID },
        redirect: newRunID
          ? pathCreator.runPopout({ envSlug: env.slug, runID: newRunID })
          : undefined,
      };
    } catch (error) {
      console.error('error rerunning function', error);
      return {
        error:
          error instanceof Error
            ? error
            : new Error('Error re-running function'),
        data: undefined,
      };
    }
  }

  return rerun;
};
