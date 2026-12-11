import { CopyButton } from '@inngest/components/CopyButton';
import { useCopyToClipboard } from '@inngest/components/hooks/useCopyToClipboard';
import { cn } from '@inngest/components/utils/classNames';

type CodeLineProps = {
  code: string;
  className?: string;
  variant?: 'default' | 'outlined';
  onCopyClick?: () => void;
};

export function CodeLine({ code, className, variant = 'default', onCopyClick }: CodeLineProps) {
  const { handleCopyClick, isCopying } = useCopyToClipboard();

  const outlined = variant === 'outlined';

  function copy(value: string) {
    void handleCopyClick(value);
    onCopyClick?.();
  }

  return (
    <div
      className={cn(
        'flex items-center justify-between rounded-md text-sm',
        outlined ? 'bg-canvasSubtle border-subtle min-h-14 gap-4 border px-4' : 'bg-codeEditor',
        className
      )}
    >
      <code
        className={cn(
          'flex-1 cursor-pointer py-2',
          outlined
            ? 'text-basis min-w-0 break-words font-mono font-normal leading-6'
            : 'text-codeDelimiterBracketJson px-4'
        )}
        onClick={() => copy(code)}
      >
        {code}
      </code>
      <CopyButton
        code={code}
        iconOnly={!outlined}
        showIcon={outlined}
        size={outlined ? 'small' : undefined}
        appearance={outlined ? 'outlined' : undefined}
        isCopying={isCopying}
        handleCopyClick={copy}
      />
    </div>
  );
}
