import { useEffect, useState, type JSX } from 'react';
import { RiArrowRightSLine } from '@remixicon/react';

import { looksLikeAIOutput } from '../AI/utils';
import { Alert } from '../Alert';
import { PermissionButton } from '../Button/PermissionButton';
import {
  CodeElement,
  ElementWrapper,
  IDElement,
  LinkElement,
  TextElement,
  TimeElement,
} from '../DetailsCard/Element';
import { Pill } from '../Pill/Pill';
import { RerunModal } from '../Rerun/RerunModal';
import { ScoresAttrs } from '../RunDetails/ScoresAttrs';
import { hasMetadataKind } from '../RunDetailsShared/metadataKind';
import { useShared } from '../SharedContext/SharedContext';
import { useGetTraceResult } from '../SharedContext/useGetTraceResult';
import { usePathCreator } from '../SharedContext/usePathCreator';
import { getStatusBackgroundClass, getStatusTextClass } from '../Status/statusClasses';
import { Time } from '../Time';
import { KindInngestAI, type SpanMetadataKind } from '../generated';
import { usePrettyErrorBody, usePrettyJson, usePrettyShortError } from '../hooks/usePrettyJson';
import { toMaybeDate } from '../utils/date';
import { AIMetadataNudge } from './AIMetadata';
import { ErrorInfo } from './ErrorInfo';
import { IO } from './IO';
import { MetadataAttrs } from './MetadataAttrs';
import { Tabs } from './Tabs';
import { UserlandAttrs } from './UserlandAttrs';
import {
  firstStepID,
  formatDuration,
  maybeBooleanToString,
  type StepInfoType,
} from './runDetailsUtils';
import {
  isExperimentMetadata,
  isScoreMetadata,
  isSpanGroup,
  isStepInfoInvoke,
  isStepInfoSignal,
  isStepInfoSleep,
  isStepInfoWait,
  isWarningMetadata,
  type SpanMetadataScope,
  type StepInfoInvoke,
  type StepInfoSignal,
  type StepInfoSleep,
  type StepInfoWait,
} from './types';
import { getStepWarnings } from './warnings';

const STEP_OP_LABELS: Record<string, string> = {
  RUN: 'step.run',
  INVOKE: 'step.invoke',
  SLEEP: 'step.sleep',
  WAIT_FOR_EVENT: 'step.waitForEvent',
  AI_GATEWAY: 'step.ai',
  WAIT_FOR_SIGNAL: 'step.waitForSignal',
  SUBSCRIBE: 'step.subscribe',
  INBOX_READ: 'inbox read',
};

type StepKindInfoProps = {
  stepInfo: StepInfoType['trace']['stepInfo'];
};

const InvokeInfo = ({ stepInfo }: { stepInfo: StepInfoInvoke }) => {
  const { pathCreator } = usePathCreator();
  const timeout = toMaybeDate(stepInfo.timeout);
  return (
    <>
      <ElementWrapper label="Function">
        <LinkElement href={pathCreator.function({ functionSlug: stepInfo.functionID })}>
          {stepInfo.functionID}
        </LinkElement>
      </ElementWrapper>
      <ElementWrapper label="Triggering Event ID">
        <LinkElement href={pathCreator.eventPopout({ eventID: stepInfo.triggeringEventID })}>
          {stepInfo.triggeringEventID}
        </LinkElement>
      </ElementWrapper>
      <ElementWrapper label="Triggered Run ID">
        {stepInfo.runID ? (
          <LinkElement href={pathCreator.runPopout({ runID: stepInfo.runID })}>
            {stepInfo.runID}
          </LinkElement>
        ) : (
          '-'
        )}
      </ElementWrapper>
      <ElementWrapper label="Timeout">
        {timeout ? <TimeElement date={timeout} /> : <TextElement>-</TextElement>}
      </ElementWrapper>
      <ElementWrapper label="Timed out">
        <TextElement>{maybeBooleanToString(stepInfo.timedOut)}</TextElement>
      </ElementWrapper>
      {stepInfo.returnEventID && (
        <ElementWrapper label="Return Event ID">
          <LinkElement href={pathCreator.eventPopout({ eventID: stepInfo.returnEventID })}>
            {stepInfo.returnEventID}
          </LinkElement>
        </ElementWrapper>
      )}
    </>
  );
};

const SleepInfo = ({ stepInfo }: { stepInfo: StepInfoSleep }) => {
  const sleepUntil = toMaybeDate(stepInfo.sleepUntil);
  return (
    <ElementWrapper label="Sleep until">
      {sleepUntil ? <Time value={sleepUntil} /> : <TextElement>-</TextElement>}
    </ElementWrapper>
  );
};

const WaitInfo = ({ stepInfo }: { stepInfo: StepInfoWait }) => {
  const { pathCreator } = usePathCreator();
  const timeout = toMaybeDate(stepInfo.timeout);
  return (
    <>
      <ElementWrapper label="Event name">
        <TextElement>{stepInfo.eventName}</TextElement>
      </ElementWrapper>
      <ElementWrapper label="Timeout">
        {timeout ? <TimeElement date={timeout} /> : <TextElement>-</TextElement>}
      </ElementWrapper>
      <ElementWrapper label="Timed out">
        <TextElement>{maybeBooleanToString(stepInfo.timedOut)}</TextElement>
      </ElementWrapper>
      {stepInfo.foundEventID && (
        <ElementWrapper label="Matched Event ID">
          <LinkElement href={pathCreator.eventPopout({ eventID: stepInfo.foundEventID })}>
            {stepInfo.foundEventID}
          </LinkElement>
        </ElementWrapper>
      )}
      <ElementWrapper className="w-full" label="Match expression">
        {stepInfo.expression ? (
          <CodeElement value={stepInfo.expression} />
        ) : (
          <TextElement>-</TextElement>
        )}
      </ElementWrapper>
    </>
  );
};

const SignalInfo = ({ stepInfo }: { stepInfo: StepInfoSignal }) => {
  const timeout = toMaybeDate(stepInfo.timeout);
  return (
    <>
      <ElementWrapper label="Signal name">
        <TextElement>{stepInfo.signal}</TextElement>
      </ElementWrapper>
      <ElementWrapper label="Timeout">
        {timeout ? <TimeElement date={timeout} /> : <TextElement>-</TextElement>}
      </ElementWrapper>
      <ElementWrapper label="Timed out">
        <TextElement>{maybeBooleanToString(stepInfo.timedOut)}</TextElement>
      </ElementWrapper>
    </>
  );
};

const getStepKindInfo = (props: StepKindInfoProps): JSX.Element | null =>
  isStepInfoInvoke(props.stepInfo) ? (
    <InvokeInfo stepInfo={props.stepInfo} />
  ) : isStepInfoSleep(props.stepInfo) ? (
    <SleepInfo stepInfo={props.stepInfo} />
  ) : isStepInfoWait(props.stepInfo) ? (
    <WaitInfo stepInfo={props.stepInfo} />
  ) : isStepInfoSignal(props.stepInfo) ? (
    <SignalInfo stepInfo={props.stepInfo} />
  ) : null;

export const StepInfo = ({
  selectedStep,
  pollInterval: initialPollInterval,
  debug = false,
  isDurableEndpoint,
}: {
  selectedStep: StepInfoType;
  pollInterval?: number;
  debug?: boolean;
  isDurableEndpoint?: boolean;
}) => {
  const [expanded, setExpanded] = useState(true);
  const { cloud, can } = useShared();
  const [rerunModalOpen, setRerunModalOpen] = useState(false);
  const { runID, trace } = selectedStep;
  const [pollInterval, setPollInterval] = useState(initialPollInterval);
  const { loading, data: result } = useGetTraceResult({
    traceID: trace.outputID,
    refetchInterval: pollInterval ? pollInterval : undefined,
    preview: true,
  });

  const metadataIsEnabled = true;

  useEffect(() => {
    result && setPollInterval(undefined);
  }, [result]);

  const delayText = formatDuration(
    (toMaybeDate(trace.startedAt) ?? new Date()).getTime() - new Date(trace.queuedAt).getTime()
  );

  const startedAt = toMaybeDate(trace.startedAt);
  const endedAt = toMaybeDate(trace.endedAt);
  const duration = startedAt ? (endedAt ?? new Date()).getTime() - startedAt.getTime() : 0;

  const durationText = duration > 0 ? formatDuration(duration) : '-';

  const stepKindInfo = getStepKindInfo({
    stepInfo: trace.stepInfo,
  });

  const prettyInput = usePrettyJson(result?.input ?? '') || (result?.input ?? '');
  const prettyOutput = usePrettyJson(result?.data ?? '') || (result?.data ?? '');
  const prettyErrorBody = usePrettyErrorBody(result?.error);
  const prettyShortError = usePrettyShortError(result?.error);
  const spanGroup = isSpanGroup(trace);
  const rerunStepID = spanGroup ? firstStepID(trace) : trace.stepID;
  const canRerun = !cloud || !!can?.('runs:write:rerun');
  const showRerunFromStep = !isDurableEndpoint && !debug && runID && rerunStepID;
  const editableInput =
    trace.stepOp === 'RUN' || trace.stepOp === 'AI_GATEWAY' || Boolean(result?.input);

  const showAINudge =
    Boolean(result?.data && looksLikeAIOutput(result.data)) &&
    !trace.metadata?.some((md) => hasMetadataKind(md, KindInngestAI));

  const responseHeaderMetadata = trace.metadata?.filter((md) =>
    hasMetadataKind(md, 'inngest.response_headers')
  );

  // TODO: remove metadata handling once all response header
  // data in history uses the response field. (After 2026-06-03)
  const responseHeaderData = responseHeaderMetadata?.length
    ? responseHeaderMetadata
    : trace.response
    ? [
        {
          kind: 'inngest.response_headers' as SpanMetadataKind,
          values: {
            ...Object.fromEntries(
              Object.entries(trace.response?.headers ?? {}).map(([k, v]) => [
                k,
                Array.isArray(v) ? v.join(', ') : v,
              ])
            ),
            'Status Code': trace.response.statusCode.toString(),
          },
          updatedAt: trace.endedAt ?? trace.startedAt ?? trace.queuedAt,
          scope: 'step_attempt' as SpanMetadataScope,
        },
      ]
    : [];

  const nonHeaderMetadata = metadataIsEnabled
    ? trace.metadata?.filter(
        (md) =>
          !hasMetadataKind(md, 'inngest.response_headers') &&
          !isWarningMetadata(md) &&
          !isScoreMetadata(md) &&
          !isExperimentMetadata(md)
      ) ?? []
    : [];

  const warnings = getStepWarnings(trace.metadata);

  const scoreMetadataList = trace.metadata?.filter(isScoreMetadata) ?? [];

  const experimentMetadataList = metadataIsEnabled
    ? trace.metadata?.filter(isExperimentMetadata) ?? []
    : [];

  const experimentMetadata = experimentMetadataList[0];
  const hasHeadersTab = responseHeaderData.length > 0;
  const hasExperimentTab = experimentMetadataList.length > 0;
  const hasScoresTab = scoreMetadataList.length > 0;
  const hasMetadataTab = nonHeaderMetadata.length > 0;

  const hasNoData =
    !prettyInput &&
    !prettyOutput &&
    !result?.error &&
    !hasHeadersTab &&
    !hasExperimentTab &&
    !hasScoresTab &&
    !hasMetadataTab;

  let emptyStateMessage = 'No output available';
  if (loading) {
    emptyStateMessage = 'Loading...';
  } else if (trace.outputID) {
    emptyStateMessage = 'No trace data available';
  }

  return (
    <div className="flex h-full flex-col justify-start gap-2">
      <div className="flex min-h-11 w-full flex-row items-center justify-between border-none px-4">
        <div
          className="text-basis flex cursor-pointer items-center justify-start gap-2"
          onClick={() => setExpanded(!expanded)}
        >
          <RiArrowRightSLine
            className={`shrink-0 transition-transform duration-[250ms] ${
              expanded ? 'rotate-90' : ''
            }`}
          />

          <span className="text-basis text-sm font-normal">{trace.name}</span>
          {trace.attempts !== null && trace.attempts > 0 && (
            <span data-testid="retry-attempt-badge">
              <Pill
                className={`${getStatusBackgroundClass(trace.status)} ${getStatusTextClass(
                  trace.status
                )}`}
              >
                {trace.attempts} {trace.attempts === 1 ? 'retry' : 'retries'}
              </Pill>
            </span>
          )}
        </div>
        {showRerunFromStep && (
          <>
            <PermissionButton
              allowed={canRerun}
              kind="primary"
              appearance="outlined"
              size="medium"
              label={spanGroup ? 'Rerun from start of span' : 'Rerun from step'}
              onClick={() => setRerunModalOpen(true)}
            />
            <RerunModal
              open={canRerun && rerunModalOpen}
              setOpen={setRerunModalOpen}
              runID={runID}
              stepID={rerunStepID!}
              input={prettyInput || result?.input || ''}
              editableInput={editableInput}
            />
          </>
        )}
      </div>

      {expanded && (
        <div className="flex flex-row flex-wrap items-center justify-start gap-x-10 gap-y-4 px-4">
          {!trace.isUserland && (
            <ElementWrapper label="Queued at">
              <TimeElement date={new Date(trace.queuedAt)} />
            </ElementWrapper>
          )}

          <ElementWrapper label="Started at">
            {trace.startedAt ? (
              <TimeElement date={new Date(trace.startedAt)} />
            ) : (
              <TextElement>-</TextElement>
            )}
          </ElementWrapper>

          <ElementWrapper label="Ended at">
            {trace.endedAt ? (
              <TimeElement date={new Date(trace.endedAt)} />
            ) : (
              <TextElement>-</TextElement>
            )}
          </ElementWrapper>

          {!trace.isUserland && (
            <ElementWrapper label="Delay">
              <TextElement>{delayText}</TextElement>
            </ElementWrapper>
          )}

          <ElementWrapper label="Duration">
            <TextElement>{durationText}</TextElement>
          </ElementWrapper>

          {trace.stepOp && (
            <ElementWrapper label="Step Type">
              <CodeElement value={STEP_OP_LABELS[trace.stepOp] ?? trace.stepOp} />
            </ElementWrapper>
          )}

          {trace.origin && (
            <ElementWrapper label="Added by">
              <TextElement>{trace.origin}</TextElement>
            </ElementWrapper>
          )}

          {stepKindInfo}

          {experimentMetadata && (
            <>
              <ElementWrapper label="Experiment name">
                <TextElement>
                  {experimentMetadata.values.experiment_name ?? experimentMetadata.values.name}
                </TextElement>
              </ElementWrapper>
              <ElementWrapper label="Variant">
                <TextElement>{experimentMetadata.values.variant}</TextElement>
              </ElementWrapper>
            </>
          )}

          {debug && trace.debugRunID && (
            <ElementWrapper label="Debug Run ID">
              <IDElement>{trace.debugRunID}</IDElement>
            </ElementWrapper>
          )}
        </div>
      )}

      {expanded && warnings.length > 0 && (
        <div className="px-4" data-testid="step-warnings">
          <Alert severity="warning">
            <p className="text-sm font-medium">
              {warnings.length === 1 ? 'Warning' : `${warnings.length} warnings`}
            </p>
            <ul className="mt-1 max-h-40 list-none space-y-1 overflow-y-auto text-sm">
              {warnings.map(({ key, message }) => (
                <li key={key} title={key} className="break-words">
                  {message}
                </li>
              ))}
            </ul>
          </Alert>
        </div>
      )}

      {expanded && showAINudge && <AIMetadataNudge />}

      {trace.isUserland && trace.userlandSpan ? (
        <div className="flex-1">
          <Tabs
            defaultActive={'attributes'}
            tabs={[
              {
                label: 'Attributes',
                id: 'attributes',
                node: <UserlandAttrs userlandSpan={trace.userlandSpan} />,
              },
              ...(hasHeadersTab
                ? [
                    {
                      label: 'Headers',
                      id: 'headers',
                      node: <MetadataAttrs metadata={responseHeaderData} />,
                    },
                  ]
                : []),
              ...(hasExperimentTab
                ? [
                    {
                      label: 'Experiment',
                      id: 'experiment',
                      node: <MetadataAttrs metadata={experimentMetadataList} />,
                    },
                  ]
                : []),
              ...(hasScoresTab
                ? [
                    {
                      label: 'Scores',
                      id: 'scores',
                      node: <ScoresAttrs metadata={scoreMetadataList} />,
                    },
                  ]
                : []),
              ...(hasMetadataTab
                ? [
                    {
                      label: 'Metadata',
                      id: 'metadata',
                      node: <MetadataAttrs metadata={nonHeaderMetadata} />,
                    },
                  ]
                : []),
            ]}
          />
        </div>
      ) : (
        <>
          {result?.error && <ErrorInfo error={prettyShortError} />}
          <div className="flex-1">
            {hasNoData ? (
              <div className="flex h-full items-center justify-center px-4 py-8">
                <p className="text-muted text-center text-sm">{emptyStateMessage}</p>
              </div>
            ) : (
              <Tabs
                defaultActive={result?.error ? 'error' : prettyOutput ? 'output' : ''}
                tabs={[
                  ...(prettyInput
                    ? [
                        {
                          label: 'Input',
                          id: 'input',
                          node: <IO title="Step Input" raw={prettyInput} loading={loading} />,
                        },
                      ]
                    : []),
                  ...(prettyOutput
                    ? [
                        {
                          label: 'Output',
                          id: 'output',
                          node: <IO title="Step Output" raw={prettyOutput} loading={loading} />,
                        },
                      ]
                    : []),
                  ...(result?.error
                    ? [
                        {
                          label: 'Error details',
                          id: 'error',
                          node: (
                            <IO
                              title={prettyShortError}
                              raw={prettyErrorBody ?? ''}
                              error={true}
                              loading={loading}
                            />
                          ),
                        },
                      ]
                    : []),
                  ...(hasHeadersTab
                    ? [
                        {
                          label: 'Headers',
                          id: 'headers',
                          node: <MetadataAttrs metadata={responseHeaderData} />,
                        },
                      ]
                    : []),
                  ...(hasExperimentTab
                    ? [
                        {
                          label: 'Experiment',
                          id: 'experiment',
                          node: <MetadataAttrs metadata={experimentMetadataList} />,
                        },
                      ]
                    : []),
                  ...(hasScoresTab
                    ? [
                        {
                          label: 'Scores',
                          id: 'scores',
                          node: <ScoresAttrs metadata={scoreMetadataList} />,
                        },
                      ]
                    : []),
                  ...(hasMetadataTab
                    ? [
                        {
                          label: 'Metadata',
                          id: 'metadata',
                          node: <MetadataAttrs metadata={nonHeaderMetadata} />,
                        },
                      ]
                    : []),
                ]}
              />
            )}
          </div>
        </>
      )}
    </div>
  );
};
