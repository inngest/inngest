import { toast } from 'sonner';
import type { CombinedError, Operation } from 'urql';

export const permissionDenied = 'inngest:permission-denied';

export function notifyForbidden() {
  if (typeof window !== 'undefined')
    window.dispatchEvent(new Event(permissionDenied));
}

export function showForbiddenAction() {
  notifyForbidden();
  toast.error("Your role doesn't allow this action.", {
    id: 'permission-denied',
  });
}

export function handleForbiddenGraphQL(
  error: CombinedError,
  operation: Operation,
) {
  const denied = error.graphQLErrors.filter(
    (e) => e.message === 'forbidden' || e.extensions.code === 'FORBIDDEN',
  );
  if (error.response?.status !== 403 && !denied.length) return false;

  if (operation.kind === 'mutation') {
    showForbiddenAction();
  } else {
    const definition = operation.query.definitions.find(
      (node) => node.kind === 'OperationDefinition',
    );
    if (definition?.name?.value !== 'DashboardPermissions') notifyForbidden();
    console.warn('Dashboard read forbidden', {
      operation: definition?.name?.value ?? operation.kind,
      fields: denied.flatMap((e) => (e.path ? [e.path.join('.')] : [])),
    });
  }
  return true;
}
