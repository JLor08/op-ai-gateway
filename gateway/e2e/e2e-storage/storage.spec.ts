// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { spawn, execSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import * as zlib from "node:zlib";
import { expect, test, type Locator, type Page } from "@playwright/test";
import { messages } from "../../frontend/src/i18n";
import { login } from "../e2e/helpers";
import { HF_STUB_PORT, STORAGE_AGENT_BIN, STORAGE_LISTEN_PORT } from "../playwright.storage.config";
import { HF_COMMIT, HF_REPO, HF_TOKEN, startHFStub, sha256, type HFFile, type HFStub } from "./hf-stub";

// The storage-server feature through the portal UI, against one real agent
// with the storage role (see playwright.storage.config.ts). Serial: each
// scenario builds on the packages of the one before.

const t = messages.de;
const CSRF = { "X-OP-CSRF": "1" };
const DEV_EMAIL = "dev@example.test";
const DEV_PASSWORD = "dev-secret";
const SERVER_NAME = "E2E-Storage-Server";
const GOCACHE = process.env.GOCACHE ?? "/private/tmp/op-ai-gateway-go-build-cache";

const BIN_NAME = "e2e-tool";
const BIN_VERSION = "1.2.3";
const MODEL_NAME = "e2e-upload-model";
const HF_NAME = "tiny-model";

test.describe.configure({ mode: "serial" });

let page: Page;
let workRoot = "";
let binariesDir = "";
let modelsDir = "";
let serverId = "";
let agentToken = "";
let agent: ChildProcess | undefined;
let stub: HFStub;

// --- Test data ------------------------------------------------------------------

/** One ustar entry: a 512-byte header, the content, padded to 512. */
function tarEntry(name: string, content: Buffer, mode: number): Buffer {
  const header = Buffer.alloc(512);
  header.write(name, 0, "ascii");
  header.write(mode.toString(8).padStart(7, "0") + "\0", 100, "ascii");
  header.write("0000000\0", 108, "ascii");
  header.write("0000000\0", 116, "ascii");
  header.write(content.length.toString(8).padStart(11, "0") + "\0", 124, "ascii");
  header.write("00000000000\0", 136, "ascii");
  header.write("        ", 148, "ascii");
  header.write("0", 156, "ascii");
  header.write("ustar\0" + "00", 257, "ascii");
  let sum = 0;
  for (const b of header) sum += b;
  header.write(sum.toString(8).padStart(6, "0") + "\0 ", 148, "ascii");
  const pad = Buffer.alloc((512 - (content.length % 512)) % 512);
  return Buffer.concat([header, content, pad]);
}

function makeTarGz(): Buffer {
  const tar = Buffer.concat([
    tarEntry("bin/e2e-tool", Buffer.from("#!/bin/sh\necho e2e\n"), 0o755),
    tarEntry("README.txt", randomBytes(2048), 0o644),
    Buffer.alloc(1024)
  ]);
  return zlib.gzipSync(tar);
}

// --- Agent process ----------------------------------------------------------------

function spawnAgent(): void {
  const log = fs.openSync(path.join(workRoot, "agent.log"), "a");
  const child = spawn(STORAGE_AGENT_BIN, [], {
    env: {
      ...process.env,
      OP_AGENT_GATEWAY_URL: "http://127.0.0.1:8091",
      OP_AGENT_TOKEN: agentToken,
      OP_AGENT_INTERVAL: "500ms",
      OP_AGENT_CONFIG: path.join(workRoot, "server-agent.json"),
      OP_AGENT_CONFIG_FILES_DIR: path.join(workRoot, "config-files"),
      OP_AGENT_RUNTIME_CACHE: path.join(workRoot, "runtime.cache.json"),
      OP_AGENT_STORAGE_BINARIES_DIR: binariesDir,
      OP_AGENT_STORAGE_MODELS_DIR: modelsDir,
      OP_AGENT_STORAGE_LISTEN: "127.0.0.1",
      OP_AGENT_STORAGE_LISTEN_PORT: String(STORAGE_LISTEN_PORT),
      OP_AGENT_STORAGE_HF_ENDPOINT: `http://127.0.0.1:${HF_STUB_PORT}`,
      OP_AGENT_STORAGE_HF_TOKEN_ENV: "OP_E2E_HF_TOKEN",
      OP_E2E_HF_TOKEN: HF_TOKEN
    },
    stdio: ["ignore", log, log]
  });
  child.on("error", (err) => fs.writeSync(log, `# e2e: spawning the agent failed: ${String(err)}\n`));
  agent = child;
}

async function stopAgent(): Promise<void> {
  const a = agent;
  if (!a || a.exitCode !== null || a.signalCode !== null) return;
  await new Promise<void>((resolve) => {
    a.once("exit", () => resolve());
    a.kill("SIGTERM");
    const timer = setTimeout(() => {
      if (a.exitCode === null && a.signalCode === null) a.kill("SIGKILL");
    }, 10000);
    a.once("exit", () => clearTimeout(timer));
  });
}

// --- Page helpers -----------------------------------------------------------------

type Pkg = { id: string; name: string; state: string; kind: string; category: string; files: { rel_path: string; sha256?: string }[] };

async function packages(): Promise<Pkg[]> {
  const r = await page.request.get(`/api/portal/storage-servers/${serverId}/packages`);
  if (!r.ok()) return [];
  return ((await r.json()) as { packages: Pkg[] }).packages;
}

function pkgRow(name: string): Locator {
  return page.getByRole("row", { name: new RegExp(name) });
}

/** The storage-server list, freshly mounted: the nav link alone would keep a sub-view open. */
async function openStorageList(): Promise<void> {
  await page.goto("/portal/");
  await page.getByRole("link", { name: t.storageServers }).click();
  await expect(page.getByRole("row", { name: new RegExp(SERVER_NAME) })).toBeVisible();
}

async function openCatalog(): Promise<void> {
  await openStorageList();
  await page.getByRole("row", { name: new RegExp(SERVER_NAME) }).getByRole("button", { name: t.storageActionCatalog }).click();
  await expect(page.getByRole("heading", { name: new RegExp(t.storageCatalogTitle) })).toBeVisible();
}

test.beforeAll(async ({ browser }) => {
  execSync(`go build -o ${STORAGE_AGENT_BIN} .`, { cwd: "../../server-agent", stdio: "inherit", env: { ...process.env, GOCACHE } });
  workRoot = fs.mkdtempSync(path.join(os.tmpdir(), "op-e2e-storage-"));
  binariesDir = path.join(workRoot, "binaries");
  modelsDir = path.join(workRoot, "models");
  fs.mkdirSync(binariesDir);
  fs.mkdirSync(modelsDir);
  fs.writeFileSync(path.join(workRoot, "server-agent.json"), "{}\n");

  const hfFiles: HFFile[] = [
    { path: "weights/model.gguf", content: randomBytes(300 * 1024), lfs: true },
    { path: "config.json", content: Buffer.from('{"e2e":true}\n'), lfs: false }
  ];
  stub = await startHFStub(HF_STUB_PORT, hfFiles);

  page = await (await browser.newContext({ baseURL: "http://127.0.0.1:4173" })).newPage();
  await login(page, DEV_EMAIL, DEV_PASSWORD);
  const candidates = await page.request.get("/api/portal/server-admin-group-candidates");
  expect(candidates.ok(), `admin-group candidates: ${candidates.status()}`).toBe(true);
  const groups = ((await candidates.json()) as { data: { id: string }[] }).data;
  expect(groups.length).toBeGreaterThan(0);
  const created = await page.request.post("/api/portal/servers", {
    headers: CSRF,
    data: { name: SERVER_NAME, domain: "127.0.0.1", status: "active", roles: ["storage"], admin_group_ids: [groups[0].id], owner_ids: [] }
  });
  expect(created.ok(), `creating the server: ${created.status()} ${await created.text()}`).toBe(true);
  serverId = ((await created.json()) as { id: string }).id;
  const tok = await page.request.post(`/api/portal/servers/${serverId}/agent-token`, { headers: CSRF });
  expect(tok.ok(), `agent token: ${tok.status()}`).toBe(true);
  agentToken = ((await tok.json()) as { secret: string }).secret;
  spawnAgent();
});

test.afterAll(async () => {
  await stopAgent();
  await new Promise<void>((resolve) => (stub ? stub.server.close(() => resolve()) : resolve()));
  if (workRoot !== "") {
    const log = path.join(workRoot, "agent.log");
    if (fs.existsSync(log)) {
      console.log(`--- last lines of the agent's log (${log}) ---\n${fs.readFileSync(log, "utf8").split("\n").slice(-30).join("\n")}`);
    }
    if (process.env.OP_E2E_KEEP_LOGS !== "1") fs.rmSync(workRoot, { recursive: true, force: true });
  }
});

// --- Scenarios --------------------------------------------------------------------

test("1 — the catalog shows the storage agent as configured", async () => {
  await openCatalog();
  await expect
    .poll(
      async () => {
        await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
        return await page.getByText(t.storageCatalogNotConfigured).count();
      },
      { timeout: 60000, intervals: [1000] }
    )
    .toBe(0);
  await expect(page.getByText(t.storageHFTokenYes)).toBeVisible();
  await expect(page.getByText(t.storageCatalogEmpty)).toBeVisible();
});

test("2 — a generated .tar.gz binary is uploaded through the dialog and becomes ready with hashes", async () => {
  await page.getByRole("button", { name: t.storageUploadAction, exact: true }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: t.storageUploadKindBinary }).click();
  await dialog.getByTestId("storage-upload-file-input").setInputFiles({
    name: `${BIN_NAME}-${BIN_VERSION}.tar.gz`,
    mimeType: "application/gzip",
    buffer: makeTarGz()
  });
  // Name and version are prefilled from the archive's file name.
  await expect(dialog.getByLabel(t.storageUploadName)).toHaveValue(BIN_NAME);
  await expect(dialog.getByLabel(t.storageUploadVersion)).toHaveValue(BIN_VERSION);
  await dialog.getByRole("button", { name: t.storageUploadStart, exact: true }).click();
  await expect(dialog.getByText(t.storageUploadDone)).toBeVisible({ timeout: 60000 });
  await dialog.getByRole("button", { name: t.storageUploadClose, exact: true }).click();

  await expect.poll(async () => (await packages()).find((p) => p.name === BIN_NAME)?.state, { timeout: 60000, intervals: [1000] }).toBe("ready");
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await expect(pkgRow(BIN_NAME).getByText(t.storagePackageStateReady)).toBeVisible();
  await page.getByRole("button", { name: `${t.storageShowHashes} ${BIN_NAME}` }).click();
  const bin = (await packages()).find((p) => p.name === BIN_NAME)!;
  expect(bin.files.length).toBeGreaterThan(0);
  expect(bin.files[0].sha256).toMatch(/^[0-9a-f]{64}$/);
  await expect(page.getByText(bin.files[0].sha256!)).toBeVisible();
  expect(fs.existsSync(path.join(binariesDir, BIN_NAME, `${BIN_VERSION}.tar.gz`))).toBe(true);
});

test("3 — a two-file model is uploaded through the dialog and lands in its category", async () => {
  const weights = randomBytes(1536 * 1024);
  const tokenizer = randomBytes(4096);
  await page.getByRole("button", { name: t.storageUploadAction, exact: true }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: t.storageUploadKindModel }).click();
  await dialog.getByTestId("storage-upload-file-input").setInputFiles([
    { name: "model.gguf", mimeType: "application/octet-stream", buffer: weights },
    { name: "tokenizer.json", mimeType: "application/json", buffer: tokenizer }
  ]);
  await dialog.getByLabel(t.storageUploadName).fill(MODEL_NAME);
  await dialog.getByRole("button", { name: t.storageUploadStart, exact: true }).click();
  await expect(dialog.getByText(t.storageUploadDone)).toBeVisible({ timeout: 60000 });
  await dialog.getByRole("button", { name: t.storageUploadClose, exact: true }).click();

  await expect.poll(async () => (await packages()).find((p) => p.name === MODEL_NAME)?.state, { timeout: 60000, intervals: [1000] }).toBe("ready");
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await expect(pkgRow(MODEL_NAME).getByText(t.storagePackageStateReady)).toBeVisible();
  const pkg = (await packages()).find((p) => p.name === MODEL_NAME)!;
  const byRel = Object.fromEntries(pkg.files.map((f) => [f.rel_path, f.sha256]));
  expect(byRel["model.gguf"]).toBe(sha256(weights));
  expect(byRel["tokenizer.json"]).toBe(sha256(tokenizer));
  expect(fs.readFileSync(path.join(modelsDir, "chat", MODEL_NAME, "model.gguf")).equals(weights)).toBe(true);
});

test("4 — a Hugging Face repository (paginated tree, cross-host LFS redirect with a cut-short download resumed by Range, one non-LFS file) is imported", async () => {
  await page.getByRole("button", { name: t.storageImportHFAction }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel(t.hfRepo).fill(HF_REPO);
  await dialog.getByRole("button", { name: t.hfListFiles }).click();
  const group = dialog.getByRole("group", { name: t.hfFilesHeading });
  await expect(group.getByRole("checkbox")).toHaveCount(2, { timeout: 60000 });
  await expect(dialog.getByText(`${HF_REPO}@${HF_COMMIT.slice(0, 12)}`)).toBeVisible();
  for (const f of stub.files) {
    await group.getByRole("checkbox", { name: new RegExp(f.path.replace(".", "\\.")) }).check();
  }
  await expect(dialog.getByLabel(t.hfName)).toHaveValue(HF_NAME);
  await dialog.getByRole("button", { name: t.hfImportStart, exact: true }).click();
  await expect(dialog.getByText(t.hfImportDone)).toBeVisible();
  await dialog.getByRole("button", { name: t.hfClose, exact: true }).click();

  await expect.poll(async () => (await packages()).find((p) => p.name === HF_NAME)?.state, { timeout: 90000, intervals: [1000] }).toBe("ready");
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await expect(pkgRow(HF_NAME).getByText(t.storagePackageStateReady)).toBeVisible();
  for (const f of stub.files) {
    expect(fs.readFileSync(path.join(modelsDir, "chat", HF_NAME, f.path)).equals(f.content), f.path).toBe(true);
  }
  // The LFS file went through the cross-host redirect, the cut-short first
  // download was resumed with a Range request, and the token followed the API
  // and resolve hops but not the host change.
  const lfs = stub.hits.filter((h) => h.path === "cdn:weights/model.gguf");
  expect(stub.hits.some((h) => h.path === "weights/model.gguf")).toBe(true);
  expect(lfs.length).toBeGreaterThanOrEqual(2);
  expect(lfs.some((h) => /^bytes=\d+-$/.test(h.range))).toBe(true);
  expect(lfs.every((h) => h.auth === "")).toBe(true);
  expect(stub.hits.filter((h) => !h.path.startsWith("cdn:")).every((h) => h.auth === `Bearer ${HF_TOKEN}`)).toBe(true);
});

test("5 — the jobs view lists the finished uploads and the import", async () => {
  await openStorageList();
  await page.getByRole("row", { name: new RegExp(SERVER_NAME) }).getByRole("button", { name: t.storageActionJobs }).click();
  await expect(page.getByText(t.storageJobsNoneActive)).toBeVisible({ timeout: 30000 });
  const history = page.getByRole("table");
  await expect(history.getByRole("row", { name: new RegExp(`${t.storageJobKindHFImport}.*${HF_NAME}.*${t.storageJobStateDone}`) })).toBeVisible();
  await expect(history.getByRole("row", { name: new RegExp(`${t.storageJobKindUpload}.*${MODEL_NAME}.*${t.storageJobStateDone}`) })).toBeVisible();
  await expect(history.getByRole("row", { name: new RegExp(`${t.storageJobKindUpload}.*${BIN_NAME}.*${t.storageJobStateDone}`) })).toBeVisible();
});

test("6 — deleting the uploaded model removes it from the catalog and from disk", async () => {
  await openCatalog();
  await page.getByRole("button", { name: `${t.storageDeletePackage} ${MODEL_NAME}` }).click();
  await page.getByRole("dialog").getByRole("button", { name: t.storageDeletePackage, exact: true }).click();
  await expect.poll(async () => (await packages()).some((p) => p.name === MODEL_NAME), { timeout: 60000, intervals: [1000] }).toBe(false);
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await expect(pkgRow(MODEL_NAME)).toHaveCount(0);
  await expect.poll(() => fs.existsSync(path.join(modelsDir, "chat", MODEL_NAME)), { timeout: 30000 }).toBe(false);
  // The other packages are untouched.
  await expect(pkgRow(HF_NAME)).toBeVisible();
});

test("7 — a stored file truncated on disk is reported missing by the next inventory", async () => {
  // The agent rescans the disk at start and every 5 minutes; restarting it
  // after the truncation is what keeps the suite fast.
  await stopAgent();
  fs.truncateSync(path.join(modelsDir, "chat", HF_NAME, "weights/model.gguf"), 10);
  spawnAgent();
  await expect.poll(async () => (await packages()).find((p) => p.name === HF_NAME)?.state, { timeout: 120000, intervals: [1000] }).toBe("missing");
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await expect(pkgRow(HF_NAME).getByText(t.storagePackageStateMissing)).toBeVisible();
  // The untouched binary stays ready.
  await expect(pkgRow(BIN_NAME).getByText(t.storagePackageStateReady)).toBeVisible();
});
