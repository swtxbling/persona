import { describe, expect, it } from "vitest";
import {
  draftFenceStamp, draftScopeKey, draftWriteTicket, nextDraftRevision, productionDraftFencePolicy,
  type DraftFencePolicy, type DraftFenceTicket, type DraftFenceStamp, type DraftLockRef, type DraftWriteTicket,
} from "./task-editor-draft-fencing";

const mulberry32 = (seed: number) => {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let value = state;
    value = Math.imul(value ^ (value >>> 15), value | 1);
    value ^= value + Math.imul(value ^ (value >>> 7), value | 61);
    return ((value ^ (value >>> 14)) >>> 0) / 4294967296;
  };
};

const makeRng = (seed: number) => {
  const next = mulberry32(seed);
  return {
    bool: () => next() < 0.5,
    int: (n: number) => Math.floor(next() * n),
    pick: <T,>(items: readonly T[]): T => items[Math.floor(next() * items.length)]!,
    chance: (p: number) => next() < p,
  };
};

function mutantPolicies(): Record<string, DraftFencePolicy> {
  return {
    "no-lock": {
      ...productionDraftFencePolicy,
      tryAcquire: (_lock, ticket) => ticket,
    },
    "release-noop": {
      ...productionDraftFencePolicy,
      release: () => {},
    },
    "release-any": {
      ...productionDraftFencePolicy,
      release: (lock) => { lock.current = null; },
    },
    "no-mounted": {
      ...productionDraftFencePolicy,
      accepts: (ticket, stamp) =>
        ticket.generation === stamp.generation && ticket.scope === stamp.scope && stamp.current,
    },
    "no-generation": {
      ...productionDraftFencePolicy,
      accepts: (ticket, stamp) =>
        stamp.mounted && ticket.scope === stamp.scope && stamp.current,
    },
    "no-scope": {
      ...productionDraftFencePolicy,
      accepts: (ticket, stamp) =>
        stamp.mounted && ticket.generation === stamp.generation && stamp.current,
    },
    "no-current": {
      ...productionDraftFencePolicy,
      accepts: (ticket, stamp) =>
        stamp.mounted && ticket.generation === stamp.generation && ticket.scope === stamp.scope,
    },
    "always-clean": {
      ...productionDraftFencePolicy,
      isClean: () => true,
    },
    "never-clean": {
      ...productionDraftFencePolicy,
      isClean: () => false,
    },
  };
}

type PendingWrite = {
  stage: "save" | "run";
  mode: "save" | "run";
  ticket: DraftWriteTicket;
  submittedTitle: string;
};

type OracleWrite = {
  token: number;
  kind: "save" | "run";
  generation: number;
  scope: string;
  submittedRevision: number;
};

function runDraftFenceModel(policy: DraftFencePolicy, seed: number, steps: number) {
  const rng = makeRng(seed);
  const violations: string[] = [];
  const fail = (message: string) => {
    if (violations.length < 8) violations.push(`seed ${seed}: ${message}`);
  };
  const stats = {
    edits: 0,
    saveStarts: 0,
    runStarts: 0,
    cleanSaves: 0,
    dirtySaves: 0,
    runDirtyBlocked: 0,
    runStarted: 0,
    runStartedNewer: 0,
    saveErrors: 0,
    staleSaveSettled: 0,
    staleRunSettled: 0,
    staleErrorSettled: 0,
    duplicateBlocked: 0,
    scopeSwitches: 0,
    currentToggles: 0,
    unmounts: 0,
    mounts: 0,
    lockChecks: 0,
    gateChecks: 0,
    lockOracleChecks: 0,
  };

  const lock: DraftLockRef = { current: null };
  let oracleActive: OracleWrite | null = null;
  let nextToken = 0;
  let editSeq = 0;
  let pending: PendingWrite[] = [];
  const world = {
    mounted: true,
    generation: 1,
    scope: draftScopeKey("manager-a", "task-a"),
    current: true,
    draftRevision: 0,
    title: "start",
    savedTitle: "start",
    savedCalls: 0,
    closes: 0,
    navigations: 0,
    toasts: [] as string[],
  };

  const checkLock = (label: string) => {
    stats.lockChecks++;
    const expected = oracleActive?.token ?? null;
    const actual = lock.current?.token ?? null;
    if (actual !== expected) fail(`${label}: lock token ${actual} != oracle ${expected}`);
  };

  const stamp = (): DraftFenceStamp => draftFenceStamp({
    mounted: world.mounted,
    generation: world.generation,
    scope: world.scope,
    current: world.current,
  });

  const tryBegin = (mode: "save" | "run"): DraftWriteTicket | null => {
    const oracleAccepted = world.mounted && oracleActive === null;
    const ticket = draftWriteTicket({
      token: ++nextToken,
      kind: mode,
      generation: world.generation,
      scope: world.scope,
      submittedRevision: world.draftRevision,
    });
    const acquired = policy.tryAcquire(lock, ticket);
    if ((acquired !== null) !== oracleAccepted) {
      fail(`begin ${mode}: acquired=${acquired !== null}, oracle expected ${oracleAccepted}`);
      return null;
    }
    if (acquired !== null) {
      oracleActive = {
        token: ticket.token,
        kind: mode,
        generation: ticket.generation,
        scope: ticket.scope,
        submittedRevision: ticket.submittedRevision,
      };
    }
    checkLock(`after begin ${mode}`);
    return acquired;
  };

  const unmount = (reason: "user" | "close") => {
    if (!world.mounted) return;
    world.mounted = false;
    world.generation += 1;
    lock.current = null;
    oracleActive = null;
    if (reason === "user") stats.unmounts++;
    checkLock(`after unmount ${reason}`);
  };

  const remount = () => {
    world.mounted = true;
    world.generation += 1;
    world.current = true;
    world.draftRevision = 0;
    world.title = "start";
    world.savedTitle = "start";
    lock.current = null;
    oracleActive = null;
    stats.mounts++;
    checkLock("after remount");
  };

  const switchScope = () => {
    if (!world.mounted) return;
    const nextId = world.scope.endsWith("task-a") ? "task-b" : "task-a";
    world.scope = draftScopeKey("manager-a", nextId);
    world.generation += 1;
    world.draftRevision = 0;
    world.title = "start";
    world.savedTitle = "start";
    lock.current = null;
    oracleActive = null;
    stats.scopeSwitches++;
    checkLock("after scope switch");
  };

  const settle = (index: number, success: boolean) => {
    const [write] = pending.splice(index, 1);
    if (!write) return;
    const { ticket } = write;
    const live = world.mounted
      && ticket.generation === world.generation
      && ticket.scope === world.scope
      && world.current;
    const accepted = policy.accepts(ticket, stamp());
    if (accepted !== live) fail(`settle ${write.stage}: accepts=${accepted}, oracle expected ${live}`);

    if (!success) {
      if (live) {
        world.toasts.push("error");
        stats.saveErrors++;
      } else {
        stats.staleErrorSettled++;
      }
    } else if (write.stage === "save") {
      if (live) {
        world.savedCalls++;
        world.savedTitle = write.submittedTitle;
        const clean = ticket.submittedRevision === world.draftRevision;
        const policyClean = policy.isClean(ticket, world.draftRevision);
        if (policyClean !== clean) fail(`save isClean=${policyClean}, oracle expected ${clean}`);
        if (write.mode === "save") {
          if (clean) {
            world.toasts.push("saved");
            world.closes++;
            stats.cleanSaves++;
          } else {
            world.toasts.push("saved_newer_edits");
            stats.dirtySaves++;
          }
        } else if (clean) {
          pending.push({ ...write, stage: "run" });
          stats.runStarted++;
        } else {
          world.toasts.push("run_draft_changed");
          stats.runDirtyBlocked++;
        }
      } else {
        stats.staleSaveSettled++;
      }
    } else {
      if (live) {
        const clean = ticket.submittedRevision === world.draftRevision;
        const policyClean = policy.isClean(ticket, world.draftRevision);
        if (policyClean !== clean) fail(`run isClean=${policyClean}, oracle expected ${clean}`);
        if (clean) {
          world.toasts.push("run_started");
          world.closes++;
          world.navigations++;
          stats.runStarted++;
        } else {
          world.toasts.push("run_started_newer_edits");
          stats.runStartedNewer++;
        }
      } else {
        stats.staleRunSettled++;
      }
    }

    policy.release(lock, ticket);
    if (oracleActive?.token === ticket.token) oracleActive = null;
    checkLock(`after settle ${write.stage}`);
    if (world.toasts.at(-1) === "saved" || world.toasts.at(-1) === "run_started") unmount("close");
  };

  for (let step = 0; step < steps; step++) {
    let action: "edit" | "save" | "run" | "double-save" | "double-run" | "switch-scope" | "toggle-current"
      | "unmount-or-mount" | "settle";
    if (!world.mounted) {
      action = pending.length > 0 && rng.chance(0.65) ? "settle" : "unmount-or-mount";
    } else if (pending.length > 0) {
      const roll = rng.int(100);
      if (roll < 38) action = "edit";
      else if (roll < 68) action = "settle";
      else if (roll < 78) action = "switch-scope";
      else if (roll < 88) action = "toggle-current";
      else action = "unmount-or-mount";
    } else {
      const roll = rng.int(100);
      if (roll < 35) action = "edit";
      else if (roll < 50) action = "save";
      else if (roll < 65) action = "run";
      else if (roll < 72) action = "double-save";
      else if (roll < 79) action = "double-run";
      else if (roll < 86) action = "switch-scope";
      else if (roll < 93) action = "toggle-current";
      else action = "unmount-or-mount";
    }
    if (action === "edit") {
      if (!world.mounted) continue;
      world.title = `edit-${++editSeq}`;
      world.draftRevision = nextDraftRevision(world.draftRevision);
      stats.edits++;
    } else if (action === "save" || action === "double-save") {
      if (!world.mounted || world.title === world.savedTitle) continue;
      if (action === "save") {
        const ticket = tryBegin("save");
        if (ticket) {
          pending.push({ stage: "save", mode: "save", ticket, submittedTitle: world.title });
          stats.saveStarts++;
        }
      } else {
        if (oracleActive !== null) continue;
        const first = tryBegin("save");
        const second = tryBegin("save");
        if (first && !second) stats.duplicateBlocked++;
        if (first) {
          pending.push({ stage: "save", mode: "save", ticket: first, submittedTitle: world.title });
          stats.saveStarts++;
        }
      }
    } else if (action === "run" || action === "double-run") {
      if (!world.mounted) continue;
      if (action === "run") {
        const ticket = tryBegin("run");
        if (ticket) {
          const changed = world.title !== world.savedTitle;
          pending.push({ stage: changed ? "save" : "run", mode: "run", ticket, submittedTitle: world.title });
          stats.runStarts++;
        }
      } else {
        if (oracleActive !== null) continue;
        const first = tryBegin("run");
        const second = tryBegin("run");
        if (first && !second) stats.duplicateBlocked++;
        if (first) {
          const changed = world.title !== world.savedTitle;
          pending.push({ stage: changed ? "save" : "run", mode: "run", ticket: first, submittedTitle: world.title });
          stats.runStarts++;
        }
      }
    } else if (action === "switch-scope") {
      switchScope();
    } else if (action === "toggle-current") {
      if (!world.mounted) continue;
      world.current = !world.current;
      stats.currentToggles++;
    } else if (action === "unmount-or-mount") {
      if (world.mounted) unmount("user");
      else remount();
    } else if (pending.length > 0) {
      const index = rng.int(pending.length);
      settle(index, rng.chance(0.75));
    }
  }

  while (pending.length > 0) settle(0, true);
  if (world.mounted) unmount("user");

  // Fourfold fence and clean-gate oracle: each field is checked alone and with random combinations.
  const baseTicket = draftWriteTicket({
    token: 9, kind: "save", generation: 4, scope: draftScopeKey("manager-a", "task-a"), submittedRevision: 6,
  });
  const baseStamp = draftFenceStamp({ mounted: true, generation: 4, scope: draftScopeKey("manager-a", "task-a"), current: true });
  for (let i = 0; i < 32; i++) {
    const ticket: DraftFenceTicket = { ...baseTicket };
    const gate: DraftFenceStamp = { ...baseStamp };
    const kind = i < 5
      ? (["match", "mounted", "generation", "scope", "current"] as const)[i]!
      : rng.pick(["match", "mounted", "generation", "scope", "current"] as const);
    if (kind === "mounted") gate.mounted = false;
    if (kind === "generation") gate.generation = 5;
    if (kind === "scope") gate.scope = draftScopeKey("manager-a", "task-b");
    if (kind === "current") gate.current = false;
    const expected = gate.mounted
      && ticket.generation === gate.generation
      && ticket.scope === gate.scope
      && gate.current;
    if (policy.accepts(ticket, gate) !== expected) {
      fail(`gate ${kind}: accepts=${policy.accepts(ticket, gate)}, expected ${expected}`);
    }
    const revision = rng.bool() ? baseTicket.submittedRevision : baseTicket.submittedRevision + 1;
    const expectedClean = baseTicket.submittedRevision === revision;
    if (policy.isClean(baseTicket, revision) !== expectedClean) {
      fail(`clean gate revision=${revision}: isClean=${policy.isClean(baseTicket, revision)}, expected ${expectedClean}`);
    }
    stats.gateChecks++;
  }

  // Token-specific lock and release oracle.
  {
    stats.lockOracleChecks++;
    const localLock: DraftLockRef = { current: null };
    const t1 = draftWriteTicket({ token: 1, kind: "save", generation: 1, scope: "s", submittedRevision: 0 });
    const t2 = draftWriteTicket({ token: 2, kind: "run", generation: 1, scope: "s", submittedRevision: 0 });
    const first = policy.tryAcquire(localLock, t1);
    if (first === null) fail("lock oracle: first acquire rejected");
    if (localLock.current?.token !== 1) fail(`lock oracle: expected token 1, got ${localLock.current?.token}`);
    const second = policy.tryAcquire(localLock, t2);
    if (second !== null) fail("lock oracle: second acquire must be rejected while held");
    policy.release(localLock, t2);
    if (localLock.current?.token !== 1) fail("lock oracle: releasing another token cleared the lock");
    policy.release(localLock, t1);
    if (localLock.current !== null) fail("lock oracle: releasing the owner token did not clear the lock");
    policy.tryAcquire(localLock, t1);
    policy.release(localLock, t1);
    policy.tryAcquire(localLock, t2);
    policy.release(localLock, t1);
    if (localLock.current?.token !== 2) fail("lock oracle: stale release cleared a newer lock");
    policy.release(localLock, t2);
    if (localLock.current !== null) fail("lock oracle: final release did not clear the lock");
  }

  return { violations, stats };
}

describe("task editor draft fencing", () => {
  it("advances revisions monotonically and keeps manager/task scopes distinct", () => {
    let revision = 0;
    const seen = [revision];
    for (let i = 0; i < 5; i++) {
      revision = nextDraftRevision(revision);
      seen.push(revision);
    }
    expect(seen).toEqual([0, 1, 2, 3, 4, 5]);
    expect(draftScopeKey("m1", "t1")).not.toBe(draftScopeKey("m1", "t2"));
    expect(draftScopeKey("m1", "t1")).not.toBe(draftScopeKey("m2", "t1"));
  });

  it("preserves lock, draft revision clean gates, and fourfold fencing across seeded interleavings", () => {
    const seeds = [7, 19, 31, 43, 59, 73];
    const totals = {
      edits: 0,
      saveStarts: 0,
      runStarts: 0,
      cleanSaves: 0,
      dirtySaves: 0,
      runDirtyBlocked: 0,
      runStarted: 0,
      runStartedNewer: 0,
      saveErrors: 0,
      staleSaveSettled: 0,
      staleRunSettled: 0,
      staleErrorSettled: 0,
      duplicateBlocked: 0,
      scopeSwitches: 0,
      currentToggles: 0,
      unmounts: 0,
      mounts: 0,
      lockChecks: 0,
      gateChecks: 0,
      lockOracleChecks: 0,
    };
    for (const seed of seeds) {
      const result = runDraftFenceModel(productionDraftFencePolicy, seed, 80);
      expect(result.violations, `production policy seed ${seed}`).toEqual([]);
      for (const key of Object.keys(totals) as (keyof typeof totals)[]) totals[key] += result.stats[key];
    }
    expect(totals.edits).toBeGreaterThanOrEqual(40);
    expect(totals.saveStarts).toBeGreaterThanOrEqual(12);
    expect(totals.runStarts).toBeGreaterThanOrEqual(20);
    expect(totals.cleanSaves).toBeGreaterThanOrEqual(2);
    expect(totals.dirtySaves).toBeGreaterThanOrEqual(2);
    expect(totals.runDirtyBlocked).toBeGreaterThanOrEqual(2);
    expect(totals.runStarted).toBeGreaterThanOrEqual(3);
    expect(totals.runStartedNewer).toBeGreaterThanOrEqual(2);
    expect(totals.saveErrors).toBeGreaterThanOrEqual(2);
    expect(totals.staleSaveSettled).toBeGreaterThanOrEqual(5);
    expect(totals.staleRunSettled + totals.staleErrorSettled).toBeGreaterThanOrEqual(5);
    expect(totals.duplicateBlocked).toBeGreaterThanOrEqual(6);
    expect(totals.scopeSwitches).toBeGreaterThanOrEqual(6);
    expect(totals.currentToggles).toBeGreaterThanOrEqual(6);
    expect(totals.unmounts).toBeGreaterThanOrEqual(6);
    expect(totals.mounts).toBeGreaterThanOrEqual(6);
    expect(totals.lockChecks).toBeGreaterThan(100);
    expect(totals.gateChecks).toBeGreaterThan(150);
    expect(totals.lockOracleChecks).toBe(seeds.length);

    for (const [name, policy] of Object.entries(mutantPolicies())) {
      const result = runDraftFenceModel(policy, 19, 60);
      expect(result.violations.length, `mutant ${name} must be killed`).toBeGreaterThan(0);
    }
  }, 60000);
});
