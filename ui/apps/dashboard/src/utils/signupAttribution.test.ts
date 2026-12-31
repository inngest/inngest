import { afterEach, describe, expect, it, vi } from 'vitest';

import {
  clearSignupLinkAttribution,
  ensureFirstTouch,
  getAdPlatformAttribution,
  getGoogleAttribution,
  getSignupAttribution,
  getSignupLinkAttribution,
  getSignupMetadata,
  parseGaClientId,
  parseGaSessionId,
  parseGclCookie,
  parseTtclidCookie,
  parseTwclidCookie,
} from './signupAttribution';

afterEach(() => vi.unstubAllGlobals());

const setCookie = (cookie: string) => vi.stubGlobal('document', { cookie });

/**
 * Stubs a browser at `href`. The document's cookie setter records each write
 * and keeps only the name=value pair in the jar, like a real cookie store.
 */
const stubBrowser = ({
  href,
  cookie = '',
  referrer = '',
  storage = new Map<string, string>(),
}: {
  href: string;
  cookie?: string;
  referrer?: string;
  storage?: Map<string, string>;
}) => {
  const url = new URL(href);
  const written: string[] = [];
  let jar = cookie;
  vi.stubGlobal('document', {
    referrer,
    get cookie() {
      return jar;
    },
    set cookie(value: string) {
      written.push(value);
      const pair = value.split(';')[0] ?? '';
      jar = jar ? `${jar}; ${pair}` : pair;
    },
  });
  vi.stubGlobal('window', {
    location: {
      href: url.href,
      search: url.search,
      hostname: url.hostname,
      protocol: url.protocol,
    },
    sessionStorage: {
      getItem: (key: string) => storage.get(key) ?? null,
      setItem: (key: string, value: string) => storage.set(key, value),
      removeItem: (key: string) => storage.delete(key),
    },
  });
  return written;
};

const decodeFirstTouch = (cookie: string): Record<string, unknown> => {
  const value = cookie.split(';')[0]?.replace('inngest_first_touch=', '') ?? '';
  return JSON.parse(decodeURIComponent(value));
};

describe('getSignupAttribution', () => {
  it('returns no attribution during server rendering', () => {
    expect(getSignupAttribution()).toEqual({});
  });

  it('maps only the requested first-touch fields from an encoded cookie', () => {
    const firstTouch = {
      first_utm_source: 'newsletter',
      first_utm_medium: 'email',
      first_utm_campaign: 'launch & learn',
      first_utm_content: 'hero',
      first_utm_term: 'durable workflows',
      first_landing_url: 'https://www.inngest.com/?utm_source=newsletter&x=a=b',
      first_ref: 'referral',
      first_seen_at: '2026-09-16',
      anonymousID: 'must-not-overwrite',
    };
    setCookie(
      `other=value; inngest_first_touch=${encodeURIComponent(
        JSON.stringify(firstTouch),
      )}; ajs_anonymous_id=anon`,
    );
    expect(getSignupAttribution()).toEqual({
      utmSource: 'newsletter',
      utmMedium: 'email',
      utmCampaign: 'launch & learn',
      utmContent: 'hero',
      utmTerm: 'durable workflows',
      firstLandingUrl: firstTouch.first_landing_url,
    });
  });

  it.each([
    '',
    'other=value',
    'inngest_first_touch=',
    'inngest_first_touch=%E0%A4%A',
    'inngest_first_touch=invalid-json',
    'inngest_first_touch=null',
    'inngest_first_touch=[]',
    'inngest_first_touch=42',
    'inngest_first_touch="text"',
    'inngest_first_touch={}',
  ])('ignores absent or malformed cookies: %s', (cookie) => {
    setCookie(cookie);
    expect(getSignupAttribution()).toEqual({});
  });

  it('omits invalid fields while preserving valid strings and embedded equals signs', () => {
    setCookie(
      `inngest_first_touch=${JSON.stringify({
        first_utm_source: 'test',
        first_utm_medium: '',
        first_utm_campaign: 123,
        first_utm_content: {},
        first_utm_term: null,
        first_landing_url: 'https://www.inngest.com/?x=a=b',
      })}`,
    );
    expect(getSignupAttribution()).toEqual({
      utmSource: 'test',
      firstLandingUrl: 'https://www.inngest.com/?x=a=b',
    });
  });
});

describe('ensureFirstTouch', () => {
  it('does nothing during server rendering', () => {
    expect(() => ensureFirstTouch()).not.toThrow();
  });

  it('writes the first-touch cookie from utm parameters when none exists', () => {
    const href =
      'https://app.inngest.com/sign-up?utm_medium=booth&utm_source=card&utm_campaign=taic26';
    const written = stubBrowser({
      href,
      cookie: 'ajs_anonymous_id=anon',
      referrer: 'https://www.inngest.com/ai-conf-2026',
    });

    ensureFirstTouch();

    expect(written).toHaveLength(1);
    const cookie = written[0] ?? '';
    expect(cookie).toContain('path=/');
    expect(cookie).toContain('SameSite=Lax');
    expect(cookie).toContain('domain=inngest.com');
    expect(cookie).toContain('Secure');
    expect(cookie).toMatch(/max-age=\d+/);
    expect(decodeFirstTouch(cookie)).toEqual({
      first_utm_medium: 'booth',
      first_utm_source: 'card',
      first_utm_campaign: 'taic26',
      first_landing_url: href,
      first_referrer: 'https://www.inngest.com/ai-conf-2026',
      first_seen_at: expect.any(String),
    });
  });

  it('never overwrites an existing first-touch cookie', () => {
    const existing = encodeURIComponent(
      JSON.stringify({ first_utm_campaign: 'earlier' }),
    );
    const written = stubBrowser({
      href: 'https://app.inngest.com/sign-up?utm_campaign=taic26',
      cookie: `inngest_first_touch=${existing}`,
    });

    ensureFirstTouch();

    expect(written).toHaveLength(0);
    expect(getSignupAttribution()).toEqual({ utmCampaign: 'earlier' });
  });

  it('does nothing when the url carries no utm parameters', () => {
    const written = stubBrowser({
      href: 'https://app.inngest.com/sign-up?ref=homepage-hero&redirect_url=%2Fenv',
    });

    ensureFirstTouch();

    expect(written).toHaveLength(0);
  });

  it('omits the shared domain and Secure flag outside inngest.com over https', () => {
    const written = stubBrowser({
      href: 'http://localhost:3000/sign-up?utm_campaign=taic26',
    });

    ensureFirstTouch();

    expect(written).toHaveLength(1);
    expect(written[0]).not.toContain('domain=');
    expect(written[0]).not.toContain('Secure');
  });
});

describe('getSignupMetadata', () => {
  it('returns nothing during server rendering', () => {
    expect(getSignupMetadata()).toEqual({});
  });

  it('captures first touch from the url before reading attribution', () => {
    const href =
      'https://app.inngest.com/sign-up?utm_medium=booth&utm_source=card&utm_campaign=taic26';
    stubBrowser({ href, cookie: 'ajs_anonymous_id=anon' });

    expect(getSignupMetadata()).toEqual({
      anonymousID: 'anon',
      utmMedium: 'booth',
      utmSource: 'card',
      utmCampaign: 'taic26',
      firstLandingUrl: href,
      signupUtmMedium: 'booth',
      signupUtmSource: 'card',
      signupUtmCampaign: 'taic26',
    });
  });

  it('keeps first touch and adds the sign-up link tags', () => {
    const firstTouch = encodeURIComponent(
      JSON.stringify({
        first_utm_source: 'first-visit',
        first_utm_campaign: 'attribution-test',
        first_landing_url:
          'https://www.inngest.com/?utm_source=first-visit&utm_campaign=attribution-test',
      }),
    );
    stubBrowser({
      href: 'https://app.inngest.com/sign-up?ref=agent-prompt-homepage-dx&utm_source=agent-prompt&utm_campaign=attribution-test-2',
      cookie: `inngest_first_touch=${firstTouch}`,
    });

    expect(getSignupMetadata()).toEqual({
      utmSource: 'first-visit',
      utmCampaign: 'attribution-test',
      firstLandingUrl:
        'https://www.inngest.com/?utm_source=first-visit&utm_campaign=attribution-test',
      signupRef: 'agent-prompt-homepage-dx',
      signupUtmSource: 'agent-prompt',
      signupUtmCampaign: 'attribution-test-2',
    });
  });
});

describe('getSignupLinkAttribution', () => {
  it('returns nothing during server rendering', () => {
    expect(getSignupLinkAttribution()).toEqual({});
  });

  it('reads ref and utm parameters from the sign-up link', () => {
    stubBrowser({
      href: 'https://app.inngest.com/sign-up?ref=homepage-hero&utm_source=agent-prompt&utm_medium=test&utm_campaign=c&utm_content=homepage_dx&utm_term=durable%20workflows&other=x',
    });

    expect(getSignupLinkAttribution()).toEqual({
      signupRef: 'homepage-hero',
      signupUtmSource: 'agent-prompt',
      signupUtmMedium: 'test',
      signupUtmCampaign: 'c',
      signupUtmContent: 'homepage_dx',
      signupUtmTerm: 'durable workflows',
    });
  });

  it('keeps the tags after a later step drops them from the url', () => {
    const storage = new Map<string, string>();
    stubBrowser({
      href: 'https://app.inngest.com/sign-up?ref=agent-prompt-homepage-dx',
      storage,
    });
    expect(getSignupLinkAttribution()).toEqual({
      signupRef: 'agent-prompt-homepage-dx',
    });

    stubBrowser({
      href: 'https://app.inngest.com/sign-up/verify-email-address',
      storage,
    });
    expect(getSignupLinkAttribution()).toEqual({
      signupRef: 'agent-prompt-homepage-dx',
    });
  });

  it('replaces stored tags when a new tagged link is opened', () => {
    const storage = new Map<string, string>();
    stubBrowser({ href: 'https://app.inngest.com/sign-up?ref=nav', storage });
    getSignupLinkAttribution();

    stubBrowser({
      href: 'https://app.inngest.com/sign-up?ref=pricing-card-free',
      storage,
    });
    expect(getSignupLinkAttribution()).toEqual({
      signupRef: 'pricing-card-free',
    });
  });

  it('drops malformed values', () => {
    stubBrowser({
      href: `https://app.inngest.com/sign-up?ref=has%20spaces&utm_source=${'a'.repeat(201)}&utm_medium=line%0Abreak&utm_campaign=ok`,
    });

    expect(getSignupLinkAttribution()).toEqual({ signupUtmCampaign: 'ok' });
  });

  it('ignores unexpected stored values', () => {
    const storage = new Map([
      [
        'inngest_signup_link',
        JSON.stringify({
          signupRef: 'nav',
          anonymousID: 'spoofed',
          signupUtmSource: 1,
        }),
      ],
    ]);
    stubBrowser({ href: 'https://app.inngest.com/sign-up', storage });

    expect(getSignupLinkAttribution()).toEqual({ signupRef: 'nav' });
  });

  it('returns nothing when storage is unavailable', () => {
    vi.stubGlobal('window', {
      location: { search: '' },
      get sessionStorage(): Storage {
        throw new Error('blocked');
      },
    });

    expect(getSignupLinkAttribution()).toEqual({});
  });
});

describe('clearSignupLinkAttribution', () => {
  it('does not credit a second sign-up in the same tab to the first link', () => {
    const storage = new Map<string, string>();
    const firstTouch = encodeURIComponent(
      JSON.stringify({ first_utm_campaign: 'launch' }),
    );
    const cookie = `inngest_first_touch=${firstTouch}`;

    // First account: signs up from a promo link, verifies, reaches the dashboard.
    stubBrowser({
      href: 'https://app.inngest.com/sign-up?utm_campaign=promo&ref=nav',
      cookie,
      storage,
    });
    expect(getSignupMetadata()).toMatchObject({
      signupUtmCampaign: 'promo',
      signupRef: 'nav',
    });
    stubBrowser({
      href: 'https://app.inngest.com/sign-up/verify-email-address',
      cookie,
      storage,
    });
    expect(getSignupMetadata()).toMatchObject({ signupUtmCampaign: 'promo' });
    clearSignupLinkAttribution();

    // Second account: signs out and signs up again without a tagged link.
    stubBrowser({ href: 'https://app.inngest.com/sign-up', cookie, storage });
    const second = getSignupMetadata();
    expect(second).not.toHaveProperty('signupUtmCampaign');
    expect(second).not.toHaveProperty('signupRef');
    // First touch is left alone.
    expect(second).toMatchObject({ utmCampaign: 'launch' });
  });

  it('does nothing during server rendering', () => {
    expect(() => clearSignupLinkAttribution()).not.toThrow();
  });

  it('does not throw when storage is unavailable', () => {
    vi.stubGlobal('window', {
      get sessionStorage(): Storage {
        throw new Error('blocked');
      },
    });

    expect(() => clearSignupLinkAttribution()).not.toThrow();
  });
});

describe('parseGaClientId', () => {
  it.each([
    ['GA1.1.1247616174.1788106374', '1247616174.1788106374'],
    ['GA1.2.1247616174.1788106374', '1247616174.1788106374'],
    [undefined, undefined],
    ['', undefined],
    ['GA1.1.abc.123', undefined],
    ['1247616174.1788106374', undefined],
  ])('%s -> %s', (cookie, expected) => {
    expect(parseGaClientId(cookie)).toBe(expected);
  });
});

describe('parseGaSessionId', () => {
  it.each([
    ['GS2.1.s1790347813$o3$g0$t1790347813$j60$l0$h0', '1790347813'],
    ['GS2.1.o3$s1790347813$g0', '1790347813'],
    ['GS1.1.1675243172.3.1.1675243500.0.0.0', '1675243172'],
    [undefined, undefined],
    ['GS2.1.o3$g0', undefined],
    ['GS3.1.s123', undefined],
    ['garbage', undefined],
  ])('%s -> %s', (cookie, expected) => {
    expect(parseGaSessionId(cookie)).toBe(expected);
  });
});

describe('parseGclCookie', () => {
  it('reads the click ID and click time', () => {
    expect(parseGclCookie('GCL.1790347814.Cj0KCQ_abc-123')).toEqual({
      clickId: 'Cj0KCQ_abc-123',
      clickedAtMs: 1790347814000,
    });
  });

  it('keeps the click ID but drops an out-of-range click time', () => {
    expect(parseGclCookie('GCL.99999999999999999999.abc123')).toEqual({
      clickId: 'abc123',
      clickedAtMs: undefined,
    });
  });

  it.each([undefined, '', 'GCL.abc.xyz', 'GCL.1790347814.', 'GCL.1.bad id'])(
    'ignores %s',
    (cookie) => {
      expect(parseGclCookie(cookie)).toBeUndefined();
    },
  );
});

describe('getGoogleAttribution', () => {
  const setLocation = (search: string) =>
    vi.stubGlobal('window', { location: { search } });

  it('returns nothing without cookies or a browser', () => {
    expect(getGoogleAttribution()).toEqual({});
  });

  it('does not throw on a malformed Conversion Linker timestamp', () => {
    setCookie('_gcl_aw=GCL.99999999999999999999.gclid_from_cookie');
    expect(getGoogleAttribution()).toEqual({ gclid: 'gclid_from_cookie' });
  });

  it('reads GA IDs and Conversion Linker click IDs from cookies', () => {
    setCookie(
      [
        '_ga=GA1.1.1247616174.1788106374',
        '_ga_4YPM75W7D9=GS2.1.s1790347813$o3$g0$t1790347813$j60$l0$h0',
        '_ga_OTHER=GS2.1.s999$o1',
        '_gcl_aw=GCL.1790347814.gclid_from_cookie',
        '_gcl_gb=GCL.1790340000.gbraid_from_cookie',
      ].join('; '),
    );
    expect(getGoogleAttribution()).toEqual({
      gaClientId: '1247616174.1788106374',
      gaSessionId: '1790347813',
      gclid: 'gclid_from_cookie',
      gbraid: 'gbraid_from_cookie',
      clickTs: new Date(1790347814000).toISOString(),
    });
  });

  it('prefers click IDs on the current URL over stored ones', () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-09-25T12:00:00Z'));
    setCookie('_gcl_aw=GCL.1790347814.older_click');
    setLocation('?utm_source=google&gclid=newer_click&wbraid=bad%20value');
    expect(getGoogleAttribution()).toEqual({
      gclid: 'newer_click',
      clickTs: '2026-09-25T12:00:00.000Z',
    });
    vi.useRealTimers();
  });

  it('keeps the first click time for the same URL click across reads', () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-09-25T13:00:00Z'));
    setLocation('?gclid=same_click');
    expect(getGoogleAttribution().clickTs).toBe('2026-09-25T13:00:00.000Z');

    vi.setSystemTime(new Date('2026-09-25T13:00:20Z'));
    expect(getGoogleAttribution().clickTs).toBe('2026-09-25T13:00:00.000Z');
    vi.useRealTimers();
  });

  it('is included in the Clerk signup metadata', () => {
    setCookie(
      'ajs_anonymous_id=anon; _ga=GA1.1.1.2; _gcl_aw=GCL.1790347814.abc',
    );
    expect(getSignupMetadata()).toEqual({
      anonymousID: 'anon',
      gaClientId: '1.2',
      gclid: 'abc',
      clickTs: new Date(1790347814000).toISOString(),
    });
  });
});

describe('parseTwclidCookie', () => {
  it('reads the click ID from the X pixel cookie', () => {
    expect(
      parseTwclidCookie(
        encodeURIComponent(
          '{"pixelVersion":"2.4.15","timestamp":"1798599312271","twclid":"tw_click-1","source":1}',
        ),
      ),
    ).toBe('tw_click-1');
  });

  it('drops malformed values', () => {
    expect(parseTwclidCookie(undefined)).toBeUndefined();
    expect(parseTwclidCookie('not json')).toBeUndefined();
    expect(parseTwclidCookie('{"twclid":"bad value"}')).toBeUndefined();
  });
});

describe('parseTtclidCookie', () => {
  it('strips the timestamp TikTok appends', () => {
    expect(parseTtclidCookie('E.C.P.abc123.1798599312511')).toBe(
      'E.C.P.abc123',
    );
  });

  it('keeps values without a timestamp', () => {
    expect(parseTtclidCookie('abc123')).toBe('abc123');
  });
});

describe('getAdPlatformAttribution', () => {
  const userAgent = 'Mozilla/5.0 (Macintosh) Chrome/131.0';

  it('returns nothing without cookies or a browser', () => {
    expect(getAdPlatformAttribution()).toEqual({});
    setCookie('');
    vi.stubGlobal('navigator', { userAgent });
    expect(getAdPlatformAttribution()).toEqual({});
  });

  it('reads each pixel cookie and adds the user agent', () => {
    setCookie(
      [
        '_rdt_cid=rdt-click',
        '_rdt_uuid=1798599312433.a253401f-7f19-4ab6-967e-04cc8e97857c',
        'li_fat_id=li-click',
        '_fbc=fb.1.1798599312413.fb_click',
        '_fbp=fb.1.1798599312417.751637779631121456',
        'ttclid=tt-click.1798599312511',
        '_ttp=01MB2DZ13ZRZQCVZ1CRZACZD6E_.tt.1.1798599312511',
        `_twclid=${encodeURIComponent('{"twclid":"tw-click","source":1}')}`,
      ].join('; '),
    );
    vi.stubGlobal('navigator', { userAgent });
    expect(getAdPlatformAttribution()).toEqual({
      rdtCid: 'rdt-click',
      rdtUuid: '1798599312433.a253401f-7f19-4ab6-967e-04cc8e97857c',
      liFatId: 'li-click',
      fbc: 'fb.1.1798599312413.fb_click',
      fbp: 'fb.1.1798599312417.751637779631121456',
      ttclid: 'tt-click',
      ttp: '01MB2DZ13ZRZQCVZ1CRZACZD6E_.tt.1.1798599312511',
      twclid: 'tw-click',
      userAgent,
    });
  });

  it('ignores click IDs on the URL, which can arrive before consent', () => {
    setCookie('');
    vi.stubGlobal('window', {
      location: { search: '?rdt_cid=x&li_fat_id=y&fbclid=z&ttclid=t&twclid=w' },
    });
    expect(getAdPlatformAttribution()).toEqual({});
  });

  it('drops malformed cookie values', () => {
    setCookie('_rdt_cid=bad%20value; _fbp=fb.1.1.2');
    vi.stubGlobal('navigator', { userAgent: '' });
    expect(getAdPlatformAttribution()).toEqual({ fbp: 'fb.1.1.2' });
  });

  it('is included in the Clerk signup metadata', () => {
    setCookie('ajs_anonymous_id=anon; _rdt_cid=rdt-click');
    vi.stubGlobal('navigator', { userAgent: '' });
    expect(getSignupMetadata()).toEqual({
      anonymousID: 'anon',
      rdtCid: 'rdt-click',
    });
  });
});
