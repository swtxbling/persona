// @vitest-environment jsdom
import { act } from "react";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Machine } from "../lib/types";
import { AUTO_MACHINE } from "../lib/plan-edits";
import { t } from "../i18n";

const state = vi.hoisted(() => ({ loaded: true, features: [] as string[], machines: [] as Machine[] }));
const launchSpy = vi.hoisted(() => vi.fn());
vi.mock("../lib/new-agent", async (original) => ({
  ...(await original<typeof import("../lib/new-agent")>()),
  launchAgent: launchSpy,
}));
vi.mock("../lib/current-assistant", async () => {
  const store = (await import("../lib/store")) as unknown as { useStore: <T>(select: (s: { machines: unknown[] }) => T) => T };
  return { useScopedMachines: () => store.useStore((s) => s.machines) };
});
vi.mock("../lib/store", () => ({
  getState: () => state,
  useStore: (selector: (value: { machines: Machine[]; loaded: boolean; features: string[] }) => unknown) => selector(state),
  hubHas: () => false,
  onUIPlacementMessage: () => () => {},
  onHubEvent: () => () => {},
  onAppSocket: () => () => {},
}));
vi.mock("react-dom", async (original) => ({ ...(await original<typeof import("react-dom")>()), createPortal: (children: React.ReactNode) => children }));

import { NewAgent } from "./NewAgent";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const json = (value: unknown, status = 200) =>
  new Response(JSON.stringify(value), { status, headers: { "Content-Type": "application/json" } });

const FLEET: Machine[] = [
  { id: "hub", name: "Main Hub", online: true },
  { id: "box", name: "Box", online: true },
  { id: "studio", name: "Studio", online: true },
  { id: "laptop", name: "Laptop", online: false },
];

let host: HTMLDivElement;
let root: Root;

const flush = async () => {
  for (let i = 0; i < 8; i++) await act(async () => { await Promise.resolve(); });
};

const chip = (id: string) => host.querySelector<HTMLButtonElement>(`[data-machine-chip="${id}"]`);
const allChips = () => [...host.querySelectorAll<HTMLButtonElement>("[data-machine-chip]")];

beforeEach(() => {
  state.machines = FLEET;
  launchSpy.mockReset();
  localStorage.clear();
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  vi.unstubAllGlobals();
});

describe("NewAgent automatic machine recommendation (for_dispatch=1)", () => {
  it("defaults to Auto with the hub's recommended computer, ranks chips, and supports manual override + one-click restore", async () => {
    const dirRequests: string[] = [];
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/assistant/machine-resources?for_dispatch=1")) {
        return json({
          complete: true,
          excluded_count: 0,
          machines: [],
          auto_machine_id: "studio",
          hub_fallback: false,
          recommendations: [
            { machine_id: "studio", name: "Studio", eligible: true, rank: 1, summary: "28 GiB free RAM, 0 active" },
            { machine_id: "box", name: "Box", eligible: true, rank: 2, summary: "10 GiB free RAM, 2 active" },
            { machine_id: "hub", name: "Main Hub", eligible: false, is_hub: true, summary: "excluded by default" },
            { machine_id: "laptop", name: "Laptop", eligible: false, summary: "offline" },
          ],
        });
      }
      if (url.includes("/dirs?")) {
        dirRequests.push(url);
        return json({ path: "/home/me", parent: "/", entries: [] });
      }
      return json({});
    }));

    await act(async () => root.render(<NewAgent open onClose={() => {}} />));
    await flush();

    // Auto chip is first and pressed; remaining computers follow recommendation rank.
    expect(allChips().map((b) => b.dataset.machineChip)).toEqual([AUTO_MACHINE, "studio", "box", "hub", "laptop"]);
    expect(chip(AUTO_MACHINE)?.getAttribute("aria-pressed")).toBe("true");
    expect(chip(AUTO_MACHINE)?.textContent).toContain(t("newagent.machine_auto_recommended", { name: "Studio" }));
    expect(chip("studio")?.getAttribute("aria-pressed")).toBe("false");
    expect(dirRequests.some((u) => u.includes("/machines/studio/dirs"))).toBe(true);

    const recBar = host.querySelector<HTMLElement>('[data-testid="new-agent-machine-recommendation"]')!;
    expect(recBar.textContent).toContain("28 GiB free RAM, 0 active");

    // Manual override to Box turns Auto off and shows Box headroom + Auto hint.
    await act(async () => chip("box")!.click());
    await flush();
    expect(chip("box")?.getAttribute("aria-pressed")).toBe("true");
    expect(chip(AUTO_MACHINE)?.getAttribute("aria-pressed")).toBe("false");
    expect(recBar.textContent).toContain("10 GiB free RAM, 2 active");
    expect(recBar.textContent).toContain(t("newagent.machine_rec_manual_hint", { name: "Studio" }));

    // One-click switch back to Auto restores Studio.
    await act(async () => chip(AUTO_MACHINE)!.click());
    await flush();
    expect(chip(AUTO_MACHINE)?.getAttribute("aria-pressed")).toBe("true");
    expect(chip("box")?.getAttribute("aria-pressed")).toBe("false");
    expect(recBar.textContent).toContain("28 GiB free RAM, 0 active");
  });

  it("explains hub_fallback honestly and handles no-match / 503 retry / 403 silent degradation", async () => {
    let mode: "fallback" | "none" | "error" | "forbidden" = "fallback";
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/assistant/machine-resources?for_dispatch=1")) {
        if (mode === "fallback") {
          return json({
            complete: true,
            excluded_count: 0,
            machines: [],
            auto_machine_id: "hub",
            hub_fallback: true,
            recommendations: [
              { machine_id: "hub", name: "Main Hub", eligible: true, rank: 1, is_hub: true, summary: "14 GiB free RAM" },
            ],
          });
        }
        if (mode === "none") {
          return json({
            complete: true,
            excluded_count: 0,
            machines: [],
            auto_machine_id: "",
            hub_fallback: false,
            recommendations: [
              { machine_id: "box", name: "Box", eligible: false, summary: "RAM below 4 GiB" },
            ],
          });
        }
        if (mode === "error") return json({ error: "unavailable" }, 503);
        return json({ error: "forbidden" }, 403);
      }
      if (url.includes("/dirs?")) return json({ path: "/home/me", parent: "/", entries: [] });
      return json({});
    }));

    await act(async () => root.render(<NewAgent open key="fallback" onClose={() => {}} />));
    await flush();
    expect(host.querySelector('[data-testid="new-agent-machine-recommendation"]')?.textContent)
      .toContain(t("newagent.machine_rec_hub_fallback_detail", { name: "Main Hub", summary: "14 GiB free RAM" }));

    mode = "none";
    await act(async () => root.render(<NewAgent open key="none" onClose={() => {}} />));
    await flush();
    expect(chip(AUTO_MACHINE)).toBeNull();
    expect(host.querySelector('[data-testid="new-agent-machine-recommendation"]')?.textContent)
      .toContain(t("newagent.machine_rec_no_match"));
    expect(chip("box")?.disabled).toBe(false);

    mode = "error";
    await act(async () => root.render(<NewAgent open key="error" onClose={() => {}} />));
    await flush();
    const recBar = host.querySelector<HTMLElement>('[data-testid="new-agent-machine-recommendation"]')!;
    expect(recBar.textContent).toContain(t("newagent.machine_rec_unavailable"));
    mode = "fallback";
    const retryBtn = [...recBar.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent?.trim() === t("newagent.retry"))!;
    await act(async () => retryBtn.click());
    await flush();
    expect(host.querySelector('[data-testid="new-agent-machine-recommendation"]')?.textContent).toContain("14 GiB free RAM");

    mode = "forbidden";
    await act(async () => root.render(<NewAgent open key="forbidden" onClose={() => {}} />));
    await flush();
    expect(host.querySelector('[data-testid="new-agent-machine-recommendation"]')).toBeNull();
    expect(chip("studio")?.disabled).toBe(false);
  });

  it("preserves explicit preset machineId without overriding it to Auto", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/assistant/machine-resources?for_dispatch=1")) {
        return json({
          complete: true,
          excluded_count: 0,
          machines: [],
          auto_machine_id: "studio",
          hub_fallback: false,
          recommendations: [
            { machine_id: "studio", name: "Studio", eligible: true, rank: 1, summary: "28 GiB free RAM" },
            { machine_id: "box", name: "Box", eligible: true, rank: 2, summary: "10 GiB free RAM" },
          ],
        });
      }
      if (url.includes("/dirs?")) return json({ path: "/srv/app", parent: "/srv", entries: [] });
      return json({});
    }));

    await act(async () => root.render(<NewAgent open preset={{ machineId: "box", cwd: "/srv/app" }} onClose={() => {}} />));
    await flush();

    expect(chip(AUTO_MACHINE)).toBeNull();
    expect(chip("box")?.getAttribute("aria-pressed")).toBe("true");
    expect(chip("studio")?.getAttribute("aria-pressed")).toBe("false");
  });

  it("discards stale for_dispatch=1 responses after closing and reopening (ABA race)", async () => {
    const pending: { signal?: AbortSignal | null; resolve: (r: Response) => void }[] = [];
    vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/assistant/machine-resources?for_dispatch=1")) {
        return new Promise<Response>((resolve) => pending.push({ signal: init?.signal, resolve }));
      }
      if (url.includes("/dirs?")) return Promise.resolve(json({ path: "/home/me", parent: "/", entries: [] }));
      return Promise.resolve(json({}));
    }));

    await act(async () => root.render(<NewAgent open onClose={() => {}} />));
    await flush();
    expect(pending).toHaveLength(1);

    await act(async () => root.render(<NewAgent open={false} onClose={() => {}} />));
    await flush();
    expect(pending[0].signal?.aborted).toBe(true);

    await act(async () => root.render(<NewAgent open onClose={() => {}} />));
    await flush();
    expect(pending).toHaveLength(2);

    // Resolve newer request first, then resolve stale first request last.
    await act(async () => pending[1].resolve(json({
      complete: true,
      excluded_count: 0,
      machines: [],
      auto_machine_id: "box",
      hub_fallback: false,
      recommendations: [
        { machine_id: "box", name: "Box", eligible: true, rank: 1, summary: "Fresh Box headroom" },
        { machine_id: "studio", name: "Studio", eligible: true, rank: 2, summary: "Second choice" },
      ],
    })));
    await flush();
    expect(chip(AUTO_MACHINE)?.textContent).toContain("Box");

    await act(async () => pending[0].resolve(json({
      complete: true,
      excluded_count: 0,
      machines: [],
      auto_machine_id: "studio",
      hub_fallback: false,
      recommendations: [
        { machine_id: "studio", name: "Studio", eligible: true, rank: 1, summary: "Stale Studio headroom" },
      ],
    })));
    await flush();
    expect(chip(AUTO_MACHINE)?.textContent).toContain("Box");
    expect(host.textContent).not.toContain("Stale Studio headroom");
  });

  it("submits the latest automatic target when a refreshed recommendation changes before passive effects settle", async () => {
    const pending: { resolve: (r: Response) => void }[] = [];
    vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/assistant/machine-resources?for_dispatch=1")) {
        return new Promise<Response>((resolve) => pending.push({ resolve }));
      }
      if (url.includes("/dirs?")) return Promise.resolve(json({ path: "/home/me", parent: "/", entries: [] }));
      return Promise.resolve(json({}));
    }));
    localStorage.setItem("draft:new-agent", "Start with the latest recommendation");

    const response = (id: string, name: string) => json({
      complete: true,
      excluded_count: 0,
      machines: [],
      auto_machine_id: id,
      hub_fallback: false,
      recommendations: [{ machine_id: id, name, eligible: true, rank: 1, summary: `${name} headroom` }],
    });
    await act(async () => root.render(<NewAgent open onClose={() => {}} />));
    await flush();
    expect(pending).toHaveLength(1);
    await act(async () => pending[0].resolve(response("studio", "Studio")));
    await flush();

    await act(async () => root.render(<NewAgent open={false} onClose={() => {}} />));
    await act(async () => root.render(<NewAgent open onClose={() => {}} />));
    for (let i = 0; i < 4; i++) await flush();
    expect(pending).toHaveLength(2);
    const before = [...host.querySelectorAll<HTMLButtonElement>("button")]
      .find((b) => b.textContent?.trim() === t("newagent.start"));
    expect(before?.disabled).toBe(false);
    (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = false;
    try {
      pending[1].resolve(response("box", "Box"));
      await new Promise<void>((resolve) => setTimeout(resolve, 0));
      for (let i = 0; i < 20 && !chip(AUTO_MACHINE)?.textContent?.includes("Box"); i++) {
        await new Promise<void>((resolve) => setTimeout(resolve, 0));
        flushSync(() => {});
      }
      expect(chip(AUTO_MACHINE)?.textContent).toContain("Box");
      const button = [...host.querySelectorAll<HTMLButtonElement>("button")]
        .find((b) => b.textContent?.trim() === t("newagent.start"));
      button?.click();
    } finally {
      (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
    }
    await flush();

    expect(launchSpy).not.toHaveBeenCalledWith(expect.objectContaining({ machineId: "studio" }));
    const start = [...host.querySelectorAll<HTMLButtonElement>("button")]
      .find((b) => b.textContent?.trim() === t("newagent.start"));
    expect(start?.disabled).toBe(false);
    await act(async () => start?.click());
    expect(launchSpy).toHaveBeenCalledOnce();
    expect(launchSpy).toHaveBeenCalledWith(expect.objectContaining({ machineId: "box" }));
  });
});
