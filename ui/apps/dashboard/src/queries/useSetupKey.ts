import { useQuery } from 'urql';
import { graphql } from '@/gql';
import { usePermissions } from './usePermissions';

const query = graphql(`
  query SetupSigningKey($id: ID!) {
    workspace(id: $id) {
      id
      webhookSigningKey
    }
  }
`);

export function useSetupKey(id?: string) {
  const can = usePermissions();
  const allowed = can('signing_keys:read:list');
  const [{ data, fetching, error }] = useQuery({
    query,
    variables: { id: id ?? '' },
    pause: !allowed || !id,
    requestPolicy: 'network-only',
  });
  if (!allowed)
    return { message: 'Ask an admin to configure the signing key.' };
  if (error || (!fetching && id && !data?.workspace))
    return { message: 'Could not load the signing key.' };
  if (fetching || !id || data?.workspace?.id !== id)
    return { message: 'Loading signing key…' };
  return { key: data.workspace.webhookSigningKey };
}
