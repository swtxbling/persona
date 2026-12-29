import { createHash } from "node:crypto";
import { mkdir, readFile, stat } from "node:fs/promises";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo, Socket } from "node:net";
import { dirname, extname, normalize, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { test as base, expect, type Page } from "@playwright/test";
import { expectInsideViewport, expectNoHorizontalOverflow } from "./fixtures/assertions";

const DIST_DIR = resolve(dirname(fileURLToPath(import.meta.url)), "../../dist");
const WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11";
const WAIT_TIMEOUT_MS = 10_000;

const AT = "2026-11-28T08:00:00Z";

const MACHINE = { id: "demo", name: "Demo Mac", online: true, os: "darwin", host: "herdr" } as const;
const MAIN_ID = "main-chat";

const MIME_TYPES: Readonly<Record<string, string>> = {
  ".css": "text/css; charset=utf-8",
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".png": "image/png",
  ".svg": "image/svg+xml",
  ".txt": "text/plain; charset=utf-8",
  ".wasm": "application/wasm",
  ".webmanifest": "application/manifest+json; charset=utf-8",
  ".webp": "image/webp",
  ".woff2": "font/woff2",
  ".zip": "application/zip",
};

const VARIANTS = [
  { label: "1440x900 light", theme: "light", viewport: { width: 1440, height: 900 } },
  { label: "1440x900 dark", theme: "dark", viewport: { width: 1440, height: 900 } },
  { label: "390x844 light", theme: "light", viewport: { width: 390, height: 844 } },
  { label: "390x844 dark", theme: "dark", viewport: { width: 390, height: 844 } },
] as const;

type Variant = (typeof VARIANTS)[number];

interface ManagedGate {
  readonly label: string;
  readonly promise: Promise<void>;
  resolve: () => void;
  wait: (timeoutMs?: number) => Promise<void>;
}

function waitWithTimeout<T>(promise: Promise<T>, label: string, timeoutMs = WAIT_TIMEOUT_MS): Promise<T> {
  return new Promise<T>((resolveWait, rejectWait) => {
    let settled = false;
    const timer = setTimeout(() => {
      if (settled) return;
      settled = true;
      rejectWait(new Error(`Timed out after ${timeoutMs}ms waiting for ${label}`));
    }, timeoutMs);
    timer.unref?.();
    promise.then(
      (value) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        resolveWait(value);
      },
      (err) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        rejectWait(err);
      },
    );
  });
}

interface ApiRequestContext {
  req: IncomingMessage;
  res: ServerResponse;
  method: string;
  apiPath: string;
  search: string;
  body: unknown;
}

type ApiHandler = (ctx: ApiRequestContext) => Promise<boolean> | boolean;

interface LocalHubOptions {
  sessions?: Record<string, unknown>[];
  interactions?: Record<string, unknown>[];
  handleApi?: ApiHandler;
}

interface LocalHub {
  baseURL: string;
  setSessions: (sessions: Record<string, unknown>[]) => void;
  setInteractions: (interactions: Record<string, unknown>[]) => void;
  broadcast: (message: Record<string, unknown>) => void;
  onlineEpoch: () => number;
  waitForOnline: (afterEpoch?: number, timeoutMs?: number) => Promise<number>;
  assertHealthy: () => void;
  close: () => Promise<void>;
}

interface HubRig {
  startHub: (options?: LocalHubOptions) => Promise<LocalHub>;
  createGate: (label: string) => ManagedGate;
  releaseAllGates: () => void;
  assertAllHealthy: () => void;
}

const test = base.extend<{ hubRig: HubRig }>({
  hubRig: async ({}, use, testInfo) => {
    const hubs: LocalHub[] = [];
    const gateReleases: Array<() => void> = [];

    const rig: HubRig = {
      async startHub(options = {}) {
        const hub = await startLocalHub(options);
        hubs.push(hub);
        return hub;
      },
      createGate(label: string) {
        let resolved = false;
        let resolvePromise!: () => void;
        const promise = new Promise<void>((res) => {
          resolvePromise = res;
        });
        const resolveGate = () => {
          if (resolved) return;
          resolved = true;
          resolvePromise();
        };
        gateReleases.push(resolveGate);
        return {
          label,
          promise,
          resolve: resolveGate,
          wait: (timeoutMs = WAIT_TIMEOUT_MS) => waitWithTimeout(promise, label, timeoutMs),
        };
      },
      releaseAllGates() {
        for (const release of gateReleases) release();
      },
      assertAllHealthy() {
        for (const hub of hubs) hub.assertHealthy();
      },
    };

    try {
      await use(rig);
    } finally {
      rig.releaseAllGates();
      await Promise.allSettled(hubs.map((hub) => hub.close()));
      if (testInfo.status === testInfo.expectedStatus) {
        rig.assertAllHealthy();
      }
    }
  },
});

function makeMainSession(): Record<string, unknown> {
  return {
    machine_id: MACHINE.id,
    session_id: MAIN_ID,
    title: "Persona",
    state: "idle",
    status: "idle",
    cwd: "/demo",
    updated_at: AT,
    started_by_persona: true,
    assistant: true,
    capabilities: { send: true, interrupt: true, approve: true },
  };
}

function encodeWsFrame(opcode: number, payload: Buffer): Buffer {
  const len = payload.length;
  let header: Buffer;
  if (len < 126) {
    header = Buffer.from([0x80 | opcode, len]);
  } else if (len < 65536) {
    header = Buffer.alloc(4);
    header[0] = 0x80 | opcode;
    header[1] = 126;
    header.writeUInt16BE(len, 2);
  } else {
    header = Buffer.alloc(10);
    header[0] = 0x80 | opcode;
    header[1] = 127;
    header.writeBigUInt64BE(BigInt(len), 2);
  }
  return Buffer.concat([header, payload]);
}

function sendWsJson(socket: Socket, payload: Record<string, unknown>): void {
  if (socket.destroyed || !socket.writable) return;
  socket.write(encodeWsFrame(0x1, Buffer.from(JSON.stringify(payload), "utf8")));
}

function sendJson(
  res: ServerResponse,
  status: number,
  body: unknown,
  extraHeaders: Record<string, string> = {},
): void {
  if (res.writableEnded || res.destroyed) return;
  const payload = Buffer.from(JSON.stringify(body), "utf8");
  res.writeHead(status, {
    "Content-Type": "application/json; charset=utf-8",
    "Content-Length": String(payload.length),
    "Cache-Control": "no-store",
    Connection: "close",
    ...extraHeaders,
  });
  res.end(payload);
}

async function readJsonBody(req: IncomingMessage): Promise<unknown> {
  const chunks: Buffer[] = [];
  for await (const chunk of req) {
    chunks.push(typeof chunk === "string" ? Buffer.from(chunk) : chunk);
  }
  if (chunks.length === 0) return undefined;
  const text = Buffer.concat(chunks).toString("utf8").trim();
  if (!text) return undefined;
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

async function serveDistAsset(pathname: string, res: ServerResponse): Promise<void> {
  const safeRelative = normalize(decodeURIComponent(pathname)).replace(/^(\.\.(\/|\\|$))+/, "").replace(/^\/+/, "");
  const candidate = resolve(DIST_DIR, safeRelative || "index.html");
  const insideDist = candidate === DIST_DIR || candidate.startsWith(`${DIST_DIR}/`);
  let filePath = insideDist ? candidate : resolve(DIST_DIR, "index.html");
  try {
    const info = await stat(filePath);
    if (!info.isFile()) filePath = resolve(DIST_DIR, "index.html");
  } catch {
    filePath = resolve(DIST_DIR, "index.html");
  }
  const content = await readFile(filePath);
  const contentType = MIME_TYPES[extname(filePath).toLowerCase()] ?? "application/octet-stream";
  if (res.writableEnded || res.destroyed) return;
  res.writeHead(200, {
    "Content-Type": contentType,
    "Content-Length": String(content.length),
    "Cache-Control": "no-store",
  });
  res.end(content);
}

const DISCONNECT_ERROR_CODES = new Set([
  "ECONNRESET",
  "EPIPE",
  "ERR_STREAM_PREMATURE_CLOSE",
  "ERR_HTTP_REQUEST_TIMEOUT",
  "ABORT_ERR",
]);

function isSocketDisconnectError(err: unknown, socket: Socket, closing: boolean): boolean {
  if (closing || socket.destroyed) return true;
  if (err && typeof err === "object" && "code" in err) {
    const code = String((err as NodeJS.ErrnoException).code ?? "");
    if (DISCONNECT_ERROR_CODES.has(code)) return true;
  }
  return err instanceof Error && /aborted|premature close/i.test(err.message);
}

function isConnectionAbortError(err: unknown, req: IncomingMessage, res: ServerResponse, closing: boolean): boolean {
  if (closing || req.destroyed || res.destroyed) return true;
  if (err && typeof err === "object" && "code" in err) {
    const code = String((err as NodeJS.ErrnoException).code ?? "");
    if (DISCONNECT_ERROR_CODES.has(code)) return true;
  }
  return err instanceof Error && /aborted|premature close/i.test(err.message);
}

async function startLocalHub(options: LocalHubOptions = {}): Promise<LocalHub> {
  let sessions = options.sessions ? [...options.sessions] : [makeMainSession()];
  let interactions = options.interactions ? [...options.interactions] : [];
  const sockets = new Set<Socket>();
  const wsClients = new Set<Socket>();
  const onlineWaiters: Array<{ targetEpoch: number; resolve: (epoch: number) => void }> = [];
  const hubErrors: string[] = [];
  let closing = false;
  let wsUpgradedCount = 0;
  let onlineEpoch = 0;

  const advanceOnlineEpoch = () => {
    if (wsUpgradedCount <= 0) return;
    onlineEpoch += 1;
    for (let i = onlineWaiters.length - 1; i >= 0; i--) {
      const waiter = onlineWaiters[i];
      if (onlineEpoch > waiter.targetEpoch) {
        onlineWaiters.splice(i, 1);
        waiter.resolve(onlineEpoch);
      }
    }
  };

  const handleHttpRequest = async (req: IncomingMessage, res: ServerResponse): Promise<void> => {
    const reqUrl = new URL(req.url ?? "/", "http://127.0.0.1");
    if (!reqUrl.pathname.startsWith("/api/v1/")) {
      await serveDistAsset(reqUrl.pathname, res);
      return;
    }

    const method = req.method ?? "GET";
    const apiPath = reqUrl.pathname.slice("/api/v1".length);
    const body = method === "GET" || method === "HEAD" ? undefined : await readJsonBody(req);
    if (options.handleApi) {
      const handled = await options.handleApi({ req, res, method, apiPath, search: reqUrl.search, body });
      if (handled) return;
    }

    if (method !== "GET") {
      sendJson(res, 200, { ok: true });
      return;
    }

    if (apiPath === "/machines") {
      sendJson(res, 200, { machines: [MACHINE] });
    } else if (apiPath === "/sessions") {
      sendJson(res, 200, { sessions });
    } else if (apiPath === "/interactions") {
      sendJson(res, 200, { interactions });
      advanceOnlineEpoch();
    } else if (apiPath === "/mutes") {
      sendJson(res, 200, { spaces: [], sessions: [], allowed: [] });
    } else if (apiPath === "/pins") {
      sendJson(res, 200, {});
    } else if (apiPath === "/assistant") {
      sendJson(res, 200, {
        machine_id: MACHINE.id,
        main: MAIN_ID,
        manager: "assistant",
        conversations: [makeMainSession()],
        tasks: [],
        memory: [],
      });
    } else if (apiPath === "/managers") {
      sendJson(res, 200, {
        default: "assistant",
        managers: [{ id: "assistant", name: "Persona", online: true, default: true, builtin: true }],
      });
    } else if (apiPath === "/todos") {
      sendJson(res, 200, { todos: [] });
    } else if (apiPath === "/extensions") {
      sendJson(res, 200, { extensions: [] });
    } else if (apiPath === "/extensions/ui") {
      sendJson(res, 200, { slots: [] });
    } else if (apiPath === "/mail/accounts") {
      sendJson(res, 200, { accounts: [{ id: "acc1", email: "me@example.com" }] });
    } else if (apiPath === "/weekly-review/settings") {
      sendJson(res, 200, {
        enabled: false,
        weekday: 5,
        time: "17:00",
        call: "ring",
        sources: { todos: true, assistant: true, conversations: true, agents: true, chats: true, knowledge: true },
      });
    } else if (apiPath.startsWith("/inbox/done/days")) {
      sendJson(res, 200, { days: [] });
    } else if (apiPath.startsWith("/inbox")) {
      sendJson(res, 200, { items: [] });
    } else if (apiPath === `/machines/${MACHINE.id}/claude-dirs`) {
      sendJson(res, 200, { dirs: [], blocked: [], home: "/demo", live: false });
    } else if (apiPath === `/machines/${MACHINE.id}/metrics`) {
      sendJson(res, 200, { metrics: { points: [] } });
    } else if (apiPath === "/metrics") {
      sendJson(res, 200, { machines: [] });
    } else if (apiPath === "/usage/days") {
      sendJson(res, 200, { usage: { days: [] } });
    } else if (apiPath === "/usage/day") {
      sendJson(res, 200, { usage: { hours: [], points: [] } });
    } else if (apiPath.startsWith("/model-config/purposes/")) {
      const id = decodeURIComponent(apiPath.slice("/model-config/purposes/".length));
      sendJson(res, 200, { purpose: { id, name: id, group: "assistant", kind: "api" }, providers: [] });
    } else if (apiPath.startsWith("/devices/") && apiPath.endsWith("/prefs")) {
      sendJson(res, 200, { input: true, done: "long" });
    } else if (apiPath === "/assistant/tasks") {
      sendJson(res, 200, { tasks: [] });
    } else if (apiPath === "/assistant/runs") {
      sendJson(res, 200, { runs: [] });
    } else if (apiPath === "/assistant/watches") {
      sendJson(res, 200, { watches: [], counts: { active: 0, paused: 0, completed: 0, total: 0 } });
    } else if (apiPath.endsWith("/feed")) {
      sendJson(res, 200, { items: [], plans: {}, task_cards: [] });
    } else if (apiPath.endsWith("/items")) {
      sendJson(res, 200, {
        items: [
          { id: "u1", seq: 1, role: "user", kind: "text", text: "Please review this update.", ts: AT },
          { id: "a1", seq: 2, role: "assistant", kind: "text", text: "Waiting for your review.", ts: AT },
        ],
        has_more: false,
      });
    } else if (apiPath.startsWith(`/sessions/${MACHINE.id}/`)) {
      const sid = decodeURIComponent(apiPath.slice(`/sessions/${MACHINE.id}/`.length));
      const matched = sessions.find((s) => s.session_id === sid) ?? makeMainSession();
      sendJson(res, 200, { session: matched });
    } else {
      sendJson(res, 200, {});
    }
  };

  const server: Server = createServer((req, res) => {
    const recordUnexpectedStreamError = (err: Error) => {
      if (isConnectionAbortError(err, req, res, closing)) return;
      hubErrors.push(`stream ${req.method ?? "GET"} ${req.url ?? "/"}: ${err.stack ?? err.message}`);
    };
    req.on("error", recordUnexpectedStreamError);
    res.on("error", recordUnexpectedStreamError);

    void handleHttpRequest(req, res).catch((err) => {
      if (isConnectionAbortError(err, req, res, closing)) return;
      const detail = err instanceof Error ? err.stack ?? err.message : String(err);
      hubErrors.push(`handler ${req.method ?? "GET"} ${req.url ?? "/"}: ${detail}`);
      if (!res.headersSent && !res.writableEnded && !res.destroyed) {
        res.writeHead(500, { "Content-Type": "text/plain; charset=utf-8", Connection: "close" });
        res.end("Local test hub error");
      } else if (!res.destroyed) {
        res.destroy();
      }
    });
  });

  const recordHubError = (contextLabel: string, err: unknown) => {
    const detail = err instanceof Error ? err.stack ?? err.message : String(err);
    hubErrors.push(`${contextLabel}: ${detail}`);
  };

  server.on("connection", (socket) => {
    sockets.add(socket);
    socket.on("close", () => sockets.delete(socket));
    socket.on("error", (err) => {
      if (isSocketDisconnectError(err, socket, closing)) return;
      recordHubError("tcp socket", err);
    });
  });

  server.on("upgrade", (req, socket: Socket) => {
    const wsPath = req.url ?? "/";
    try {
      const reqUrl = new URL(wsPath, "http://127.0.0.1");
      const wsKey = req.headers["sec-websocket-key"];
      if (!reqUrl.pathname.startsWith("/api/v1/ws") || typeof wsKey !== "string") {
        socket.write("HTTP/1.1 404 Not Found\r\nConnection: close\r\n\r\n");
        socket.destroy();
        return;
      }
      const accept = createHash("sha1").update(wsKey + WS_GUID).digest("base64");
      const rawProtocols = req.headers["sec-websocket-protocol"];
      const selectedProtocol = typeof rawProtocols === "string"
        ? rawProtocols.split(",").map((entry) => entry.trim()).find(Boolean)
        : undefined;
      socket.write(
        [
          "HTTP/1.1 101 Switching Protocols",
          "Upgrade: websocket",
          "Connection: Upgrade",
          `Sec-WebSocket-Accept: ${accept}`,
          ...(selectedProtocol ? [`Sec-WebSocket-Protocol: ${selectedProtocol}`] : []),
          "",
          "",
        ].join("\r\n"),
      );

      wsClients.add(socket);
      sockets.add(socket);
      wsUpgradedCount += 1;

      const cleanup = () => {
        wsClients.delete(socket);
        sockets.delete(socket);
      };

      let rx = Buffer.alloc(0);
      socket.on("data", (chunk) => {
        try {
          rx = Buffer.concat([rx, chunk]);
          while (rx.length >= 2) {
            const opcode = rx[0] & 0x0f;
            const masked = (rx[1] & 0x80) !== 0;
            let payloadLen = rx[1] & 0x7f;
            let offset = 2;
            if (payloadLen === 126) {
              if (rx.length < 4) return;
              payloadLen = rx.readUInt16BE(2);
              offset = 4;
            } else if (payloadLen === 127) {
              if (rx.length < 10) return;
              payloadLen = Number(rx.readBigUInt64BE(2));
              offset = 10;
            }
            const maskOffset = offset;
            if (masked) offset += 4;
            if (rx.length < offset + payloadLen) return;
            const payload = Buffer.from(rx.subarray(offset, offset + payloadLen));
            if (masked) {
              const mask = rx.subarray(maskOffset, maskOffset + 4);
              for (let i = 0; i < payload.length; i++) payload[i] ^= mask[i % 4];
            }
            rx = rx.subarray(offset + payloadLen);

            if (opcode === 0x8) {
              socket.write(encodeWsFrame(0x8, Buffer.alloc(0)));
              socket.end();
              return;
            }
            if (opcode === 0x9) {
              socket.write(encodeWsFrame(0xa, payload));
              continue;
            }
            if (opcode === 0x1) {
              let parsed: Record<string, unknown>;
              try {
                parsed = JSON.parse(payload.toString("utf8")) as Record<string, unknown>;
              } catch (parseErr) {
                recordHubError(`ws frame json parse ${wsPath}`, parseErr);
                continue;
              }
              try {
                if (parsed.type === "app_ping") sendWsJson(socket, { type: "pong" });
              } catch (handleErr) {
                if (!isSocketDisconnectError(handleErr, socket, closing)) {
                  recordHubError(`ws frame handler ${wsPath}`, handleErr);
                }
              }
            }
          }
        } catch (frameErr) {
          if (!isSocketDisconnectError(frameErr, socket, closing)) {
            recordHubError(`ws data callback ${wsPath}`, frameErr);
          }
        }
      });

      socket.on("close", cleanup);
      socket.on("error", (err) => {
        cleanup();
        if (!isSocketDisconnectError(err, socket, closing)) {
          recordHubError(`ws socket ${wsPath}`, err);
        }
      });

      sendWsJson(socket, { type: "hello", server_version: "e2e", hub_name: "Local test hub", features: [] });
    } catch (err) {
      if (!isSocketDisconnectError(err, socket, closing)) {
        recordHubError(`upgrade ${wsPath}`, err);
      }
      if (!socket.destroyed) socket.destroy();
    }
  });

  await new Promise<void>((resolveListen, rejectListen) => {
    server.once("error", rejectListen);
    server.listen(0, "127.0.0.1", () => {
      server.off("error", rejectListen);
      resolveListen();
    });
  });

  const { port } = server.address() as AddressInfo;
  const baseURL = `http://127.0.0.1:${port}`;

  return {
    baseURL,
    setSessions(next) {
      sessions = [...next];
    },
    setInteractions(next) {
      interactions = [...next];
    },
    broadcast(message) {
      for (const client of wsClients) sendWsJson(client, message);
    },
    onlineEpoch() {
      return onlineEpoch;
    },
    waitForOnline(afterEpoch = 0, timeoutMs = WAIT_TIMEOUT_MS) {
      if (onlineEpoch > afterEpoch) return Promise.resolve(onlineEpoch);
      const pending = new Promise<number>((resolveOnline) => {
        onlineWaiters.push({ targetEpoch: afterEpoch, resolve: resolveOnline });
      });
      return waitWithTimeout(pending, `WebSocket upgrade + GET /api/v1/interactions (after epoch ${afterEpoch})`, timeoutMs);
    },
    assertHealthy() {
      expect(hubErrors, "Unexpected local test hub fixture error").toEqual([]);
    },
    async close() {
      closing = true;
      for (const client of wsClients) {
        if (!client.destroyed) client.destroy();
      }
      wsClients.clear();
      for (const socket of sockets) {
        if (!socket.destroyed) socket.destroy();
      }
      sockets.clear();
      await new Promise<void>((resolveClose) => server.close(() => resolveClose()));
    },
  };
}

interface AllowedFailureSpec {
  method: string;
  path: string;
  status?: number;
  networkFailure?: boolean;
  label: string;
  maxConsoleErrors?: number;
}

interface ObservedHttpError {
  method: string;
  path: string;
  status: number;
}

interface ObservedRequestFailure {
  method: string;
  path: string;
  errorText: string;
}

interface ObservedConsoleError {
  text: string;
  url: string;
  lineNumber: number;
  columnNumber: number;
}

interface DiagnosticsGuard {
  expectFailure: (entry: AllowedFailureSpec) => void;
  observedHttpErrors: () => ObservedHttpError[];
  observedRequestFailures: () => ObservedRequestFailure[];
  assertClean: () => void;
}

function attachDiagnostics(page: Page, baseURL: string): DiagnosticsGuard {
  const origin = new URL(baseURL).origin;
  const pageErrors: string[] = [];
  const rawConsoleErrors: ObservedConsoleError[] = [];
  const unexpectedHttpErrors: ObservedHttpError[] = [];
  const unexpectedRequestFailures: ObservedRequestFailure[] = [];
  const observedHttpErrors: ObservedHttpError[] = [];
  const observedRequestFailures: ObservedRequestFailure[] = [];
  const claimedFailureUrlCounts = new Map<string, number>();

  const allowedHttp: Array<{ method: string; path: string; status: number; label: string; matched: boolean }> = [];
  const allowedNetwork: Array<{ method: string; path: string; label: string; count: number; max: number }> = [];

  const claimFailureUrl = (fullUrl: string) => {
    claimedFailureUrlCounts.set(fullUrl, (claimedFailureUrlCounts.get(fullUrl) ?? 0) + 1);
  };

  page.on("pageerror", (err) => {
    pageErrors.push(String(err));
  });

  page.on("response", (response) => {
    const status = response.status();
    if (status < 400) return;
    const url = new URL(response.url());
    if (url.origin !== origin) return;
    const entry: ObservedHttpError = {
      method: response.request().method(),
      path: url.pathname,
      status,
    };
    observedHttpErrors.push(entry);
    const rule = allowedHttp.find((item) => !item.matched && item.method === entry.method && item.path === entry.path && item.status === entry.status);
    if (rule) {
      rule.matched = true;
      claimFailureUrl(url.href);
      return;
    }
    unexpectedHttpErrors.push(entry);
  });

  page.on("requestfailed", (request) => {
    const url = new URL(request.url());
    if (url.origin !== origin) return;
    const errorText = request.failure()?.errorText ?? "unknown";
    // Navigating away from a view cancels in-flight background GETs (AbortController unmount cleanup) and lazy asset loads with net::ERR_ABORTED.
    if (errorText === "net::ERR_ABORTED" && request.method() === "GET") return;
    const entry: ObservedRequestFailure = {
      method: request.method(),
      path: url.pathname,
      errorText,
    };
    observedRequestFailures.push(entry);
    const rule = allowedNetwork.find((item) => item.method === entry.method && item.path === entry.path && item.count < item.max);
    if (rule) {
      rule.count += 1;
      claimFailureUrl(url.href);
      return;
    }
    unexpectedRequestFailures.push(entry);
  });

  page.on("console", (msg) => {
    if (msg.type() !== "error") return;
    const loc = msg.location();
    rawConsoleErrors.push({
      text: msg.text(),
      url: loc.url,
      lineNumber: loc.lineNumber,
      columnNumber: loc.columnNumber,
    });
  });

  return {
    expectFailure(entry) {
      if (entry.status !== undefined) {
        allowedHttp.push({ method: entry.method, path: entry.path, status: entry.status, label: entry.label, matched: false });
      }
      if (entry.networkFailure) {
        const cap = entry.maxConsoleErrors ?? 3;
        allowedNetwork.push({ method: entry.method, path: entry.path, label: entry.label, count: 0, max: cap });
      }
    },
    observedHttpErrors() {
      return [...observedHttpErrors];
    },
    observedRequestFailures() {
      return [...observedRequestFailures];
    },
    assertClean() {
      // Attribute native browser network diagnostics strictly by claimed request URL and zero source coordinates,
      // without depending on Chromium's console message wording; all application console.error calls stay blocked.
      const remainingClaimed = new Map(claimedFailureUrlCounts);
      const unexpectedConsoleErrors: string[] = [];
      for (const entry of rawConsoleErrors) {
        const budget = entry.lineNumber === 0 && entry.columnNumber === 0 ? (remainingClaimed.get(entry.url) ?? 0) : 0;
        if (budget > 0) {
          remainingClaimed.set(entry.url, budget - 1);
          continue;
        }
        unexpectedConsoleErrors.push(`${entry.text} (url=${entry.url || "unknown"}:${entry.lineNumber}:${entry.columnNumber})`);
      }

      expect(pageErrors, "Unexpected pageerror during browser E2E test").toEqual([]);
      expect(unexpectedConsoleErrors, "Unexpected console.error during browser E2E test").toEqual([]);
      expect(unexpectedHttpErrors, "Unexpected HTTP >= 400 responses during browser E2E test").toEqual([]);
      expect(unexpectedRequestFailures, "Unexpected requestfailed events during browser E2E test").toEqual([]);
      const unmetHttp = allowedHttp.filter((item) => !item.matched).map((item) => `${item.label} (${item.method} ${item.path} -> ${item.status})`);
      expect(unmetHttp, "Expected HTTP failure responses were not observed").toEqual([]);
      const unmetNet = allowedNetwork.filter((item) => item.count === 0).map((item) => `${item.label} (${item.method} ${item.path})`);
      expect(unmetNet, "Expected requestfailed network events were not observed").toEqual([]);
    },
  };
}

async function preparePage(
  page: Page,
  variant: Variant,
  extraStorage: Record<string, string> = {},
): Promise<void> {
  await page.setViewportSize({ ...variant.viewport });
  await page.emulateMedia({ colorScheme: variant.theme, reducedMotion: "reduce" });
  await page.addInitScript(
    ({ themeArg, storageArg }) => {
      if (window.origin === "null") return;
      localStorage.setItem("persona.token", "local-e2e-token");
      localStorage.setItem("persona.language", "en");
      localStorage.setItem("persona.theme", themeArg);
      localStorage.removeItem("persona.surface-style");
      for (const [key, value] of Object.entries(storageArg)) {
        localStorage.setItem(key, value);
      }
      delete (window as { personaDesktop?: unknown }).personaDesktop;
    },
    { themeArg: variant.theme, storageArg: extraStorage },
  );
}

async function gotoApp(page: Page, hub: LocalHub, path: string, theme: "light" | "dark"): Promise<void> {
  await page.goto(new URL(path, hub.baseURL).href);
  await page.locator("[data-app-shell] > main").locator("header, [data-settings-v2]").first().waitFor({ state: "visible" });
  await page.evaluate(() => document.fonts.ready);
  await expect
    .poll(() => page.locator("html").evaluate((el) => el.classList.contains("dark")))
    .toBe(theme === "dark");
}

async function waitNextPaint(page: Page): Promise<void> {
  await page.evaluate(
    () => new Promise<void>((resolveFrame) => requestAnimationFrame(() => requestAnimationFrame(() => resolveFrame()))),
  );
}

const SAMPLE_TASK = {
  id: "task-morning-brief",
  title: "Morning brief",
  prompt: "Summarize today's open priorities",
  repeat: "daily",
  time: "09:00",
  enabled: true,
};



const SHOTS_DIR = "/tmp/todo_web_routine_fencing/shots";

type Latch = { promise: Promise<void>; resolve: () => void };

function makeLatch(): Latch {
  let resolve!: () => void;
  const promise = new Promise<void>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

function variantSlug(variant: Variant): string {
  return variant.label.replace(/\s+/g, "-");
}

test.describe("routine editor draft fencing", () => {
  for (const variant of VARIANTS) {
    test(`${variant.label}: edits during save and Run now are fenced and preserved`, async ({ page, hubRig }) => {
      await mkdir(SHOTS_DIR, { recursive: true });
      const slug = variantSlug(variant);
      const current = { ...SAMPLE_TASK } as Record<string, unknown>;
      const putBodies: Record<string, unknown>[] = [];
      let runCalls = 0;
      let pendingPut: { arrived: Latch; release: Latch } | null = null;
      let pendingRun: { arrived: Latch; release: Latch } | null = null;

      const hub = await hubRig.startHub({
        handleApi: async ({ res, method, apiPath, body }) => {
          if (method === "GET" && apiPath === "/assistant/tasks") {
            sendJson(res, 200, { tasks: [current] });
            return true;
          }
          if (method === "GET" && apiPath === "/assistant/runs") {
            sendJson(res, 200, { runs: [] });
            return true;
          }
          if (method === "PUT" && apiPath === `/assistant/tasks/${SAMPLE_TASK.id}`) {
            putBodies.push(body as Record<string, unknown>);
            const gate = pendingPut;
            pendingPut = null;
            if (gate) {
              gate.arrived.resolve();
              await gate.release.promise;
            }
            Object.assign(current, body as Record<string, unknown>, { id: SAMPLE_TASK.id });
            sendJson(res, 200, { task: current });
            return true;
          }
          if (method === "POST" && apiPath === `/assistant/tasks/${SAMPLE_TASK.id}/run`) {
            runCalls += 1;
            const gate = pendingRun;
            pendingRun = null;
            if (gate) {
              gate.arrived.resolve();
              await gate.release.promise;
            }
            sendJson(res, 200, { session_id: "session-race", machine_id: MACHINE.id });
            return true;
          }
          return false;
        },
      });

      const diagnostics = attachDiagnostics(page, hub.baseURL);
      await preparePage(page, variant);
      await gotoApp(page, hub, "/routines", variant.theme);

      const dialog = page.locator('[role="dialog"]').first();
      const openEditor = async (title: string) => {
        await page.locator('[role="button"]').filter({ hasText: title }).first().click();
        await expect(dialog).toBeVisible();
      };
      const titleInput = () => dialog.locator("input:not([type])").first();
      const saveButton = () => dialog.getByRole("button", { name: "Save", exact: true });
      const runButton = () => dialog.getByRole("button", { name: "Run now", exact: true });
      const expectNotOccluded = async (target: ReturnType<typeof titleInput>) => {
        const covered = await target.evaluate((el) => {
          const rect = el.getBoundingClientRect();
          const points = [
            [rect.left + rect.width / 2, rect.top + rect.height / 2],
            [rect.left + 3, rect.top + 3],
            [rect.right - 3, rect.top + 3],
            [rect.left + 3, rect.bottom - 3],
            [rect.right - 3, rect.bottom - 3],
          ];
          return points.some(([x, y]) => {
            const top = document.elementFromPoint(x, y);
            return !top || !(el === top || el.contains(top));
          });
        });
        expect(covered, "Control is covered by another element").toBe(false);
      };
      const dismissToasts = async () => {
        const buttons = page.locator('[aria-live="polite"] button[aria-label="Close"]');
        for (let i = 0; i < 6 && (await buttons.count()) > 0; i++) {
          await buttons.first().click();
        }
      };

      await openEditor("Morning brief");
      await expectNoHorizontalOverflow(page);

      // Save while the user keeps typing: the older response must not close the dialog or drop the newer title.
      await titleInput().fill("Submitted title");
      const putArrived = makeLatch();
      const putRelease = makeLatch();
      pendingPut = { arrived: putArrived, release: putRelease };
      await saveButton().click();
      await waitWithTimeout(putArrived.promise, "first PUT arrival");
      await titleInput().fill("Still editing");
      putRelease.resolve();
      await page.getByText("Saved. Your newer edits are still here", { exact: false }).first().waitFor({ state: "visible" });
      await expect(dialog).toBeVisible();
      await expect(titleInput()).toHaveValue("Still editing");
      await expect(saveButton()).toBeEnabled();
      expect(putBodies[0]?.title).toBe("Submitted title");
      expect(new URL(page.url()).pathname).toBe("/routines");
      await waitNextPaint(page);
      await expectNoHorizontalOverflow(page);
      await expectInsideViewport(dialog);
      await expectInsideViewport(titleInput());
      await expectInsideViewport(saveButton());
      await expectNotOccluded(titleInput());
      await expectNotOccluded(saveButton());
      await page.screenshot({ path: `${SHOTS_DIR}/save-dirty-${slug}.png` });
      await dismissToasts();

      // A clean save closes the editor as usual.
      await saveButton().click();
      await expect(page.locator('[role="dialog"]')).toHaveCount(0);
      expect(putBodies[1]?.title).toBe("Still editing");
      expect(current.title).toBe("Still editing");
      await waitNextPaint(page);
      await expectNoHorizontalOverflow(page);
      await page.screenshot({ path: `${SHOTS_DIR}/clean-save-${slug}.png` });
      await dismissToasts();

      // Run now while the save is in flight and the user types: the old task must never be run.
      await openEditor("Still editing");
      await titleInput().fill("Run submitted");
      const runPutArrived = makeLatch();
      const runPutRelease = makeLatch();
      pendingPut = { arrived: runPutArrived, release: runPutRelease };
      await runButton().click();
      await waitWithTimeout(runPutArrived.promise, "run save PUT arrival");
      await titleInput().fill("Run still editing");
      runPutRelease.resolve();
      await page.getByText("Your draft changed while it was saving", { exact: false }).first().waitFor({ state: "visible" });
      expect(runCalls).toBe(0);
      await expect(dialog).toBeVisible();
      await expect(titleInput()).toHaveValue("Run still editing");
      expect(new URL(page.url()).pathname).toBe("/routines");
      await waitNextPaint(page);
      await expectNoHorizontalOverflow(page);
      await expectInsideViewport(dialog);
      await runButton().evaluate((el) => el.scrollIntoView({ block: "center" }));
      await waitNextPaint(page);
      await expectInsideViewport(runButton());
      await expectNotOccluded(saveButton());
      await page.screenshot({ path: `${SHOTS_DIR}/run-dirty-${slug}.png` });
      await dismissToasts();
      await expectNotOccluded(runButton());
      await expectNotOccluded(saveButton());
      await page.screenshot({ path: `${SHOTS_DIR}/run-dirty-layout-${slug}.png` });

      // Persist the newer title cleanly, reopen, then edit while /run itself is pending.
      await saveButton().click();
      await expect(page.locator('[role="dialog"]')).toHaveCount(0);
      await openEditor("Run still editing");
      const runArrived = makeLatch();
      const runRelease = makeLatch();
      pendingRun = { arrived: runArrived, release: runRelease };
      await runButton().click();
      await waitWithTimeout(runArrived.promise, "run POST arrival");
      await titleInput().fill("Editing during run");
      runRelease.resolve();
      await page.getByText("started with the saved version", { exact: false }).first().waitFor({ state: "visible" });
      expect(runCalls).toBe(1);
      await expect(dialog).toBeVisible();
      await expect(titleInput()).toHaveValue("Editing during run");
      expect(new URL(page.url()).pathname).toBe("/routines");
      await waitNextPaint(page);
      await expectNoHorizontalOverflow(page);
      await expectInsideViewport(dialog);
      await page.screenshot({ path: `${SHOTS_DIR}/run-inflight-${slug}.png` });

      diagnostics.assertClean();
      hub.assertHealthy();
    });
  }
});
