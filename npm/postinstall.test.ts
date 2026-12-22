import AdmZip from "adm-zip";
import assert from "assert";
import crypto from "crypto";
import fs from "fs";
import { Response } from "node-fetch";
import os from "os";
import path from "path";
import { describe, it } from "node:test";
import * as tar from "tar";
import {
  ChecksumError,
  getBinaryUrl,
  getChecksumsUrl,
  install,
  parseChecksums,
} from "./postinstall";

type Route = { status: number; body: Buffer | string } | Error;

/**
 * Builds an archive in the format this platform downloads, holding a single
 * `inngest` file with the given contents.
 */
function makeArchive(contents: string): Buffer {
  if (process.platform === "win32") {
    const zip = new AdmZip();
    zip.addFile("inngest.exe", Buffer.from(contents));
    return zip.toBuffer();
  }

  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "inngest-archive-"));
  try {
    fs.writeFileSync(path.join(dir, "inngest"), contents);
    return Buffer.concat(
      Array.from(tar.createSync({ gzip: true, cwd: dir }, ["inngest"]))
    );
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

function sha256(buf: Buffer): string {
  return crypto.createHash("sha256").update(buf).digest("hex");
}

/**
 * A `fetch` stand-in that answers from `routes` and records every URL asked
 * for. Unknown URLs are a 404.
 */
function fakeFetch(routes: Record<string, Route>) {
  const requested: string[] = [];
  const fn = async (url: string) => {
    requested.push(url);
    const route = routes[url] ?? { status: 404, body: "not found" };
    if (route instanceof Error) {
      throw route;
    }
    return new Response(route.body, { status: route.status });
  };
  return { fetch: fn as any, requested };
}

describe("parseChecksums", () => {
  it("parses goreleaser's checksums.txt format", () => {
    const a = "a".repeat(64);
    const b = "B".repeat(64);
    const checksums = parseChecksums(
      `${a}  inngest_1.0.0_linux_amd64.tar.gz\r\n${b} *inngest_1.0.0_windows_amd64.zip\n\nnot a checksum line\n`
    );

    assert.strictEqual(checksums.size, 2);
    assert.strictEqual(checksums.get("inngest_1.0.0_linux_amd64.tar.gz"), a);
    assert.strictEqual(
      checksums.get("inngest_1.0.0_windows_amd64.zip"),
      "b".repeat(64)
    );
  });
});

describe("install", () => {
  const cdnChecksums = getChecksumsUrl("cdn").href;
  const githubChecksums = getChecksumsUrl("github").href;

  const genuine = makeArchive("genuine binary");
  const tampered = makeArchive("tampered binary");

  /**
   * Runs `fn` with this platform's archive URLs and a fresh install directory,
   * removing the directory afterwards.
   */
  async function withInstallDir(
    fn: (ctx: {
      cdnArchive: string;
      githubArchive: string;
      checksumsFor: (archive: Buffer) => string;
      targetPath: string;
      installed: () => string[];
    }) => Promise<void>
  ) {
    const cdnArchive = (await getBinaryUrl("cdn")).href;
    const githubArchive = (await getBinaryUrl("github")).href;
    const archiveName = path.posix.basename(new URL(cdnArchive).pathname);
    const targetPath = fs.mkdtempSync(path.join(os.tmpdir(), "inngest-bin-"));

    try {
      await fn({
        cdnArchive,
        githubArchive,
        checksumsFor: (archive) => `${sha256(archive)}  ${archiveName}\n`,
        targetPath,
        installed: () => fs.readdirSync(targetPath),
      });
    } finally {
      fs.rmSync(targetPath, { recursive: true, force: true });
    }
  }

  it("installs an archive whose checksum matches, checked against the other source", () =>
    withInstallDir(async (t) => {
      const { fetch, requested } = fakeFetch({
        [t.cdnArchive]: { status: 200, body: genuine },
        [githubChecksums]: { status: 200, body: t.checksumsFor(genuine) },
      });

      await install({ fetch, targetPath: t.targetPath });

      assert.strictEqual(t.installed().length, 1);
      assert.deepStrictEqual(requested, [t.cdnArchive, githubChecksums]);
    }));

  it("refuses a tampered archive, extracts nothing, and does not fall back", () =>
    withInstallDir(async (t) => {
      const { fetch, requested } = fakeFetch({
        [t.cdnArchive]: { status: 200, body: tampered },
        [t.githubArchive]: { status: 200, body: tampered },
        [githubChecksums]: { status: 200, body: t.checksumsFor(genuine) },
      });

      await assert.rejects(
        install({ fetch, targetPath: t.targetPath }),
        (err: unknown) => {
          assert.ok(err instanceof ChecksumError);
          assert.match(err.message, /Checksum mismatch/);
          return true;
        }
      );

      assert.deepStrictEqual(t.installed(), []);
      assert.ok(!requested.includes(t.githubArchive));
    }));

  it("refuses an archive that checksums.txt does not list", () =>
    withInstallDir(async (t) => {
      const { fetch } = fakeFetch({
        [t.cdnArchive]: { status: 200, body: genuine },
        [githubChecksums]: {
          status: 200,
          body: `${sha256(genuine)}  some_other_archive.tar.gz\n`,
        },
      });

      await assert.rejects(
        install({ fetch, targetPath: t.targetPath }),
        (err: unknown) => {
          assert.ok(err instanceof ChecksumError);
          assert.match(err.message, /has no checksum for/);
          return true;
        }
      );
      assert.deepStrictEqual(t.installed(), []);
    }));

  it("uses the archive's own source for checksums when the other is unreachable", () =>
    withInstallDir(async (t) => {
      const { fetch, requested } = fakeFetch({
        [t.cdnArchive]: { status: 200, body: genuine },
        [githubChecksums]: new Error("getaddrinfo ENOTFOUND github.com"),
        [cdnChecksums]: { status: 200, body: t.checksumsFor(genuine) },
      });

      await install({ fetch, targetPath: t.targetPath });

      assert.strictEqual(t.installed().length, 1);
      assert.deepStrictEqual(requested, [
        t.cdnArchive,
        githubChecksums,
        cdnChecksums,
      ]);
    }));

  it("fails closed when no checksums.txt can be fetched", () =>
    withInstallDir(async (t) => {
      const { fetch } = fakeFetch({
        [t.cdnArchive]: { status: 200, body: genuine },
        [t.githubArchive]: { status: 200, body: genuine },
      });

      await assert.rejects(
        install({ fetch, targetPath: t.targetPath }),
        (err: unknown) => {
          assert.ok(err instanceof ChecksumError);
          assert.match(err.message, /Unable to fetch checksums\.txt/);
          return true;
        }
      );
      assert.deepStrictEqual(t.installed(), []);
    }));

  it("verifies the GitHub fallback against the CDN's checksums", () =>
    withInstallDir(async (t) => {
      const { fetch, requested } = fakeFetch({
        [t.cdnArchive]: { status: 503, body: "unavailable" },
        [t.githubArchive]: { status: 200, body: genuine },
        [cdnChecksums]: { status: 200, body: t.checksumsFor(genuine) },
      });

      await install({ fetch, targetPath: t.targetPath });

      assert.strictEqual(t.installed().length, 1);
      assert.deepStrictEqual(requested, [
        t.cdnArchive,
        t.githubArchive,
        cdnChecksums,
      ]);
    }));

  it("refuses a tampered GitHub fallback", () =>
    withInstallDir(async (t) => {
      const { fetch } = fakeFetch({
        [t.cdnArchive]: { status: 503, body: "unavailable" },
        [t.githubArchive]: { status: 200, body: tampered },
        [cdnChecksums]: { status: 200, body: t.checksumsFor(genuine) },
      });

      await assert.rejects(
        install({ fetch, targetPath: t.targetPath }),
        ChecksumError
      );
      assert.deepStrictEqual(t.installed(), []);
    }));
});
