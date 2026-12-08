// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { createHash } from "node:crypto";
import * as http from "node:http";

// A minimal Hugging Face Hub for the agent's client (server-agent/internal/
// storage/hf.go): revision -> commit, a paginated tree listing (Link header),
// and `resolve` downloads with Range support; the LFS file is served through
// a redirect to another host name, whose first full download is cut short.

export const HF_REPO = "e2e/tiny-model";
export const HF_COMMIT = "0123456789abcdef0123456789abcdef01234567";
export const HF_TOKEN = "hf_e2e_stub_token";

export type HFFile = { path: string; content: Buffer; lfs: boolean };

export function gitBlobId(content: Buffer): string {
  return createHash("sha1").update(`blob ${content.length}\0`).update(content).digest("hex");
}

export function sha256(content: Buffer): string {
  return createHash("sha256").update(content).digest("hex");
}

export type HFStub = {
  server: http.Server;
  files: HFFile[];
  /** Resolve requests seen: method, path, Range and whether a token came. */
  hits: { path: string; range: string; auth: string }[];
};

export function startHFStub(port: number, files: HFFile[]): Promise<HFStub> {
  const base = `http://127.0.0.1:${port}`;
  const hits: HFStub["hits"] = [];
  const truncated = new Set<string>();
  const entry = (f: HFFile) =>
    f.lfs
      ? { type: "file", path: f.path, size: f.content.length + 134, oid: "f".repeat(40), lfs: { oid: sha256(f.content), size: f.content.length } }
      : { type: "file", path: f.path, size: f.content.length, oid: gitBlobId(f.content) };
  const pages = [[files[0]], files.slice(1)].filter((p) => p.length > 0);

  const server = http.createServer((req, res) => {
    const url = new URL(req.url ?? "/", base);
    const json = (body: unknown, headers: Record<string, string> = {}) => {
      res.writeHead(200, { "Content-Type": "application/json", ...headers });
      res.end(JSON.stringify(body));
    };
    const revision = `/api/models/${HF_REPO}/revision/`;
    const tree = `/api/models/${HF_REPO}/tree/${HF_COMMIT}`;
    if (url.pathname.startsWith(revision)) {
      return json({ sha: HF_COMMIT });
    }
    if (url.pathname === tree) {
      const page = Number(url.searchParams.get("page") ?? "0");
      const headers: Record<string, string> = {};
      if (page + 1 < pages.length) {
        headers.Link = `<${base}${tree}?recursive=true&expand=true&page=${page + 1}>; rel="next"`;
      }
      return json((pages[page] ?? []).map(entry), headers);
    }
    const resolve = `/${HF_REPO}/resolve/${HF_COMMIT}/`;
    if (url.pathname.startsWith(resolve)) {
      const rel = decodeURIComponent(url.pathname.slice(resolve.length));
      const f = files.find((x) => x.path === rel);
      if (!f) {
        res.writeHead(404).end();
        return;
      }
      hits.push({ path: rel, range: String(req.headers.range ?? ""), auth: String(req.headers.authorization ?? "") });
      if (f.lfs) {
        // The CDN hop is a different host name (localhost, not 127.0.0.1) of
        // the same stub, as on the real Hub: the agent must drop the token.
        res.writeHead(302, { Location: `http://localhost:${port}/cdn/${encodeURIComponent(rel)}` });
        res.end();
        return;
      }
      return serve(req, res, f.content);
    }
    if (url.pathname.startsWith("/cdn/")) {
      const rel = decodeURIComponent(url.pathname.slice("/cdn/".length));
      const f = files.find((x) => x.path === rel);
      if (!f) {
        res.writeHead(404).end();
        return;
      }
      hits.push({ path: `cdn:${rel}`, range: String(req.headers.range ?? ""), auth: String(req.headers.authorization ?? "") });
      // The first full request for each LFS file is cut in half (headers
      // announce the whole body, then the socket dies) so the agent has to
      // resume with a Range request.
      if (!req.headers.range && !truncated.has(rel)) {
        truncated.add(rel);
        res.writeHead(200, { "Content-Length": f.content.length, "Content-Type": "application/octet-stream" });
        res.write(f.content.subarray(0, Math.floor(f.content.length / 2)), () => req.socket.destroy());
        return;
      }
      return serve(req, res, f.content);
    }
    res.writeHead(404).end();
  });
  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(port, "127.0.0.1", () => resolve({ server, files, hits }));
  });
}

function serve(req: http.IncomingMessage, res: http.ServerResponse, content: Buffer): void {
  const m = /^bytes=(\d+)-$/.exec(String(req.headers.range ?? ""));
  if (m) {
    const start = Number(m[1]);
    if (start >= content.length) {
      res.writeHead(416, { "Content-Range": `bytes */${content.length}` }).end();
      return;
    }
    res.writeHead(206, {
      "Content-Length": content.length - start,
      "Content-Range": `bytes ${start}-${content.length - 1}/${content.length}`
    });
    res.end(content.subarray(start));
    return;
  }
  res.writeHead(200, { "Content-Length": content.length, "Content-Type": "application/octet-stream" });
  res.end(content);
}
