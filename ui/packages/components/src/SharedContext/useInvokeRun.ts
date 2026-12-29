import { permissionDeniedMessage } from '../Button/PermissionButton';
import { useShared } from './SharedContext';

export interface InvokeRunPayload {
  envID?: string;
  functionSlug: string;
  data: Record<string, unknown>;
  user: Record<string, unknown> | null;
  meta?: { sessions: Record<string, string> } | null;
  debugSessionID?: string;
  debugRunID?: string;
}
export type InvokeRunResult = {
  error?: unknown;
  loading?: boolean;
  data?: unknown;
};

export const useInvokeRun = () => {
  const { can, cloud, invokeRun } = useShared();
  const canInvoke = !cloud || !!can?.('functions:write:invoke');

  const invoke = async (payload: InvokeRunPayload) => {
    if (!canInvoke) throw new Error(permissionDeniedMessage);
    const { data, error } = await invokeRun(payload);
    if (error instanceof Error) throw error;
    if (error || !data) throw new Error('Failed to invoke function.');
  };

  return { invoke, canInvoke };
};
