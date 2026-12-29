import { usePermissions } from '@/queries/usePermissions';
import { PermissionButton } from '@inngest/components/Button/PermissionButton';
import { OptionalTooltip } from '@inngest/components/Tooltip/OptionalTooltip';
import { TooltipProvider } from '@inngest/components/Tooltip';
import { cn } from '@inngest/components/utils/classNames';
import { RiSaveLine } from '@remixicon/react';

import { KeyboardShortcutTooltip } from '../KeyboardShortcutTooltip';
import type { Tab } from '../types';
import { useSaveTab } from './SaveTabContext';
import { useDocumentShortcuts } from './actions/handleShortcuts';

type InsightsSQLEditorSaveQueryButtonProps = {
  tab: Tab;
};

export function InsightsSQLEditorSaveQueryButton({
  tab,
}: InsightsSQLEditorSaveQueryButtonProps) {
  const can = usePermissions();
  const canManage = can('insights:write:manage');
  const { canSave, isSaving, saveTab } = useSaveTab(tab);

  useDocumentShortcuts(
    canManage
      ? [
          {
            combo: { alt: true, code: 'KeyS', metaOrCtrl: true },
            handler: saveTab,
          },
        ]
      : [],
  );

  return (
    <TooltipProvider>
      <OptionalTooltip
        side="top"
        tooltip={
          canManage && (
            <KeyboardShortcutTooltip
              combo={{ alt: true, key: 'S', metaOrCtrl: true }}
            />
          )
        }
      >
        <PermissionButton
          allowed={canManage}
          appearance="outlined"
          className="font-medium"
          disabled={!canSave}
          icon={
            <RiSaveLine
              className={cn(
                !canManage || !canSave ? 'text-disabled' : 'text-muted',
              )}
              size={16}
            />
          }
          iconSide="left"
          kind="secondary"
          label="Save"
          loading={isSaving}
          onClick={() => {
            saveTab();
          }}
          size="medium"
        />
      </OptionalTooltip>
    </TooltipProvider>
  );
}
