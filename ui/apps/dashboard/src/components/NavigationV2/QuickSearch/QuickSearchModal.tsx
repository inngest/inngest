import { useState } from 'react';
import { Modal } from '@inngest/components/Modal';
import { Pill } from '@inngest/components/Pill';
import { Skeleton } from '@inngest/components/Skeleton/Skeleton';
import { cn } from '@inngest/components/utils/classNames';
import { RiSearchLine } from '@remixicon/react';
import { Command } from 'cmdk';

import { useEnvironments } from '@/queries';
import { EnvironmentType } from '@/utils/environments';
import { pathCreator } from '@/utils/urls';
import { ResultItem } from './ResultItem';
import Shortcuts from './Shortcuts';
import { useQuickSearch } from './data';
import { useDebounce } from './hooks';

type Props = {
  envSlug: string;
  envName: string;
  isOpen: boolean;
  onClose: () => unknown;
};

export function QuickSearchModal({ envSlug, envName, isOpen, onClose }: Props) {
  const [term, setTerm] = useState('');
  const debouncedTerm = useDebounce(term, 200);
  const res = useQuickSearch({ envSlug, term: debouncedTerm });
  const searching =
    !res.unavailable && (term !== debouncedTerm || res.isFetching);
  const [{ data: envs = [] }] = useEnvironments();
  const productionEnvs = envs.filter(
    (env) => env.type === EnvironmentType.Production,
  );
  const productionEnvSlug =
    productionEnvs.length === 1 ? productionEnvs[0]?.slug : undefined;
  const routeEnvSlug = coerceEnvSlug(envSlug, productionEnvSlug);

  return (
    <Modal
      alignTop
      isOpen={isOpen}
      onClose={onClose}
      className="mt-cmdk-margin w-full max-w-2xl"
    >
      <Command
        label="Search by functions, events, apps and IDs"
        shouldFilter={true}
      >
        <div className="border-subtle bg-modalBase border-b px-4 py-3">
          <Pill appearance="solidBright" className="mb-3">
            {envName}
          </Pill>
          <Command.Input
            placeholder="Search by functions, events, apps and IDs"
            value={term}
            onValueChange={setTerm}
            className={cn(
              'placeholder-disabled bg-modalBase w-full min-w-0 border-0 p-0 outline-none focus:ring-0',
            )}
          />
        </div>
        <Command.List className="text-subtle bg-modalBase h-[min(330px,calc(var(--cmdk-list-height)+24px))] overflow-auto px-4 py-3">
          {searching && (
            <Command.Loading className="text-light text-xs">
              <div className="flex items-center gap-2 px-2">
                <RiSearchLine className="text-light h-4 w-4" />
                Searching for results matching &quot;{term}&quot;...
              </div>
              <Skeleton className="mt-1 h-10 w-full" />
            </Command.Loading>
          )}

          {!searching && res.data && !res.error && (
            <>
              {res.data.run && (
                <Command.Group
                  heading="Runs"
                  className="text-muted mb-4 text-xs [&_[cmdk-group-heading]]:mb-1"
                >
                  <ResultItem
                    isDifferentEnv={
                      routeEnvSlug !==
                      coerceEnvSlug(res.data.run.envSlug, productionEnvSlug)
                    }
                    key={res.data.run.id}
                    kind="run"
                    onClick={onClose}
                    path={pathCreator.runPopout({
                      envSlug: coerceEnvSlug(
                        res.data.run.envSlug,
                        productionEnvSlug,
                      ),
                      runID: res.data.run.id,
                    })}
                    text={res.data.run.id}
                    value={`run-${res.data.run.id}`}
                  />
                </Command.Group>
              )}
              <Command.Group
                heading="Apps"
                className="text-muted mb-4 text-xs [&_[cmdk-group-heading]]:mb-1"
              >
                {res.data.apps.map((app, i) => {
                  return (
                    <ResultItem
                      key={app.name}
                      kind="app"
                      onClick={onClose}
                      path={pathCreator.app({
                        envSlug: routeEnvSlug,
                        externalAppID: app.name,
                      })}
                      text={app.name}
                      value={`app-${i}-${app.name}`}
                    />
                  );
                })}
              </Command.Group>
              <Command.Group
                heading="Functions"
                className="text-muted mb-4 text-xs [&_[cmdk-group-heading]]:mb-1"
              >
                {res.data.functions.map((fn, i) => {
                  return (
                    <ResultItem
                      key={fn.name}
                      kind="function"
                      onClick={onClose}
                      path={pathCreator.function({
                        envSlug: routeEnvSlug,
                        functionSlug: fn.slug,
                      })}
                      text={fn.name}
                      value={`function-${i}-${fn.name}`}
                    />
                  );
                })}
              </Command.Group>
              {res.data.event && (
                <Command.Group
                  heading="Events"
                  className="text-muted mb-4 text-xs [&_[cmdk-group-heading]]:mb-1"
                >
                  <ResultItem
                    isDifferentEnv={
                      routeEnvSlug !==
                      coerceEnvSlug(res.data.event.envSlug, productionEnvSlug)
                    }
                    key={res.data.event.id}
                    kind="event"
                    onClick={onClose}
                    path={pathCreator.eventPopout({
                      envSlug: coerceEnvSlug(
                        res.data.event.envSlug,
                        productionEnvSlug,
                      ),
                      eventID: res.data.event.id,
                    })}
                    text={res.data.event.name}
                    value={`event-${res.data.event.id}`}
                  />
                </Command.Group>
              )}
              <Command.Group
                heading="Event Types"
                className="text-muted mb-4 text-xs [&_[cmdk-group-heading]]:mb-1"
              >
                {res.data.eventTypes.map((eventType, i) => {
                  return (
                    <ResultItem
                      key={eventType.name}
                      kind="eventType"
                      onClick={onClose}
                      path={pathCreator.eventType({
                        envSlug: routeEnvSlug,
                        eventName: eventType.name,
                      })}
                      text={eventType.name}
                      value={`eventType-${i}-${eventType.name}`}
                    />
                  );
                })}
              </Command.Group>
            </>
          )}
          {!searching && <Shortcuts onClose={onClose} envSlug={routeEnvSlug} />}

          <Command.Empty
            className={cn(
              'text-muted flex h-10 items-center gap-2 px-2 text-sm',
              !res.error && 'hidden',
            )}
          >
            <RiSearchLine className="text-light h-4 w-4" />
            Error searching
          </Command.Empty>

          <Command.Empty
            className={cn(
              'text-muted flex h-10 items-center gap-2 px-2 text-sm',
              (searching || res.isPending || res.error) && 'hidden',
            )}
          >
            <RiSearchLine className="text-light h-4 w-4" />
            {!res.unavailable ? (
              <>
                No results found for{' '}
                <span className="text-basis">&quot;{debouncedTerm}&quot;</span>
              </>
            ) : (
              'Search is unavailable. Try a shortcut instead.'
            )}
          </Command.Empty>
        </Command.List>
      </Command>
    </Modal>
  );
}

function coerceEnvSlug(envSlug: string, productionEnvSlug?: string): string {
  if (envSlug === 'production' || envSlug === productionEnvSlug) {
    return 'production';
  }

  return envSlug;
}
