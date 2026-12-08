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
import {
  AI_ROUTER_PORT,
  HF_STUB_PORT,
  INSTALLED_TOOL_BIN,
  STORAGE_AGENT_BIN,
  STORAGE_LISTEN_PORT,
} from "../playwright.storage.config";
import {
  HF_COMMIT,
  HF_REPO,
  HF_TOKEN,
  startHFStub,
  sha256,
  type HFFile,
  type HFStub,
} from "./hf-stub";

// The storage-server feature through the portal UI, against one real agent
// with the storage role (see playwright.storage.config.ts). Serial: each
// scenario builds on the packages of the one before.

const t = messages.de;
const CSRF = { "X-OP-CSRF": "1" };
const DEV_EMAIL = "dev@example.test";
const DEV_PASSWORD = "dev-secret";
const SERVER_NAME = "E2E-Storage-Server";
const GOCACHE =
  process.env.GOCACHE ?? "/private/tmp/op-ai-gateway-go-build-cache";

const BIN_NAME = "e2e-tool";
const BIN_VERSION = "1.2.3";
const MODEL_NAME = "e2e-upload-model";
const HF_NAME = "tiny-model";
const BIG_NAME = "e2e-big-model";
const BIG_BYTES = 16 * 1024 * 1024;
const AI_SERVER_NAME = "E2E-KI-Server";
// The runnable test binary package (see INSTALLED_TOOL_BIN) and the runtime
// model that runs it. The tar entry is bin/<TOOL_NAME>.
const TOOL_NAME = "e2e-serve";
const TOOL_VERSION = "0.1.0";
const TOOL_MODEL = "e2e-installed-model";
// The gateway origin for the one raw SSE read (the portal proxy on 4173 is not
// part of what the runtime status stream proves).
const GW = "http://127.0.0.1:8091";

test.describe.configure({ mode: "serial" });

let page: Page;
let workRoot = "";
let binariesDir = "";
let modelsDir = "";
let serverId = "";
let agentToken = "";
let agent: ChildProcess | undefined;
// The AI-role agent (copy target): its own install dirs below workRoot.
let installBinariesDir = "";
let installModelsDir = "";
let aiServerId = "";
let aiToken = "";
let aiAgent: ChildProcess | undefined;
let stub: HFStub;
// The installed test binary package on the AI server and its runtime mapping.
let toolBinary = "";
let toolMapping = "";

// --- Test data ------------------------------------------------------------------

/** One ustar entry: a 512-byte header, the content, padded to 512. */
function tarEntry(name: string, content: Buffer, mode: number): Buffer {
  const header = Buffer.alloc(512);
  header.write(name, 0, "ascii");
  header.write(mode.toString(8).padStart(7, "0") + "\0", 100, "ascii");
  header.write("0000000\0", 108, "ascii");
  header.write("0000000\0", 116, "ascii");
  header.write(
    content.length.toString(8).padStart(11, "0") + "\0",
    124,
    "ascii",
  );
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

/** The runnable test binary as a .tar.gz binary package: bin/<name> with the exec bit. */
function makeToolTarGz(binary: Buffer): Buffer {
  const tar = Buffer.concat([
    tarEntry(`bin/${TOOL_NAME}`, binary, 0o755),
    Buffer.alloc(1024),
  ]);
  return zlib.gzipSync(tar);
}

function makeTarGz(): Buffer {
  const tar = Buffer.concat([
    tarEntry("bin/e2e-tool", Buffer.from("#!/bin/sh\necho e2e\n"), 0o755),
    tarEntry("README.txt", randomBytes(2048), 0o644),
    Buffer.alloc(1024),
  ]);
  return zlib.gzipSync(tar);
}

// --- Agent process ----------------------------------------------------------------

// Copies are slowed to 4 Mbit/s (0.5 MB/s) at the storage listener. Uploads and
// Hugging Face imports are not served copies and stay unlimited. The
// limiter's 1 MiB burst lets the small packages through at once, while the
// 16 MiB model of the cancel scenario needs about 30 s -- long enough to
// observe it running, queue a second copy behind it and cancel it.
const STORAGE_MBPS = "4";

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
      OP_AGENT_STORAGE_MAX_TRANSFER_MBPS: STORAGE_MBPS,
      OP_AGENT_STORAGE_BINARIES_DIR: binariesDir,
      OP_AGENT_STORAGE_MODELS_DIR: modelsDir,
      OP_AGENT_STORAGE_LISTEN: "127.0.0.1",
      OP_AGENT_STORAGE_LISTEN_PORT: String(STORAGE_LISTEN_PORT),
      OP_AGENT_STORAGE_HF_ENDPOINT: `http://127.0.0.1:${HF_STUB_PORT}`,
      OP_AGENT_STORAGE_HF_TOKEN_ENV: "OP_E2E_HF_TOKEN",
      OP_E2E_HF_TOKEN: HF_TOKEN,
    },
    stdio: ["ignore", log, log],
  });
  child.on("error", (err) =>
    fs.writeSync(log, `# e2e: spawning the agent failed: ${String(err)}\n`),
  );
  agent = child;
}

/** The AI agent: same binary, the install dirs and a copy cap of 1 from its config file. */
function spawnAIAgent(): void {
  const log = fs.openSync(path.join(workRoot, "ai-agent.log"), "a");
  const child = spawn(STORAGE_AGENT_BIN, [], {
    env: {
      ...process.env,
      OP_AGENT_GATEWAY_URL: "http://127.0.0.1:8091",
      OP_AGENT_TOKEN: aiToken,
      OP_AGENT_INTERVAL: "500ms",
      OP_AGENT_CONFIG: path.join(workRoot, "ai-agent.json"),
      OP_AGENT_CONFIG_FILES_DIR: path.join(workRoot, "ai-config-files"),
      OP_AGENT_RUNTIME_CACHE: path.join(workRoot, "ai-runtime.cache.json"),
    },
    stdio: ["ignore", log, log],
  });
  child.on("error", (err) =>
    fs.writeSync(log, `# e2e: spawning the AI agent failed: ${String(err)}\n`),
  );
  aiAgent = child;
}

async function stopAgent(): Promise<void> {
  await stopProc(agent);
  await stopProc(aiAgent);
}

async function stopProc(a: ChildProcess | undefined): Promise<void> {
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

type Pkg = {
  id: string;
  name: string;
  state: string;
  kind: string;
  category: string;
  files: { rel_path: string; sha256?: string }[];
};

async function packages(): Promise<Pkg[]> {
  const r = await page.request.get(
    `/api/portal/storage-servers/${serverId}/packages`,
  );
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
  await expect(
    page.getByRole("row", { name: new RegExp(SERVER_NAME) }),
  ).toBeVisible();
}

async function openCatalog(): Promise<void> {
  await openStorageList();
  await page
    .getByRole("row", { name: new RegExp(SERVER_NAME) })
    .getByRole("button", { name: t.storageActionCatalog })
    .click();
  await expect(
    page.getByRole("heading", { name: new RegExp(t.storageCatalogTitle) }),
  ).toBeVisible();
}

type CopyTarget = { server_id: string; eligible: boolean; reason?: string };
type JobDTO = {
  id: string;
  kind: string;
  state: string;
  package_id: string;
  target_server_id: string;
  error_code: string;
  package?: { name?: string };
  progress?: { phase: string; bytes_done: number };
};

async function copyTargets(pkgId: string): Promise<CopyTarget[]> {
  const r = await page.request.get(
    `/api/portal/storage-servers/${serverId}/packages/${pkgId}/copy-targets`,
  );
  return r.ok() ? ((await r.json()) as { data: CopyTarget[] }).data : [];
}

/** The copy jobs onto the AI server, newest first. */
async function aiJobs(): Promise<JobDTO[]> {
  const r = await page.request.get(
    `/api/portal/servers/${aiServerId}/storage-jobs?limit=100`,
  );
  return r.ok() ? ((await r.json()) as { data: JobDTO[] }).data : [];
}

async function newestJob(name: string): Promise<JobDTO | undefined> {
  return (await aiJobs()).find((j) => j.package?.name === name);
}

async function pkgByName(name: string): Promise<Pkg> {
  const p = (await packages()).find((x) => x.name === name);
  expect(p, `package ${name}`).toBeDefined();
  return p!;
}

/** Chooses the AI server in the copy dialog of a catalog row (the catalog must be open). */
async function copyThroughDialog(name: string): Promise<void> {
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await page
    .getByRole("button", { name: `${t.storageCopyAction} ${name}` })
    .click();
  const dialog = page.getByRole("dialog");
  const box = dialog.getByRole("checkbox", { name: AI_SERVER_NAME });
  await expect(box).toBeEnabled({ timeout: 30000 });
  await expect(dialog.getByTestId(`copy-fit-${aiServerId}`)).toContainText(
    t.copyDialogFits,
  );
  await box.check();
  await dialog
    .getByRole("button", { name: t.copyDialogStart, exact: true })
    .click();
  await expect(dialog.getByTestId(`copy-result-${aiServerId}`)).toContainText(
    t.copyDialogQueued,
  );
  await dialog
    .getByRole("button", { name: t.copyDialogClose, exact: true })
    .click();
}

/** The entries below an install dir's .staging (empty when it does not exist). */
function stagingEntries(installDir: string): string[] {
  const dir = path.join(installDir, ".staging");
  return fs.existsSync(dir) ? fs.readdirSync(dir) : [];
}

async function openCopyJobs(): Promise<void> {
  await page.goto("/portal/");
  await page.getByRole("link", { name: t.servers, exact: true }).click();
  const row = page.getByRole("row", { name: new RegExp(AI_SERVER_NAME) });
  await expect(row).toBeVisible();
  await row.getByRole("button", { name: t.serverActionCopyJobs }).click();
  await expect(page.getByText(t.storageJobsActive)).toBeVisible();
}

test.beforeAll(async ({ browser }) => {
  execSync(`go build -o ${STORAGE_AGENT_BIN} .`, {
    cwd: "../../server-agent",
    stdio: "inherit",
    env: { ...process.env, GOCACHE },
  });
  execSync(`go build -o ${INSTALLED_TOOL_BIN} .`, {
    cwd: "e2e-storage/fixtures/installedtool",
    stdio: "inherit",
    env: { ...process.env, GOCACHE },
  });
  workRoot = fs.mkdtempSync(path.join(os.tmpdir(), "op-e2e-storage-"));
  binariesDir = path.join(workRoot, "binaries");
  modelsDir = path.join(workRoot, "models");
  fs.mkdirSync(binariesDir);
  fs.mkdirSync(modelsDir);
  fs.writeFileSync(path.join(workRoot, "server-agent.json"), "{}\n");
  installBinariesDir = path.join(workRoot, "install-binaries");
  installModelsDir = path.join(workRoot, "install-models");
  fs.mkdirSync(installBinariesDir);
  fs.mkdirSync(installModelsDir);
  fs.writeFileSync(
    path.join(workRoot, "ai-agent.json"),
    JSON.stringify({
      install_binaries_dir: installBinariesDir,
      install_models_dir: installModelsDir,
      storage_max_concurrent_transfers: 1,
      // The agent-local opt-in (ADR-024): installed binaries may run. The
      // runtime allowlist stays empty on purpose; the only way the test
      // binary can start is through the install ledger.
      runtime_allow_installed_binaries: true,
      runtime_router_bind: "127.0.0.1",
    }) + "\n",
  );

  const hfFiles: HFFile[] = [
    { path: "weights/model.gguf", content: randomBytes(300 * 1024), lfs: true },
    { path: "config.json", content: Buffer.from('{"e2e":true}\n'), lfs: false },
  ];
  stub = await startHFStub(HF_STUB_PORT, hfFiles);

  page = await (
    await browser.newContext({ baseURL: "http://127.0.0.1:4173" })
  ).newPage();
  await login(page, DEV_EMAIL, DEV_PASSWORD);
  const candidates = await page.request.get(
    "/api/portal/server-admin-group-candidates",
  );
  expect(
    candidates.ok(),
    `admin-group candidates: ${candidates.status()}`,
  ).toBe(true);
  const groups = ((await candidates.json()) as { data: { id: string }[] }).data;
  expect(groups.length).toBeGreaterThan(0);
  const created = await page.request.post("/api/portal/servers", {
    headers: CSRF,
    data: {
      name: SERVER_NAME,
      domain: "127.0.0.1",
      status: "active",
      roles: ["storage"],
      admin_group_ids: [groups[0].id],
      owner_ids: [],
    },
  });
  expect(
    created.ok(),
    `creating the server: ${created.status()} ${await created.text()}`,
  ).toBe(true);
  serverId = ((await created.json()) as { id: string }).id;
  const tok = await page.request.post(
    `/api/portal/servers/${serverId}/agent-token`,
    { headers: CSRF },
  );
  expect(tok.ok(), `agent token: ${tok.status()}`).toBe(true);
  agentToken = ((await tok.json()) as { secret: string }).secret;
  spawnAgent();

  // The copy target: an AI server whose LAN address is the loopback address
  // (and whose domain is 127.0.0.1 like the storage server's), so the gateway
  // finds a plaintext-allowed LAN path: the storage listener is dialed at
  // 127.0.0.1 and the grant's requester address is the target's identity IP,
  // 127.0.0.1 as well.
  const ai = await page.request.post("/api/portal/servers", {
    headers: CSRF,
    data: {
      name: AI_SERVER_NAME,
      domain: "127.0.0.1",
      status: "active",
      roles: ["ai"],
      admin_group_ids: [groups[0].id],
      owner_ids: [],
      lan_address: "127.0.0.1",
    },
  });
  expect(
    ai.ok(),
    `creating the AI server: ${ai.status()} ${await ai.text()}`,
  ).toBe(true);
  aiServerId = ((await ai.json()) as { id: string }).id;
  const aiTok = await page.request.post(
    `/api/portal/servers/${aiServerId}/agent-token`,
    { headers: CSRF },
  );
  expect(aiTok.ok(), `AI agent token: ${aiTok.status()}`).toBe(true);
  aiToken = ((await aiTok.json()) as { secret: string }).secret;
  spawnAIAgent();
});

test.afterAll(async () => {
  await stopAgent();
  await new Promise<void>((resolve) =>
    stub ? stub.server.close(() => resolve()) : resolve(),
  );
  if (workRoot !== "") {
    for (const name of ["agent.log", "ai-agent.log"]) {
      const log = path.join(workRoot, name);
      if (fs.existsSync(log)) {
        console.log(
          `--- last lines of ${name} (${log}) ---\n${fs.readFileSync(log, "utf8").split("\n").slice(-30).join("\n")}`,
        );
      }
    }
    if (process.env.OP_E2E_KEEP_LOGS !== "1")
      fs.rmSync(workRoot, { recursive: true, force: true });
  }
});

// --- Scenarios --------------------------------------------------------------------

test("1 — the catalog shows the storage agent as configured", async () => {
  await openCatalog();
  await expect
    .poll(
      async () => {
        await page
          .getByRole("button", { name: t.storageCatalogRefresh })
          .click();
        return await page.getByText(t.storageCatalogNotConfigured).count();
      },
      { timeout: 60000, intervals: [1000] },
    )
    .toBe(0);
  await expect(page.getByText(t.storageHFTokenYes)).toBeVisible();
  await expect(page.getByText(t.storageCatalogEmpty)).toBeVisible();
});

test("2 — a generated .tar.gz binary is uploaded through the dialog and becomes ready with hashes", async () => {
  await page
    .getByRole("button", { name: t.storageUploadAction, exact: true })
    .click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: t.storageUploadKindBinary }).click();
  await dialog.getByTestId("storage-upload-file-input").setInputFiles({
    name: `${BIN_NAME}-${BIN_VERSION}.tar.gz`,
    mimeType: "application/gzip",
    buffer: makeTarGz(),
  });
  // Name and version are prefilled from the archive's file name.
  await expect(dialog.getByLabel(t.storageUploadName)).toHaveValue(BIN_NAME);
  await expect(dialog.getByLabel(t.storageUploadVersion)).toHaveValue(
    BIN_VERSION,
  );
  await dialog
    .getByRole("button", { name: t.storageUploadStart, exact: true })
    .click();
  await expect(dialog.getByText(t.storageUploadDone)).toBeVisible({
    timeout: 60000,
  });
  await dialog
    .getByRole("button", { name: t.storageUploadClose, exact: true })
    .click();

  await expect
    .poll(
      async () => (await packages()).find((p) => p.name === BIN_NAME)?.state,
      { timeout: 60000, intervals: [1000] },
    )
    .toBe("ready");
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await expect(
    pkgRow(BIN_NAME).getByText(t.storagePackageStateReady),
  ).toBeVisible();
  await page
    .getByRole("button", { name: `${t.storageShowHashes} ${BIN_NAME}` })
    .click();
  const bin = (await packages()).find((p) => p.name === BIN_NAME)!;
  expect(bin.files.length).toBeGreaterThan(0);
  expect(bin.files[0].sha256).toMatch(/^[0-9a-f]{64}$/);
  await expect(page.getByText(bin.files[0].sha256!)).toBeVisible();
  expect(
    fs.existsSync(path.join(binariesDir, BIN_NAME, `${BIN_VERSION}.tar.gz`)),
  ).toBe(true);
});

test("3 — a two-file model is uploaded through the dialog and lands in its category", async () => {
  const weights = randomBytes(1536 * 1024);
  const tokenizer = randomBytes(4096);
  await page
    .getByRole("button", { name: t.storageUploadAction, exact: true })
    .click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: t.storageUploadKindModel }).click();
  await dialog.getByTestId("storage-upload-file-input").setInputFiles([
    {
      name: "model.gguf",
      mimeType: "application/octet-stream",
      buffer: weights,
    },
    { name: "tokenizer.json", mimeType: "application/json", buffer: tokenizer },
  ]);
  await dialog.getByLabel(t.storageUploadName).fill(MODEL_NAME);
  await dialog
    .getByRole("button", { name: t.storageUploadStart, exact: true })
    .click();
  await expect(dialog.getByText(t.storageUploadDone)).toBeVisible({
    timeout: 60000,
  });
  await dialog
    .getByRole("button", { name: t.storageUploadClose, exact: true })
    .click();

  await expect
    .poll(
      async () => (await packages()).find((p) => p.name === MODEL_NAME)?.state,
      { timeout: 60000, intervals: [1000] },
    )
    .toBe("ready");
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await expect(
    pkgRow(MODEL_NAME).getByText(t.storagePackageStateReady),
  ).toBeVisible();
  const pkg = (await packages()).find((p) => p.name === MODEL_NAME)!;
  const byRel = Object.fromEntries(
    pkg.files.map((f) => [f.rel_path, f.sha256]),
  );
  expect(byRel["model.gguf"]).toBe(sha256(weights));
  expect(byRel["tokenizer.json"]).toBe(sha256(tokenizer));
  expect(
    fs
      .readFileSync(path.join(modelsDir, "chat", MODEL_NAME, "model.gguf"))
      .equals(weights),
  ).toBe(true);
});

test("4 — a Hugging Face repository (paginated tree, cross-host LFS redirect with a cut-short download resumed by Range, one non-LFS file) is imported", async () => {
  await page.getByRole("button", { name: t.storageImportHFAction }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel(t.hfRepo).fill(HF_REPO);
  await dialog.getByRole("button", { name: t.hfListFiles }).click();
  const group = dialog.getByRole("group", { name: t.hfFilesHeading });
  await expect(group.getByRole("checkbox")).toHaveCount(2, { timeout: 60000 });
  await expect(
    dialog.getByText(`${HF_REPO}@${HF_COMMIT.slice(0, 12)}`),
  ).toBeVisible();
  for (const f of stub.files) {
    await group
      .getByRole("checkbox", { name: new RegExp(f.path.replace(".", "\\.")) })
      .check();
  }
  await expect(dialog.getByLabel(t.hfName)).toHaveValue(HF_NAME);
  await dialog
    .getByRole("button", { name: t.hfImportStart, exact: true })
    .click();
  await expect(dialog.getByText(t.hfImportDone)).toBeVisible();
  await dialog.getByRole("button", { name: t.hfClose, exact: true }).click();

  await expect
    .poll(
      async () => (await packages()).find((p) => p.name === HF_NAME)?.state,
      { timeout: 90000, intervals: [1000] },
    )
    .toBe("ready");
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await expect(
    pkgRow(HF_NAME).getByText(t.storagePackageStateReady),
  ).toBeVisible();
  for (const f of stub.files) {
    expect(
      fs
        .readFileSync(path.join(modelsDir, "chat", HF_NAME, f.path))
        .equals(f.content),
      f.path,
    ).toBe(true);
  }
  // The LFS file went through the cross-host redirect, the cut-short first
  // download was resumed with a Range request, and the token followed the API
  // and resolve hops but not the host change.
  const lfs = stub.hits.filter((h) => h.path === "cdn:weights/model.gguf");
  expect(stub.hits.some((h) => h.path === "weights/model.gguf")).toBe(true);
  expect(lfs.length).toBeGreaterThanOrEqual(2);
  expect(lfs.some((h) => /^bytes=\d+-$/.test(h.range))).toBe(true);
  expect(lfs.every((h) => h.auth === "")).toBe(true);
  expect(
    stub.hits
      .filter((h) => !h.path.startsWith("cdn:"))
      .every((h) => h.auth === `Bearer ${HF_TOKEN}`),
  ).toBe(true);
});

test("5 — the jobs view lists the finished uploads and the import", async () => {
  await openStorageList();
  await page
    .getByRole("row", { name: new RegExp(SERVER_NAME) })
    .getByRole("button", { name: t.storageActionJobs })
    .click();
  await expect(page.getByText(t.storageJobsNoneActive)).toBeVisible({
    timeout: 30000,
  });
  const history = page.getByRole("table");
  await expect(
    history.getByRole("row", {
      name: new RegExp(
        `${t.storageJobKindHFImport}.*${HF_NAME}.*${t.storageJobStateDone}`,
      ),
    }),
  ).toBeVisible();
  await expect(
    history.getByRole("row", {
      name: new RegExp(
        `${t.storageJobKindUpload}.*${MODEL_NAME}.*${t.storageJobStateDone}`,
      ),
    }),
  ).toBeVisible();
  await expect(
    history.getByRole("row", {
      name: new RegExp(
        `${t.storageJobKindUpload}.*${BIN_NAME}.*${t.storageJobStateDone}`,
      ),
    }),
  ).toBeVisible();
});

test("5a — a .tar.gz binary is copied to the AI agent through the dialog and installed extracted with its exec bit", async () => {
  const bin = await pkgByName(BIN_NAME);
  // The AI agent's telemetry (with its disks) must have arrived: until then
  // the target is refused with copy.space_unknown.
  await expect
    .poll(
      async () =>
        (await copyTargets(bin.id)).find((x) => x.server_id === aiServerId)
          ?.eligible,
      { timeout: 120000, intervals: [1000] },
    )
    .toBe(true);
  await openCatalog();
  await copyThroughDialog(BIN_NAME);
  await expect
    .poll(async () => (await newestJob(BIN_NAME))?.state, {
      timeout: 120000,
      intervals: [1000],
    })
    .toBe("done");
  const dir = path.join(installBinariesDir, BIN_NAME, BIN_VERSION);
  const tool = path.join(dir, "bin", BIN_NAME);
  expect(fs.readFileSync(tool, "utf8")).toBe("#!/bin/sh\necho e2e\n");
  expect(fs.statSync(tool).mode & 0o111, "exec bit kept").not.toBe(0);
  expect(fs.statSync(path.join(dir, "README.txt")).size).toBe(2048);
  expect(stagingEntries(installBinariesDir)).toEqual([]);
});

test("5b — a two-file model is copied to the AI agent and lands in its category, byte for byte", async () => {
  await openCatalog();
  await copyThroughDialog(MODEL_NAME);
  await expect
    .poll(async () => (await newestJob(MODEL_NAME))?.state, {
      timeout: 120000,
      intervals: [1000],
    })
    .toBe("done");
  for (const rel of ["model.gguf", "tokenizer.json"]) {
    const src = fs.readFileSync(path.join(modelsDir, "chat", MODEL_NAME, rel));
    const dst = fs.readFileSync(
      path.join(installModelsDir, "chat", MODEL_NAME, rel),
    );
    expect(dst.equals(src), rel).toBe(true);
  }
  // The server-scope jobs view lists both finished copies.
  await openCopyJobs();
  const history = page.getByRole("table");
  await expect(
    history.getByRole("row", {
      name: new RegExp(
        `${t.storageJobKindCopy}.*${MODEL_NAME}.*${t.storageJobStateDone}`,
      ),
    }),
  ).toBeVisible();
  await expect(
    history.getByRole("row", {
      name: new RegExp(
        `${t.storageJobKindCopy}.*${BIN_NAME}.*${t.storageJobStateDone}`,
      ),
    }),
  ).toBeVisible();
});

test("5c — with the target cap 1 a second copy queues behind a running one; cancelling the running copy leaves no staging and lets the queued one run", async () => {
  // A 16 MiB model: uploaded unlimited, copied at 4 Mbit/s (about 30 s).
  await openCatalog();
  await page
    .getByRole("button", { name: t.storageUploadAction, exact: true })
    .click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: t.storageUploadKindModel }).click();
  await dialog.getByTestId("storage-upload-file-input").setInputFiles({
    name: "big.gguf",
    mimeType: "application/octet-stream",
    buffer: randomBytes(BIG_BYTES),
  });
  await dialog.getByLabel(t.storageUploadName).fill(BIG_NAME);
  await dialog
    .getByRole("button", { name: t.storageUploadStart, exact: true })
    .click();
  await expect(dialog.getByText(t.storageUploadDone)).toBeVisible({
    timeout: 120000,
  });
  await dialog
    .getByRole("button", { name: t.storageUploadClose, exact: true })
    .click();
  await expect
    .poll(
      async () => (await packages()).find((p) => p.name === BIG_NAME)?.state,
      { timeout: 60000, intervals: [1000] },
    )
    .toBe("ready");

  await copyThroughDialog(BIG_NAME);
  await expect
    .poll(
      async () => {
        const j = await newestJob(BIG_NAME);
        return j?.state === "running" ? (j.progress?.phase ?? "") : j?.state;
      },
      { timeout: 60000, intervals: [500] },
    )
    .toBe("transferring");
  const big = (await newestJob(BIG_NAME))!;

  // The second copy (the tiny Hugging Face model) must wait for the first.
  await openCatalog();
  await copyThroughDialog(HF_NAME);
  await expect
    .poll(async () => (await newestJob(HF_NAME))?.state, {
      timeout: 30000,
      intervals: [500],
    })
    .toBe("queued");
  expect((await newestJob(BIG_NAME))?.state).toBe("running");
  await openCopyJobs();
  const hfBox = page.locator('[data-testid^="storage-active-job-"]', {
    hasText: HF_NAME,
  });
  await expect(hfBox).toContainText(t.storageJobStateQueued);
  const bigBox = page.getByTestId(`storage-active-job-${big.id}`);
  await expect(bigBox).toContainText(t.storageJobStateRunning);
  await expect(bigBox).toContainText(t.storageJobPhaseTransferring);

  // Staging exists while it runs; cancel it through the UI.
  await expect
    .poll(
      () => fs.existsSync(path.join(installModelsDir, ".staging", big.id)),
      { timeout: 30000 },
    )
    .toBe(true);
  await bigBox.getByRole("button", { name: t.storageJobsCancel }).click();
  await expect
    .poll(async () => (await newestJob(BIG_NAME))?.state, {
      timeout: 60000,
      intervals: [500],
    })
    .toBe("cancelled");
  await expect
    .poll(
      () => fs.existsSync(path.join(installModelsDir, ".staging", big.id)),
      { timeout: 60000 },
    )
    .toBe(false);
  expect(fs.existsSync(path.join(installModelsDir, "chat", BIG_NAME))).toBe(
    false,
  );

  // The queued copy is next.
  await expect
    .poll(async () => (await newestJob(HF_NAME))?.state, {
      timeout: 120000,
      intervals: [1000],
    })
    .toBe("done");
  for (const f of stub.files) {
    expect(
      fs
        .readFileSync(path.join(installModelsDir, "chat", HF_NAME, f.path))
        .equals(f.content),
      f.path,
    ).toBe(true);
  }
  expect(stagingEntries(installModelsDir)).toEqual([]);
});

test("5d — a stored file replaced on the storage disk (same size, new mtime) fails the copy with copy.source_changed", async () => {
  const file = path.join(modelsDir, "chat", BIG_NAME, "big.gguf");
  const size = fs.statSync(file).size;
  fs.writeFileSync(file, randomBytes(size));
  const later = new Date(Date.now() + 60000);
  fs.utimesSync(file, later, later);
  await openCatalog();
  await copyThroughDialog(BIG_NAME);
  await expect
    .poll(async () => (await newestJob(BIG_NAME))?.state, {
      timeout: 120000,
      intervals: [1000],
    })
    .toBe("failed");
  expect((await newestJob(BIG_NAME))?.error_code).toBe("copy.source_changed");
  await openCopyJobs();
  await expect(
    page.getByRole("table").getByRole("row", {
      name: new RegExp(
        `${t.storageJobKindCopy}.*${BIG_NAME}.*${t.storageJobStateFailed}.*${t.errorCopySourceChanged}`,
      ),
    }),
  ).toBeVisible();
  expect(fs.existsSync(path.join(installModelsDir, "chat", BIG_NAME))).toBe(
    false,
  );
  expect(stagingEntries(installModelsDir)).toEqual([]);
});

test("6 — deleting the uploaded model removes it from the catalog and from disk", async () => {
  await openCatalog();
  await page
    .getByRole("button", { name: `${t.storageDeletePackage} ${MODEL_NAME}` })
    .click();
  await page
    .getByRole("dialog")
    .getByRole("button", { name: t.storageDeletePackage, exact: true })
    .click();
  await expect
    .poll(async () => (await packages()).some((p) => p.name === MODEL_NAME), {
      timeout: 60000,
      intervals: [1000],
    })
    .toBe(false);
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await expect(pkgRow(MODEL_NAME)).toHaveCount(0);
  await expect
    .poll(() => fs.existsSync(path.join(modelsDir, "chat", MODEL_NAME)), {
      timeout: 30000,
    })
    .toBe(false);
  // The other packages are untouched.
  await expect(pkgRow(HF_NAME)).toBeVisible();
});

test("7 — a stored file truncated on disk is reported missing by the next inventory", async () => {
  // The agent rescans the disk at start and every 5 minutes; restarting it
  // after the truncation is what keeps the suite fast.
  await stopProc(agent);
  fs.truncateSync(
    path.join(modelsDir, "chat", HF_NAME, "weights/model.gguf"),
    10,
  );
  spawnAgent();
  await expect
    .poll(
      async () => (await packages()).find((p) => p.name === HF_NAME)?.state,
      { timeout: 120000, intervals: [1000] },
    )
    .toBe("missing");
  await page.getByRole("button", { name: t.storageCatalogRefresh }).click();
  await expect(
    pkgRow(HF_NAME).getByText(t.storagePackageStateMissing),
  ).toBeVisible();
  // The untouched binary stays ready.
  await expect(
    pkgRow(BIN_NAME).getByText(t.storagePackageStateReady),
  ).toBeVisible();
});

// --- The install ledger, the opt-in and deletion ----------------------------------

type InstalledPkg = {
  install_job_id: string;
  kind: string;
  name: string;
  version: string;
  path: string;
  delete_job?: { state: string; error_code?: string };
};

async function installedPackages(): Promise<{
  allow_installed_binaries: boolean;
  packages: InstalledPkg[];
}> {
  const r = await page.request.get(
    `/api/portal/servers/${aiServerId}/installed-packages`,
  );
  if (!r.ok()) return { allow_installed_binaries: false, packages: [] };
  return await r.json();
}

async function installedTool(): Promise<InstalledPkg | undefined> {
  return (await installedPackages()).packages.find((p) => p.name === TOOL_NAME);
}

type ToolStatus = {
  model: string;
  state: string;
  last_error?: { message: string; code?: string };
};

/**
 * The AI server's runtime status for the test model: the first frame of the
 * portal's runtime SSE stream is the full snapshot, which is all this needs.
 */
async function toolStatus(): Promise<ToolStatus | undefined> {
  const cookies = await page.context().cookies(GW);
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), 10000);
  try {
    const resp = await fetch(
      `${GW}/api/portal/servers/${aiServerId}/runtime/events`,
      {
        headers: {
          Cookie: cookies.map((c) => `${c.name}=${c.value}`).join("; "),
          ...CSRF,
          Accept: "text/event-stream",
        },
        signal: controller.signal,
      },
    );
    if (!resp.ok || !resp.body) return undefined;
    const reader = resp.body.getReader();
    const decoder = new TextDecoder();
    let buffered = "";
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return undefined;
      buffered += decoder.decode(value, { stream: true });
      for (const line of buffered.split("\n")) {
        if (!line.startsWith("data:")) continue;
        try {
          const frame = JSON.parse(line.slice(5).trim()) as {
            runtimes: ToolStatus[];
          };
          return frame.runtimes.find((r) => r.model === TOOL_MODEL);
        } catch {
          // a frame still being received: read on
        }
      }
    }
  } catch {
    return undefined;
  } finally {
    clearTimeout(timer);
    controller.abort();
  }
}

async function startTool(): Promise<{ status: number; body: string }> {
  const r = await page.request.post(
    `/api/portal/mappings/${toolMapping}/runtime/start`,
    { headers: CSRF, timeout: 120000, failOnStatusCode: false },
  );
  return { status: r.status(), body: await r.text() };
}

async function stopTool(): Promise<void> {
  const r = await page.request.post(
    `/api/portal/mappings/${toolMapping}/runtime/stop`,
    { headers: CSRF, data: { instance: 0 }, failOnStatusCode: false },
  );
  expect(r.ok(), `stopping: ${r.status()} ${await r.text()}`).toBe(true);
  await expect
    .poll(async () => (await toolStatus())?.state, {
      timeout: 60000,
      intervals: [500],
    })
    .toBe("stopped");
}

/** The AI server's "Kopien und Installationen" sub-view (installed packages above the jobs). */
async function openInstalledPackages(): Promise<void> {
  await page.goto("/portal/");
  await page.getByRole("link", { name: t.servers, exact: true }).click();
  const row = page.getByRole("row", { name: new RegExp(AI_SERVER_NAME) });
  await expect(row).toBeVisible();
  await row.getByRole("button", { name: t.serverActionCopyJobs }).click();
  await expect(
    page.getByRole("heading", { name: t.installedPackagesTitle }),
  ).toBeVisible();
}

test("8 — a runnable binary package is uploaded, copied to the AI agent and listed as installed with its absolute path", async () => {
  // The explicit waits below add up to 390 s in the worst case (upload 60,
  // catalog 60, copy dialog 30, copy job 120, telemetry 120), past the
  // suite's 300 s per-test budget; a typical run takes about ten seconds.
  // Room for the default expect waits too, so a slow run fails on the poll
  // that is slow, not on the test timeout.
  test.setTimeout(480000);
  await openCatalog();
  await page
    .getByRole("button", { name: t.storageUploadAction, exact: true })
    .click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: t.storageUploadKindBinary }).click();
  await dialog.getByTestId("storage-upload-file-input").setInputFiles({
    name: `${TOOL_NAME}-${TOOL_VERSION}.tar.gz`,
    mimeType: "application/gzip",
    buffer: makeToolTarGz(fs.readFileSync(INSTALLED_TOOL_BIN)),
  });
  await expect(dialog.getByLabel(t.storageUploadName)).toHaveValue(TOOL_NAME);
  await dialog
    .getByRole("button", { name: t.storageUploadStart, exact: true })
    .click();
  await expect(dialog.getByText(t.storageUploadDone)).toBeVisible({
    timeout: 60000,
  });
  await dialog
    .getByRole("button", { name: t.storageUploadClose, exact: true })
    .click();
  await expect
    .poll(
      async () => (await packages()).find((p) => p.name === TOOL_NAME)?.state,
      { timeout: 60000, intervals: [1000] },
    )
    .toBe("ready");

  await copyThroughDialog(TOOL_NAME);
  await expect
    .poll(async () => (await newestJob(TOOL_NAME))?.state, {
      timeout: 120000,
      intervals: [1000],
    })
    .toBe("done");

  // The ledger entry reaches the gateway with the agent's next telemetry
  // sample and is listed with the absolute path of the installed package.
  await expect
    .poll(async () => (await installedTool())?.path ?? "", {
      timeout: 120000,
      intervals: [1000],
    })
    .not.toBe("");
  const pkg = (await installedTool())!;
  const dir = path.join(installBinariesDir, TOOL_NAME, TOOL_VERSION);
  expect(path.isAbsolute(pkg.path)).toBe(true);
  expect([dir, path.join(dir, "bin", TOOL_NAME)]).toContain(pkg.path);
  expect(pkg.kind).toBe("binary");
  expect(pkg.version).toBe(TOOL_VERSION);
  toolBinary = path.join(dir, "bin", TOOL_NAME);
  expect(fs.statSync(toolBinary).mode & 0o111, "exec bit kept").not.toBe(0);
  expect((await installedPackages()).allow_installed_binaries).toBe(true);

  await openInstalledPackages();
  const row = page.getByTestId(`installed-${pkg.install_job_id}`);
  await expect(row).toBeVisible();
  await expect(row).toContainText(TOOL_NAME);
  await expect(row).toContainText(pkg.path);
  // Opt-in is on, so the "enable it first" banner is absent.
  await expect(page.getByText(t.installedPackagesOptInBanner)).toHaveCount(0);
});

test("9 — a runtime spec on the installed path runs under the opt-in with an empty allowlist and reaches running", async () => {
  // The model hangs off a server_agent application whose port is the agent's
  // router port; the spec's binary is the ledger's path.
  const app = await page.request.post(
    `/api/portal/servers/${aiServerId}/applications`,
    {
      headers: CSRF,
      data: {
        type: "server_agent",
        port: AI_ROUTER_PORT,
        scheme: "http",
        health_check_path: "/v1/health",
      },
    },
  );
  expect(
    app.ok(),
    `creating the application: ${app.status()} ${await app.text()}`,
  ).toBe(true);
  const appId = ((await app.json()) as { id: string }).id;
  const mapping = await page.request.post(
    `/api/portal/applications/${appId}/mappings`,
    {
      headers: CSRF,
      data: { gateway_model_name: TOOL_MODEL, app_model_name: TOOL_MODEL },
    },
  );
  expect(
    mapping.ok(),
    `creating the mapping: ${mapping.status()} ${await mapping.text()}`,
  ).toBe(true);
  toolMapping = ((await mapping.json()) as { id: string }).id;
  const spec = await page.request.put(
    `/api/portal/mappings/${toolMapping}/runtime-spec`,
    {
      headers: CSRF,
      data: {
        enabled: true,
        binary: toolBinary,
        args: ["-port", "${PORT}"],
        work_dir: path.dirname(toolBinary),
        listen_port: 0,
        idle_timeout_seconds: 0,
        admission_wait_timeout_seconds: 30,
      },
    },
  );
  expect(
    spec.ok(),
    `saving the runtime spec: ${spec.status()} ${await spec.text()}`,
  ).toBe(true);

  // The spec reaches the agent with its next poll; a start before that is
  // answered model_not_managed, so retry the start until it is accepted.
  await expect
    .poll(
      async () => {
        const r = await startTool();
        return r.status === 200 || r.status === 202;
      },
      { timeout: 120000, intervals: [2000] },
    )
    .toBe(true);
  await expect
    .poll(async () => (await toolStatus())?.state, {
      timeout: 60000,
      intervals: [500],
    })
    .toBe("running");
});

test("10 — copying the same package again is refused as already present and creates no job", async () => {
  const pkg = await pkgByName(TOOL_NAME);
  const jobsBefore = (await aiJobs()).filter(
    (j) => j.package?.name === TOOL_NAME,
  ).length;
  expect(jobsBefore).toBeGreaterThan(0);

  const targets = await copyTargets(pkg.id);
  const target = targets.find((x) => x.server_id === aiServerId);
  expect(target?.eligible).toBe(false);
  expect(target?.reason).toBe("copy.already_present");

  // The dialog shows the AI server unselectable with the German reason.
  await openCatalog();
  await page
    .getByRole("button", { name: `${t.storageCopyAction} ${TOOL_NAME}` })
    .click();
  const dialog = page.getByRole("dialog");
  const box = dialog.getByTestId(`copy-target-${aiServerId}`);
  await expect(box).toContainText(t.errorCopyAlreadyPresent);
  await expect(box).toContainText("bereits vorhanden");
  await expect(
    dialog.getByRole("checkbox", { name: AI_SERVER_NAME }),
  ).toBeDisabled();
  await dialog
    .getByRole("button", { name: t.copyDialogCancel, exact: true })
    .click();

  // A direct request is refused the same way, with no job created.
  const r = await page.request.post(
    `/api/portal/storage-servers/${serverId}/packages/${pkg.id}/copies`,
    { headers: CSRF, data: { target_server_ids: [aiServerId] } },
  );
  expect(r.ok(), `copies: ${r.status()}`).toBe(true);
  const results = (
    (await r.json()) as {
      data: { target_server_id: string; error_code?: string; job?: unknown }[];
    }
  ).data;
  expect(results).toHaveLength(1);
  expect(results[0].error_code).toBe("copy.already_present");
  expect(results[0].job).toBeUndefined();
  expect(
    (await aiJobs()).filter((j) => j.package?.name === TOOL_NAME).length,
  ).toBe(jobsBefore);
});

test("11 — deleting the installed package while its binary runs shows the in-use message and keeps the files", async () => {
  expect((await toolStatus())?.state).toBe("running");
  await openInstalledPackages();
  const pkg = (await installedTool())!;
  const row = page.getByTestId(`installed-${pkg.install_job_id}`);
  await row
    .getByRole("button", {
      name: new RegExp(`${t.installedPackagesDelete}: .*${TOOL_NAME}`),
    })
    .click();
  await page
    .getByRole("dialog")
    .getByRole("button", { name: t.installedPackagesDelete, exact: true })
    .click();
  await expect(row).toContainText(t.errorInstallPackageInUse, {
    timeout: 60000,
  });
  await expect(row).toContainText(t.installedPackagesDeleteFailed);
  expect(fs.existsSync(toolBinary)).toBe(true);
  expect((await toolStatus())?.state).toBe("running");
});

test("12 — a file of the installed package changed on disk refuses the next start as not permitted, naming the setting", async () => {
  await stopTool();
  const original = fs.readFileSync(toolBinary);
  const mode = fs.statSync(toolBinary).mode;
  // Still a regular, executable file: only its content differs from the ledger.
  fs.writeFileSync(toolBinary, Buffer.concat([original, Buffer.from("x")]));
  fs.chmodSync(toolBinary, mode);
  try {
    const r = await startTool();
    expect(r.status, r.body).toBe(502);
    expect(r.body).toContain("runtime.not_permitted");
    // The start answer itself names no path either.
    expect(r.body).not.toContain(installBinariesDir);
    expect(r.body).not.toContain(workRoot);
    expect(r.body).not.toContain(toolBinary);
    await expect
      .poll(async () => (await toolStatus())?.state, {
        timeout: 60000,
        intervals: [500],
      })
      .toBe("not_permitted");
    const message = (await toolStatus())?.last_error?.message ?? "";
    expect(message).toContain("runtime_allow_installed_binaries");
    // The refusal names the setting and the reason class, never a path.
    expect(message).not.toContain(installBinariesDir);
    expect(message).not.toContain(workRoot);
    expect(message).not.toContain(TOOL_NAME);
  } finally {
    fs.writeFileSync(toolBinary, original);
    fs.chmodSync(toolBinary, mode);
  }
});

test("13 — after the stop the installed package is deleted through the ledger and its package directory is gone", async () => {
  const dir = path.join(installBinariesDir, TOOL_NAME);
  expect(fs.existsSync(dir)).toBe(true);
  await openInstalledPackages();
  const pkg = (await installedTool())!;
  const row = page.getByTestId(`installed-${pkg.install_job_id}`);
  await row
    .getByRole("button", {
      name: new RegExp(`${t.installedPackagesDelete}: .*${TOOL_NAME}`),
    })
    .click();
  await page
    .getByRole("dialog")
    .getByRole("button", { name: t.installedPackagesDelete, exact: true })
    .click();
  // The files go first; the row vanishes with the agent's next telemetry
  // sample, so the wait is generous.
  await expect
    .poll(() => fs.existsSync(path.join(dir, TOOL_VERSION)), {
      timeout: 120000,
      intervals: [500],
    })
    .toBe(false);
  await expect
    .poll(async () => await installedTool(), {
      timeout: 180000,
      intervals: [1000],
    })
    .toBeUndefined();
  await expect(row).toHaveCount(0, { timeout: 60000 });
  // The package directory (name/version) goes; the name directory above it
  // is not part of the package and may stay, but only empty.
  expect(fs.existsSync(path.join(dir, TOOL_VERSION))).toBe(false);
  expect(fs.existsSync(dir) ? fs.readdirSync(dir) : []).toEqual([]);
  // The other installed package (the shell-script one) is untouched.
  expect(
    fs.existsSync(path.join(installBinariesDir, BIN_NAME, BIN_VERSION)),
  ).toBe(true);
});
