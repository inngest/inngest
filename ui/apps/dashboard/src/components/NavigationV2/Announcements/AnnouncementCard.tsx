import { Button } from '@inngest/components/Button';
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@inngest/components/Tooltip/Tooltip';
import { RiSubtractLine } from '@remixicon/react';

import { isSafeCTAURL } from '@/components/ActiveBanners/safeUrl';
import type { Announcement, AnnouncementCTA } from './announcements';

// Every card renders at this fixed inner height so the stack and its flip/
// dismiss transitions never jump between cards with vs. without an image.
// Kept as a literal class string (not interpolated) so Tailwind can see it.
export const CARD_CONTENT_HEIGHT_CLASS = 'h-[194px]';

// Fixed height for the top illustration slot, including on cards without an image.
const CARD_IMAGE_HEIGHT_CLASS = 'h-[110px]';

const CARD_CLASS =
  'group/announcement text-basis bg-canvasSubtle border-muted relative overflow-hidden rounded border leading-tight shadow-md';

function isExternal({ href }: AnnouncementCTA) {
  return /^https?:/i.test(href);
}

export default function AnnouncementCard({
  announcement,
  onDismiss,
  onCtaClick,
  isFront = true,
}: {
  announcement: Announcement;
  onDismiss?: () => void;
  /** Fired when the front card's CTA link is clicked. */
  onCtaClick?: (cta: AnnouncementCTA) => void;
  /** Background (peeking) cards drop their interactive controls — they're occluded. */
  isFront?: boolean;
}) {
  const { title, body, imageUrl, imageUrlDark, cta } = announcement;
  const imageBackground =
    imageUrl || imageUrlDark ? 'bg-canvasBase' : 'bg-canvasMuted';
  const hasInlineLinks = typeof body !== 'string';
  const cardLink = isFront && !hasInlineLinks && cta && isSafeCTAURL(cta.href);

  const content = (
    <div className={`flex ${CARD_CONTENT_HEIGHT_CLASS} flex-col`}>
      <div
        className={`${imageBackground} ${CARD_IMAGE_HEIGHT_CLASS} w-full shrink-0 overflow-hidden`}
      >
        {imageUrl && (
          <img
            src={imageUrl}
            alt=""
            className={`h-full w-full object-cover ${
              imageUrlDark ? 'dark:hidden' : ''
            }`}
            draggable={false}
          />
        )}
        {imageUrlDark && (
          <img
            src={imageUrlDark}
            alt=""
            className="hidden h-full w-full object-cover dark:block"
            draggable={false}
          />
        )}
      </div>

      <div className="px-2">
        <p
          className={
            hasInlineLinks
              ? 'mt-2 line-clamp-2 text-balance text-sm font-medium leading-[18px]'
              : 'mt-3 truncate text-base'
          }
        >
          {title}
        </p>
        <p
          className={`text-muted ${
            hasInlineLinks
              ? 'mt-1 text-xs leading-4'
              : 'mt-0.5 line-clamp-2 text-[13px]'
          }`}
        >
          {hasInlineLinks
            ? body.map((part, index) => {
                if (typeof part === 'string') return part;
                if (!isFront || !isSafeCTAURL(part.href)) return part.label;

                // A stretched inline link makes the card clickable without nesting links.
                const external = isExternal(part);
                return (
                  <a
                    key={index}
                    href={part.href}
                    target={external ? '_blank' : undefined}
                    rel={external ? 'noopener noreferrer' : undefined}
                    className={`text-link whitespace-nowrap underline underline-offset-2 ${
                      part.coversCard
                        ? 'after:absolute after:inset-0 focus-visible:after:outline focus-visible:after:-outline-offset-2'
                        : 'relative z-10'
                    }`}
                    onClick={() => onCtaClick?.(part)}
                  >
                    {part.label}
                  </a>
                );
              })
            : body}
        </p>
      </div>
    </div>
  );

  return (
    <div className={CARD_CLASS}>
      {cardLink ? (
        <a
          href={cta.href}
          target={isExternal(cta) ? '_blank' : undefined}
          rel={isExternal(cta) ? 'noopener noreferrer' : undefined}
          className="block focus-visible:outline focus-visible:-outline-offset-2"
          onClick={() => onCtaClick?.(cta)}
        >
          {content}
        </a>
      ) : (
        content
      )}
      {isFront && onDismiss && (
        <Tooltip>
          <TooltipTrigger asChild>
            <Button
              aria-label="Dismiss announcement"
              icon={<RiSubtractLine />}
              kind="secondary"
              appearance="ghost"
              size="small"
              className="bg-canvasSubtle absolute right-1 top-1 z-10 opacity-0 transition-opacity focus-visible:opacity-100 group-hover/announcement:opacity-100"
              onClick={onDismiss}
            />
          </TooltipTrigger>
          <TooltipContent side="right" className="max-w-40">
            <p>Dismiss</p>
          </TooltipContent>
        </Tooltip>
      )}
    </div>
  );
}
