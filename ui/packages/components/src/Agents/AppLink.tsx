import { Link as RouterLink, type LinkComponentProps } from '@tanstack/react-router';

// An in-app link for an href that may carry a query string.
export function AppLink({
  href,
  className,
  children,
  onClick,
}: {
  href: string;
  className?: string;
  children: React.ReactNode;
  onClick?: () => void;
}) {
  const [to, query] = href.split('?');
  const props = {
    to,
    search: query ? Object.fromEntries(new URLSearchParams(query)) : undefined,
  } as unknown as LinkComponentProps;
  return (
    <RouterLink {...props} className={className} onClick={onClick}>
      {children}
    </RouterLink>
  );
}
