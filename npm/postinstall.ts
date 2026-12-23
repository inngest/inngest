#!/usr/bin/env node
import AdmZip from "adm-zip";
import crypto from "crypto";
import Debug from "debug";
import fetch, { Response } from "node-fetch";
import path from "path";
import * as tar from "tar";
import { URL } from "url";
import packageJson from "./package.json";

const rootDebug = Debug("inngest:cli");

type Source = "cdn" | "github";
type Fetch = typeof fetch;

/**
 * Thrown when a downloaded archive can't be verified against the release's
 * published checksums. Installation stops here instead of falling back to
 * another source.
 */
export class ChecksumError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "ChecksumError";
  }
}

/**
 * A map of Node's `process.arch` to Golang's `$GOARCH` equivalent.
 */
const archMap: Partial<Record<typeof process.arch, string>> = {
  arm64: "arm64",
  x64: "amd64",
};

/**
 * Known extensions that we package our binaries with.
 *
 * In an enum so that we can be type-safe with Record<> and ensure we're always
 * handling any extensions we add here.
 */
enum KnownExtension {
  Tar = ".tar.gz",
  Zip = ".zip",
}

/**
 * A map of Node's `process.platform` to Golang's `$GOOS` equivalent and the
 * extension of the packaged binary we provide.
 */
const platformMap: Partial<
  Record<
    typeof process.platform,
    { platform: string; extension: KnownExtension }
  >
> = {
  linux: { platform: "linux", extension: KnownExtension.Tar },
  darwin: { platform: "darwin", extension: KnownExtension.Tar },
  win32: { platform: "windows", extension: KnownExtension.Zip },
};

/**
 * Fetches the supposed URL of the binary on GitHub for this version.
 */
export async function getBinaryUrl(source: Source): Promise<URL> {
  const debug = rootDebug.extend("getBinaryUrl");

  const { arch, platform } = getArchPlatform();

  debug({ arch, platform, source });

  let version = packageJson.version.trim();
  debug("package.json version:", version);

  if (source === "cdn") {
    const url = new URL(
      `https://cli.inngest.com/artifact/v${version}/inngest_${version}_${platform.platform}_${arch}${platform.extension}`
    );
    debug("targetUrl:", url.href);
    return url;
  } else {
    const url = new URL(
      `https://github.com/inngest/inngest/releases/download/v${version}/inngest_${version}_${platform.platform}_${arch}${platform.extension}`
    );
    debug("targetUrl:", url.href);
    return url;
  }
}

/**
 * Returns the URL of the `checksums.txt` published alongside this version's
 * archives.
 */
export function getChecksumsUrl(source: Source): URL {
  const version = packageJson.version.trim();

  if (source === "cdn") {
    return new URL(
      `https://cli.inngest.com/artifact/v${version}/checksums.txt`
    );
  }

  return new URL(
    `https://github.com/inngest/inngest/releases/download/v${version}/checksums.txt`
  );
}

/**
 * Parses a `checksums.txt` (`<sha256>  <file name>` per line) into a map of
 * file name to lowercase hex digest.
 */
export function parseChecksums(text: string): Map<string, string> {
  const checksums = new Map<string, string>();

  for (const line of text.split(/\r?\n/)) {
    const match = line.trim().match(/^([0-9a-fA-F]{64})\s+\*?(.+)$/);
    if (match) {
      checksums.set(match[2].trim(), match[1].toLowerCase());
    }
  }

  return checksums;
}

/**
 * Fetches the expected SHA-256 of `archiveName` from a release's
 * `checksums.txt`.
 *
 * The source the archive did not come from is asked first, so an archive from
 * the CDN is checked against GitHub's copy of the checksums and vice versa. The
 * archive's own source is only used when the other one can't be reached.
 *
 * @throws {ChecksumError} if no `checksums.txt` can be fetched, or if a fetched
 * one has no entry for this archive.
 */
async function getExpectedChecksum(
  archiveName: string,
  archiveSource: Source,
  fetchImpl: Fetch
): Promise<string> {
  const debug = rootDebug.extend("getExpectedChecksum");

  const sources: Source[] =
    archiveSource === "cdn" ? ["github", "cdn"] : ["cdn", "github"];
  const failures: string[] = [];

  for (const source of sources) {
    const url = getChecksumsUrl(source);
    debug("fetching checksums from:", url.href);

    let text: string;
    try {
      const res = await fetchImpl(url.href, { redirect: "follow" });
      if (res.status !== 200) {
        throw new Error(`invalid response status code: ${res.status}`);
      }
      text = await res.text();
    } catch (err) {
      debug("failed to fetch checksums:", err);
      failures.push(`${url.href}: ${err instanceof Error ? err.message : err}`);
      continue;
    }

    const expected = parseChecksums(text).get(archiveName);
    if (!expected) {
      throw new ChecksumError(`${url.href} has no checksum for ${archiveName}`);
    }

    debug("expected sha256:", expected);
    return expected;
  }

  throw new ChecksumError(
    `Unable to fetch checksums.txt to verify ${archiveName}:\n  ${failures.join(
      "\n  "
    )}`
  );
}

/**
 * @throws {ChecksumError} if the SHA-256 of `archive` is not `expected`.
 */
function verifyChecksum(
  archive: Buffer,
  archiveName: string,
  expected: string
) {
  const actual = crypto.createHash("sha256").update(archive).digest("hex");
  rootDebug.extend("verifyChecksum")({ archiveName, expected, actual });

  if (actual !== expected) {
    throw new ChecksumError(
      `Checksum mismatch for ${archiveName}: expected sha256 ${expected}, got ${actual}. Refusing to install.`
    );
  }
}

/**
 * Return the platform and architecture included in the supposed binary name
 * from `$GOOS` and `$GOARCH`.
 *
 * @throws when the arch or platform are not supported by this script.
 */
function getArchPlatform() {
  const debug = rootDebug.extend("getArchPlatform");

  const arch = archMap[process.arch];
  const platform = platformMap[process.platform];

  debug({
    arch,
    platform,
    "process.arch": process.arch,
    "process.platform": process.platform,
  });

  if (!arch) {
    throw new Error(`Unsupported architecture: ${process.arch}`);
  }

  if (!platform) {
    throw new Error(`Unsupported platform: ${process.platform}`);
  }

  return { arch, platform };
}

/**
 * Attempts to fetch a binary given a `url` and returns the response so long as
 * it is a successful `200 OK`.
 *
 * @throws when the response is not `200 OK`.
 */
function downloadBinary(
  /**
   * The URL to download the binary from.
   */
  url: URL,

  fetchImpl: Fetch = fetch
): Promise<Response> {
  const debug = rootDebug.extend("downloadBinary");

  /**
   * Using `new Promise()` here so that we can use listeners when dealing with
   * the request in order to ensure it's valid without using the body.
   */
  return new Promise(async (resolve, reject) => {
    debug("downloading binary from:", url.href);

    fetchImpl(url.href, {
      redirect: "follow",
    })
      .then((res) => {
        if (res.status !== 200) {
          throw new Error(
            `Error downloading binary; invalid response status code: ${res.status}`
          );
        }

        resolve(res);
      })
      .catch(reject);
  });
}

/**
 * Takes a downloaded, already-verified archive and unpacks it to the local
 * `bin` dir within the package contents.
 *
 * @throws if creating the target location or unpacking fails
 */
function extractBinaryToInstallLocation(
  /**
   * The full contents of the downloaded archive.
   */
  archive: Buffer,

  /**
   * The original URL used to access the binary.
   *
   * We need this to determine the extension of the binary to decide how to
   * safely unpack it on this platform/arch. We can't use `req.path` for this
   * because that can be mutated if we're redirected to a different URL to
   * perform the download.
   */
  originalUrl: URL,

  targetPath: string
): Promise<void> {
  const debug = rootDebug.extend("extractBinaryToInstallLocation");

  return new Promise<void>((resolve, reject) => {
    debug("targetPath:", targetPath);

    /**
     * A different unpacking strategy will be needed for every extension, so
     * account for them all here.
     *
     * Bit messy having them inline, but all of this is only running once, so
     * it's fine to keep them here and in context.
     */
    const strategies: Record<KnownExtension, () => void> = {
      [KnownExtension.Tar]: () => {
        debug("unpacking using tar strategy");
        tar
          .extract({
            cwd: targetPath,
            input: archive,
          })
          .then(() => resolve(), reject);
      },
      [KnownExtension.Zip]: () => {
        debug("unpacking using zip strategy");
        try {
          const zip = new AdmZip(archive);
          zip.extractAllTo(targetPath, true);
          resolve();
        } catch (err) {
          reject(err);
        }
      },
    };

    /**
     * Find the correct strategy for us to use for unpacking the binary.
     */
    const [, strategy] = Object.entries(strategies).find(([knownExt]) => {
      return originalUrl.pathname.endsWith(knownExt);
    }) || [, null];

    if (!strategy) {
      return reject(new Error("Unsupported extension"));
    }

    strategy();
  });
}

/**
 * Downloads the archive from `source`, verifies it against the release's
 * `checksums.txt`, and only then unpacks it.
 */
async function installFromSource(
  source: Source,
  fetchImpl: Fetch,
  targetPath: string
): Promise<void> {
  const binaryUrl = await getBinaryUrl(source);
  const res = await downloadBinary(binaryUrl, fetchImpl);
  const archive = await res.buffer();

  const archiveName = path.posix.basename(binaryUrl.pathname);
  const expected = await getExpectedChecksum(archiveName, source, fetchImpl);
  verifyChecksum(archive, archiveName, expected);

  await extractBinaryToInstallLocation(archive, binaryUrl, targetPath);
}

/**
 * Installs the binary from the CDN, falling back to GitHub if the CDN can't
 * serve it. A checksum failure is never retried from the other source.
 */
export async function install({
  fetch: fetchImpl = fetch,
  targetPath = path.resolve("./bin"),
}: { fetch?: Fetch; targetPath?: string } = {}): Promise<void> {
  try {
    await installFromSource("cdn", fetchImpl, targetPath);
    rootDebug("postinstall complete (via cdn)");
  } catch (err) {
    if (err instanceof ChecksumError) {
      throw err;
    }

    rootDebug("failed to download from cdn; falling back to github");
    await installFromSource("github", fetchImpl, targetPath);
    rootDebug("postinstall complete (via github)");
  }
}

async function main() {
  rootDebug("postinstall started");

  /**
   * Allow skipping this step for builds and local dev.
   */
  if (process.env.SKIP_POSTINSTALL) {
    rootDebug("SKIP_POSTINSTALL was defined; skipping postinstall");
    process.exit(0);
  }

  try {
    await install();
  } catch (err) {
    console.error(err);
    process.exit(1);
  }
}

/**
 * Only run when executed as the postinstall script, so the functions above can
 * be imported by tests.
 */
if (require.main === module) {
  main();
}
