// Draft fencing for the scheduled task editor. A monotonic draft revision marks a completed write as clean only when
// no user input happened since it was submitted; a synchronous lock allows one write at a time; and a fourfold stamp
// (mounted, generation, scope, current) rejects responses after unmount or a switch to another task.

export type DraftWriteKind = "save" | "run" | "delete" | "fresh";

export type DraftFenceTicket = {
  token: number;
  generation: number;
  scope: string;
};

export type DraftWriteTicket = DraftFenceTicket & {
  kind: DraftWriteKind;
  submittedRevision: number;
};

export type DraftFenceStamp = {
  mounted: boolean;
  generation: number;
  scope: string;
  current: boolean;
};

export type DraftLockState = {
  token: number;
  kind: DraftWriteKind;
  scope: string;
};

export type DraftLockRef = { current: DraftLockState | null };

export interface DraftFencePolicy {
  tryAcquire(lock: DraftLockRef, ticket: DraftWriteTicket): DraftWriteTicket | null;
  release(lock: DraftLockRef, ticket: DraftWriteTicket): void;
  accepts(ticket: DraftFenceTicket, stamp: DraftFenceStamp): boolean;
  isClean(ticket: DraftWriteTicket, currentRevision: number): boolean;
}

export const productionDraftFencePolicy: DraftFencePolicy = {
  tryAcquire(lock, ticket) {
    if (lock.current !== null) return null;
    lock.current = {
      token: ticket.token,
      kind: ticket.kind,
      scope: ticket.scope,
    };
    return ticket;
  },
  release(lock, ticket) {
    if (lock.current?.token === ticket.token) lock.current = null;
  },
  accepts(ticket, stamp) {
    return stamp.mounted
      && ticket.generation === stamp.generation
      && ticket.scope === stamp.scope
      && stamp.current;
  },
  isClean(ticket, currentRevision) {
    return ticket.submittedRevision === currentRevision;
  },
};

export function nextDraftRevision(revision: number): number {
  return revision + 1;
}

export function draftScopeKey(manager: string, taskId: string): string {
  return `${manager}\0${taskId}`;
}

export function draftReadTicket(generation: number, scope: string): DraftFenceTicket {
  return { token: 0, generation, scope };
}

export function draftWriteTicket(input: DraftWriteTicket): DraftWriteTicket {
  return { ...input };
}

export function draftFenceStamp(input: DraftFenceStamp): DraftFenceStamp {
  return { ...input };
}
