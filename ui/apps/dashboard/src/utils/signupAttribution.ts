const FIRST_TOUCH_COOKIE = 'inngest_first_touch';

const SIX_MONTHS_SECONDS = 6 * 30 * 24 * 60 * 60;

const UTM_KEYS = [
  'utm_source',
  'utm_medium',
  'utm_campaign',
  'utm_content',
  'utm_term',
] as const;

const fields = {
  first_utm_source: 'utmSource',
  first_utm_medium: 'utmMedium',
  first_utm_campaign: 'utmCampaign',
  first_utm_content: 'utmContent',
  first_utm_term: 'utmTerm',
  first_landing_url: 'firstLandingUrl',
} as const;

// GA4 web stream shared by www.inngest.com and app.inngest.com.
const GA4_SESSION_COOKIE = '_ga_4YPM75W7D9';

const CLICK_ID_PATTERN = /^[A-Za-z0-9_-]{1,512}$/;

const readCookie = (name: string): string | undefined => {
  if (typeof document === 'undefined') return undefined;

  const prefix = `${name}=`;
  return document.cookie
    .split(';')
    .map((value) => value.trim())
    .find((value) => value.startsWith(prefix))
    ?.slice(prefix.length);
};

// Capture campaign links that land on the dashboard without visiting the website.
export const ensureFirstTouch = (): void => {
  if (typeof document === 'undefined' || typeof window === 'undefined') return;

  try {
    if (readCookie(FIRST_TOUCH_COOKIE)) return;

    const params = new URLSearchParams(window.location.search);
    const payload: Record<string, string> = {};
    for (const key of UTM_KEYS) {
      const value = params.get(key);
      if (value) payload[`first_${key}`] = value;
    }
    if (Object.keys(payload).length === 0) return;

    payload.first_landing_url = window.location.href;
    if (document.referrer) payload.first_referrer = document.referrer;
    payload.first_seen_at = new Date().toISOString();

    const attributes = [
      `${FIRST_TOUCH_COOKIE}=${encodeURIComponent(JSON.stringify(payload))}`,
      'path=/',
      `max-age=${SIX_MONTHS_SECONDS}`,
      'SameSite=Lax',
    ];
    const { hostname, protocol } = window.location;
    if (hostname === 'inngest.com' || hostname.endsWith('.inngest.com')) {
      attributes.push('domain=inngest.com');
    }
    if (protocol === 'https:') attributes.push('Secure');

    document.cookie = attributes.join('; ');
  } catch {
    // best effort
  }
};

const readUrlParam = (name: string): string | undefined => {
  if (typeof window === 'undefined') return undefined;

  try {
    return new URLSearchParams(window.location.search).get(name) ?? undefined;
  } catch {
    return undefined;
  }
};

export const getSignupAttribution = (): Record<string, string> => {
  if (typeof document === 'undefined') return {};

  try {
    const cookie = readCookie(FIRST_TOUCH_COOKIE);
    if (!cookie) return {};

    const firstTouch: unknown = JSON.parse(decodeURIComponent(cookie));
    if (
      !firstTouch ||
      typeof firstTouch !== 'object' ||
      Array.isArray(firstTouch)
    ) {
      return {};
    }

    return Object.fromEntries(
      Object.entries(fields).flatMap(([cookieKey, metadataKey]) => {
        const value = (firstTouch as Record<string, unknown>)[cookieKey];
        return typeof value === 'string' && value ? [[metadataKey, value]] : [];
      }),
    );
  } catch {
    return {};
  }
};

/** `_ga` is `GA1.<n>.<random>.<timestamp>`; the client ID is the last two parts. */
export const parseGaClientId = (
  value: string | undefined,
): string | undefined => value?.match(/^GA\d+\.\d+\.(\d+\.\d+)$/)?.[1];

// GA4 uses GS1 positional fields or GS2 named fields.
export const parseGaSessionId = (
  value: string | undefined,
): string | undefined => {
  if (!value) return undefined;

  if (value.startsWith('GS2.')) {
    const segments = value.split('.').slice(2).join('.').split('$');
    return segments.map((s) => s.match(/^s(\d+)$/)?.[1]).find(Boolean);
  }
  if (value.startsWith('GS1.')) {
    return value.match(/^GS1\.\d+\.(\d+)\./)?.[1];
  }
  return undefined;
};

// Ignore invalid dates so malformed cookies cannot break the auth forms.
export const parseGclCookie = (
  value: string | undefined,
): { clickId: string; clickedAtMs?: number } | undefined => {
  const match = value?.match(/^GCL\.(\d+)\.(.+)$/);
  if (!match || !CLICK_ID_PATTERN.test(match[2])) return undefined;
  const clickedAtMs = Number(match[1]) * 1000;
  return {
    clickId: match[2],
    clickedAtMs: Number.isNaN(new Date(clickedAtMs).getTime())
      ? undefined
      : clickedAtMs,
  };
};

// When the click IDs on the URL were first seen.  The signup form re-reads
// attribution for a while after it mounts, so reuse the first time rather
// than moving the click time forward on every read.
let urlClickSeen: { key: string; atMs: number } | undefined;

const urlClickTime = (clickIds: Record<string, string>): number => {
  const key = JSON.stringify(clickIds);
  if (urlClickSeen?.key !== key) urlClickSeen = { key, atMs: Date.now() };
  return urlClickSeen.atMs;
};

export const getGoogleAttribution = (): Record<string, string> => {
  const attribution: Record<string, string> = {};

  const gaClientId = parseGaClientId(readCookie('_ga'));
  if (gaClientId) attribution.gaClientId = gaClientId;

  const gaSessionId = parseGaSessionId(readCookie(GA4_SESSION_COOKIE));
  if (gaSessionId) attribution.gaSessionId = gaSessionId;

  // Prefer the current click over cookies from a previous visit.
  const urlClickIds = Object.fromEntries(
    (['gclid', 'gbraid', 'wbraid'] as const).flatMap((key) => {
      const value = readUrlParam(key);
      return value && CLICK_ID_PATTERN.test(value) ? [[key, value]] : [];
    }),
  );

  let clickedAtMs: number | undefined;
  if (Object.keys(urlClickIds).length > 0) {
    Object.assign(attribution, urlClickIds);
    clickedAtMs = urlClickTime(urlClickIds);
  } else {
    const gclid = parseGclCookie(readCookie('_gcl_aw'));
    const gbraid = parseGclCookie(readCookie('_gcl_gb'));
    if (gclid) attribution.gclid = gclid.clickId;
    if (gbraid) attribution.gbraid = gbraid.clickId;
    const times = [gclid?.clickedAtMs, gbraid?.clickedAtMs].filter(
      (t): t is number => typeof t === 'number' && t > 0,
    );
    if (times.length > 0) clickedAtMs = Math.max(...times);
  }
  if (clickedAtMs && !Number.isNaN(new Date(clickedAtMs).getTime())) {
    attribution.clickTs = new Date(clickedAtMs).toISOString();
  }

  return attribution;
};

// Ad pixels in GTM keep their click and browser IDs in first-party cookies on
// .inngest.com. They only run, and only set these, with Marketing consent, and
// DataGrail clears them on opt-out, so this reads cookies only (never the URL):
// a value here means the visitor allowed Marketing.
const AD_COOKIE_PATTERN = /^[A-Za-z0-9._-]{1,512}$/;
const MAX_USER_AGENT_LENGTH = 512;

const readAdCookie = (name: string): string | undefined => {
  const raw = readCookie(name);
  if (!raw) return undefined;
  try {
    const value = decodeURIComponent(raw);
    return AD_COOKIE_PATTERN.test(value) ? value : undefined;
  } catch {
    return undefined;
  }
};

// X keeps `_twclid` as JSON: {"twclid":"...","timestamp":"...",...}.
export const parseTwclidCookie = (
  value: string | undefined,
): string | undefined => {
  if (!value) return undefined;
  try {
    const parsed: unknown = JSON.parse(decodeURIComponent(value));
    const twclid =
      parsed && typeof parsed === 'object'
        ? (parsed as Record<string, unknown>).twclid
        : undefined;
    return typeof twclid === 'string' && AD_COOKIE_PATTERN.test(twclid)
      ? twclid
      : undefined;
  } catch {
    return undefined;
  }
};

// TikTok keeps `ttclid` as `<click ID>.<ms timestamp>`.
export const parseTtclidCookie = (
  value: string | undefined,
): string | undefined => value?.match(/^(.+)\.\d{13}$/)?.[1] ?? value;

export const getAdPlatformAttribution = (): Record<string, string> => {
  if (typeof document === 'undefined') return {};

  const attribution: Record<string, string> = {};
  const add = (key: string, value: string | undefined) => {
    if (value && AD_COOKIE_PATTERN.test(value)) attribution[key] = value;
  };

  try {
    add('rdtCid', readAdCookie('_rdt_cid')); // Reddit
    add('rdtUuid', readAdCookie('_rdt_uuid'));
    add('liFatId', readAdCookie('li_fat_id')); // LinkedIn
    add('fbc', readAdCookie('_fbc')); // Meta, already in Meta's fbc format
    add('fbp', readAdCookie('_fbp'));
    add('ttclid', parseTtclidCookie(readAdCookie('ttclid'))); // TikTok
    add('ttp', readAdCookie('_ttp'));
    add('twclid', parseTwclidCookie(readCookie('_twclid'))); // X

    // Meta requires the user agent for website events, and the others match
    // better with it. Only sent alongside an ad ID (so with Marketing consent).
    const userAgent =
      typeof navigator === 'undefined' ? undefined : navigator.userAgent;
    if (
      Object.keys(attribution).length > 0 &&
      userAgent &&
      userAgent.length <= MAX_USER_AGENT_LENGTH &&
      !hasControlCharacter(userAgent)
    ) {
      attribution.userAgent = userAgent;
    }
  } catch {
    // best effort
  }
  return attribution;
};

// Tags on the sign-up link itself (last touch), next to first touch above.
const SIGNUP_LINK_STORAGE_KEY = 'inngest_signup_link';

const signupLinkFields = {
  ref: 'signupRef',
  utm_source: 'signupUtmSource',
  utm_medium: 'signupUtmMedium',
  utm_campaign: 'signupUtmCampaign',
  utm_content: 'signupUtmContent',
  utm_term: 'signupUtmTerm',
} as const;

// Matches the backend's checks; anything else is dropped there anyway.
const SIGNUP_REF_PATTERN = /^[A-Za-z0-9._-]{1,100}$/;
const MAX_SIGNUP_UTM_LENGTH = 200;

const hasControlCharacter = (value: string): boolean =>
  Array.from(value).some((c) => {
    const code = c.charCodeAt(0);
    return code < 0x20 || code === 0x7f;
  });

const isValidSignupLinkValue = (param: string, value: string): boolean =>
  param === 'ref'
    ? SIGNUP_REF_PATTERN.test(value)
    : value.length <= MAX_SIGNUP_UTM_LENGTH && !hasControlCharacter(value);

/**
 * Returns the ref and UTM parameters on the sign-up link, e.g. a tagged link in
 * an agent setup prompt.  Later steps of the flow (email verification, OAuth
 * callbacks) drop them from the URL, so they're kept in sessionStorage for the
 * rest of the tab's session and a later step can't overwrite them with blanks.
 */
export const getSignupLinkAttribution = (): Record<string, string> => {
  if (typeof window === 'undefined') return {};

  try {
    const params = new URLSearchParams(window.location.search);
    const fromUrl = Object.fromEntries(
      Object.entries(signupLinkFields).flatMap(([param, metadataKey]) => {
        const value = params.get(param);
        return value && isValidSignupLinkValue(param, value)
          ? [[metadataKey, value]]
          : [];
      }),
    );

    if (Object.keys(fromUrl).length > 0) {
      try {
        window.sessionStorage.setItem(
          SIGNUP_LINK_STORAGE_KEY,
          JSON.stringify(fromUrl),
        );
      } catch {
        // storage can be unavailable; the URL values still apply
      }
      return fromUrl;
    }

    const stored: unknown = JSON.parse(
      window.sessionStorage.getItem(SIGNUP_LINK_STORAGE_KEY) ?? 'null',
    );
    if (!stored || typeof stored !== 'object' || Array.isArray(stored)) {
      return {};
    }
    const allowed = new Set<string>(Object.values(signupLinkFields));
    return Object.fromEntries(
      Object.entries(stored as Record<string, unknown>).flatMap(
        ([key, value]) =>
          allowed.has(key) && typeof value === 'string' && value
            ? [[key, value]]
            : [],
      ),
    );
  } catch {
    return {};
  }
};

/**
 * Forgets the saved sign-up link values. Called once the user reaches the
 * dashboard: Clerk has stored them on the new user by then, and keeping them
 * would credit a later sign-up in the same tab to this link.
 */
export const clearSignupLinkAttribution = (): void => {
  if (typeof window === 'undefined') return;

  try {
    window.sessionStorage.removeItem(SIGNUP_LINK_STORAGE_KEY);
  } catch {
    // storage may be blocked by the browser
  }
};

export const getSignupMetadata = (): Record<string, string> => {
  if (typeof document === 'undefined') return {};

  ensureFirstTouch();

  const anonymousID = readCookie('ajs_anonymous_id');

  return {
    ...(anonymousID && { anonymousID }),
    ...getSignupAttribution(),
    ...getGoogleAttribution(),
    ...getAdPlatformAttribution(),
    ...getSignupLinkAttribution(),
  };
};
