import { forwardRef } from 'react';

import { OptionalTooltip } from '../Tooltip/OptionalTooltip';
import { cn } from '../utils/classNames';
import { Button, type ButtonProps } from './Button';

export const permissionDeniedMessage = "Your role doesn't allow this action.";

export const PermissionButton = forwardRef<HTMLButtonElement, ButtonProps & { allowed: boolean }>(
  function PermissionButton({ allowed, ...props }, ref) {
    if (allowed) return <Button ref={ref} {...props} />;

    return (
      <OptionalTooltip tooltip={permissionDeniedMessage} side="top">
        <span tabIndex={0} className="inline-flex cursor-not-allowed">
          <Button
            ref={ref}
            {...props}
            disabled
            to={undefined}
            href={undefined}
            tooltip={undefined}
            className={cn(props.className, 'pointer-events-none')}
          />
        </span>
      </OptionalTooltip>
    );
  }
);
