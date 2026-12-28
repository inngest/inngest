import type { PermissionGroup } from '@/components/OAuth/PermissionPicker';

const descriptions: Record<string, { read: string; write?: string }> = {
  apps: {
    read: 'View apps and sync history.',
    write: 'Sync, check, archive or delete apps.',
  },
  events: {
    read: 'View events and their payloads.',
    write: 'Send events and archive event types.',
  },
  experiments: {
    read: 'View experiments.',
    write: 'Configure experiments.',
  },
  functions: {
    read: 'View functions, configuration, replay and cancellation history.',
    write:
      'Invoke, pause, resume, archive or restore functions. Replay runs, bulk cancel runs and delete cancellations.',
  },
  insights: {
    read: 'Run queries and view saved queries. Requires Events and Runs read access.',
    write: 'Manage saved queries.',
  },
  metrics: { read: 'View metrics and dashboards.' },
  runs: {
    read: 'View runs, payloads and traces.',
    write: 'Rerun or cancel individual runs, add scores and update metadata.',
  },
  workers: { read: 'View connected workers.' },
};

export function describeRoleGroup(group: PermissionGroup) {
  const copy = descriptions[group.resource];
  if (!copy) return null;
  return (
    <span className="flex flex-col gap-1">
      <span>
        <strong className="font-medium">Read</strong> · {copy.read}
      </span>
      {copy.write && group.write.length > 0 && (
        <span>
          <strong className="font-medium">Write</strong> · {copy.write}
        </span>
      )}
    </span>
  );
}

const additions: Record<string, string> = {
  'functions:read:get': 'view function details',
  'functions:read:list': 'list functions',
  'functions:write:invoke': 'invoke functions',
  'functions:write:pause': 'pause functions',
  'functions:write:resume': 'resume functions',
  'functions:write:archive': 'archive functions',
  'functions:write:unarchive': 'restore functions',
  'replays:read:get': 'view replay history and estimates',
  'cancellations:read:list': 'view cancellation history and estimates',
  'cancellations:write:delete': 'delete cancellations',
  'runs:write:replay': 'replay runs',
  'runs:write:bulk_cancel': 'bulk cancel runs',
  'runs:read:get_trace': 'view run traces',
};

export function describeAdditions(ids: string[]) {
  return new Intl.ListFormat('en').format(
    ids.map((id) => additions[id] ?? id.replaceAll(/[:_]/g, ' ')),
  );
}
