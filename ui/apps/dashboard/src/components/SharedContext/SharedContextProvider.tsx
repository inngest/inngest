import { usePermissions } from '@/queries/usePermissions';
import {
  SharedProvider,
  type SharedHandlers,
} from '@inngest/components/SharedContext/SharedContext';

import { useBooleanFlag } from '@/components/FeatureFlags/hooks';
import { useCancelRun } from '@/queries/useCancelRun';
import { useGetRun } from '@/queries/useGetRun';
import { useGetRunLinkage } from '@/queries/useGetRunLinkage';
import { useGetTraceResult } from '@/queries/useGetTraceResult';
import { useInvokeRun } from '@/queries/useInvokeRun';
import { useRerun } from '@/queries/useRerun';
import { useRerunFromStep } from '@/queries/useRerunFromStep';
import { usePathCreator } from '@/utils/usePathCreator';
import { useSystemStatus } from '../Support/SystemStatus';

export const SharedContextProvider = ({
  children,
}: {
  children: React.ReactNode;
}) => {
  const can = usePermissions();
  const rerunFromStep = useRerunFromStep();
  const invokeRun = useInvokeRun();
  const rerun = useRerun();
  const cancelRun = useCancelRun();
  const pathCreator = usePathCreator();
  const getRun = useGetRun();
  const getRunLinkage = useGetRunLinkage();
  const getTraceResult = useGetTraceResult();
  const status = useSystemStatus();

  const handlers: Partial<SharedHandlers> = {
    invokeRun,
    rerunFromStep,
    rerun,
    cancelRun,
    cloud: true,
    can,
    booleanFlag: useBooleanFlag,
    pathCreator,
    getRun,
    getRunLinkage,
    getTraceResult,
    inngestStatus: status,
  };

  return <SharedProvider handlers={handlers}>{children}</SharedProvider>;
};
