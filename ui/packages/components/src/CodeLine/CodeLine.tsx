import { CopyButton } from '@inngest/components/CopyButton';
import { useCopyToClipboard } from '@inngest/components/hooks/useCopyToClipboard';
import { cn } from '@inngest/components/utils/classNames';

type CodeLineProps = {
  code: string;
  className?: string;
  onCopyClick?: () => void;
};

export function CodeLine({ code, className, onCopyClick }: CodeLineProps) {
  const { handleCopyClick, isCopying } = useCopyToClipboard();

  function copy(value: string) {
    void handleCopyClick(value);
    onCopyClick?.();
  }

  return (
    <div
      className={cn(
        className,
        'bg-codeEditor flex items-center justify-between rounded-md text-sm'
      )}
    >
      <code
        className="text-codeDelimiterBracketJson flex-1 cursor-pointer px-4 py-2"
        onClick={() => copy(code)}
      >
        {code}
      </code>
      <CopyButton code={code} iconOnly={true} isCopying={isCopying} handleCopyClick={copy} />
    </div>
  );
}
