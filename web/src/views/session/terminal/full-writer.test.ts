import { describe, expect, it, vi } from "vitest";
import { AckTracker, type AckScheduler } from "../../../lib/terminal-mode";
import { FullFrameWriter } from "./full-writer";

const bytes = (text: string) => new TextEncoder().encode(text);

function harness(watermarkBytes?: number) {
  const writes: Uint8Array[] = [];
  const callbacks: Array<() => void> = [];
  const onParsed = vi.fn();
  const writer = new FullFrameWriter(
    { write: (b, cb) => { writes.push(b); callbacks.push(cb); }, onParsed },
    watermarkBytes === undefined ? undefined : { watermarkBytes },
  );
  const finish = () => {
    const cb = callbacks.shift();
    if (!cb) throw new Error("no write in flight");
    cb();
  };
  return { writer, writes, callbacks, onParsed, finish };
}

function clock() {
  let now = 0;
  let next = 1;
  const timers = new Map<number, { at: number; fn: () => void }>();
  const scheduler: AckScheduler = {
    set: (fn, ms) => (timers.set(next, { at: now + ms, fn }), next++),
    clear: (id) => void timers.delete(id),
  };
  return {
    scheduler,
    advance(ms: number) {
      now += ms;
      for (const [id, t] of [...timers]) if (t.at <= now) (timers.delete(id), t.fn());
    },
  };
}

describe("Full view frame writer", () => {
  it("writes the first chunk immediately and coalesces chunks arriving while a write is in flight", () => {
    const h = harness();
    h.writer.push(bytes("ab"));
    expect(h.writes).toHaveLength(1);
    h.writer.push(bytes("cd"));
    h.writer.push(bytes("ef"));
    expect(h.writes).toHaveLength(1);

    h.finish();
    expect(h.writes).toHaveLength(2);
    expect(Array.from(h.writes[1]!)).toEqual([...bytes("cdef")]);
    expect(h.onParsed).toHaveBeenCalledWith(2); // only the first batch parsed so far

    h.finish();
    expect(h.onParsed).toHaveBeenLastCalledWith(4);
    expect(h.writer.queuedBytes).toBe(0);
  });

  it("keeps the pending buffer bounded at the high watermark by pipelining the next write", () => {
    const h = harness(100);
    h.writer.push(bytes("a".repeat(60))); // first write, 60 B in flight
    h.writer.push(bytes("b".repeat(60))); // 60 B pending, below the 100 B watermark
    expect(h.writes).toHaveLength(1);
    h.writer.push(bytes("c".repeat(60))); // 120 B pending crosses the watermark
    expect(h.writes).toHaveLength(2);
    expect(h.writer.queuedBytes).toBe(0); // drained into the second xterm write

    h.finish();
    h.finish();
    const parsed = h.onParsed.mock.calls.reduce((sum, [n]) => sum + (n as number), 0);
    expect(parsed).toBe(180); // every enqueued byte counted exactly once
  });

  it("flushes a batch larger than the per-write cap in bounded pieces", () => {
    const h = harness();
    h.writer.push(bytes("x".repeat(300 * 1024)));
    expect(h.writes).toHaveLength(1);
    expect(h.writes[0]!.length).toBe(256 * 1024);
    expect(h.writer.queuedBytes).toBe(44 * 1024);

    h.finish();
    expect(h.writes).toHaveLength(2);
    expect(h.writes[1]!.length).toBe(44 * 1024);
    h.finish();
    const parsed = h.onParsed.mock.calls.reduce((sum, [n]) => sum + (n as number), 0);
    expect(parsed).toBe(300 * 1024);
  });

  it("ignores empty chunks", () => {
    const h = harness();
    h.writer.push(new Uint8Array(0));
    expect(h.writes).toHaveLength(0);
    expect(h.onParsed).not.toHaveBeenCalled();
  });

  it("reset drops queued bytes and ignores late callbacks without double counting", () => {
    const h = harness();
    h.writer.push(bytes("aaaa")); // write 1 in flight
    h.writer.push(bytes("bbbb")); // queued
    h.writer.reset();
    expect(h.writer.queuedBytes).toBe(0);

    h.finish(); // stale callback from the pre-reset generation
    expect(h.onParsed).not.toHaveBeenCalled();

    h.writer.push(bytes("c"));
    h.finish();
    expect(h.onParsed).toHaveBeenCalledTimes(1);
    expect(h.onParsed).toHaveBeenCalledWith(1);
  });

  it("dispose stops accepting bytes and drops the queue", () => {
    const h = harness();
    h.writer.push(bytes("a"));
    h.writer.push(bytes("b"));
    h.writer.dispose();
    expect(h.writer.queuedBytes).toBe(0);
    h.writer.push(bytes("c"));
    expect(h.writes).toHaveLength(1);
    h.finish();
    expect(h.onParsed).not.toHaveBeenCalled();
  });

  it("keeps AckTracker totals conservative: only parsed bytes are told, reset never re-counts", () => {
    const c = clock();
    const told: number[] = [];
    const ack = new AckTracker((n) => told.push(n), 64 << 10, 250, c.scheduler);
    const writes: Uint8Array[] = [];
    const callbacks: Array<() => void> = [];
    const writer = new FullFrameWriter({
      write: (b, cb) => {
        writes.push(b);
        callbacks.push(cb);
      },
      onParsed: (n) => ack.noteParsed(n),
    });
    const finish = () => callbacks.shift()!();

    writer.push(bytes("x".repeat(30 * 1024)));
    writer.push(bytes("y".repeat(30 * 1024)));
    writer.push(bytes("z".repeat(30 * 1024)));
    finish(); // first 30 KiB parsed
    finish(); // the merged 60 KiB batch parsed
    expect(told).toEqual([90 * 1024]); // 90 KiB crossed the 64 KiB flush threshold

    // A reset before bytes are parsed must not tell the hub for dropped bytes.
    const told2: number[] = [];
    const ack2 = new AckTracker((n) => told2.push(n), 64 << 10, 250, c.scheduler);
    const callbacks2: Array<() => void> = [];
    const writer2 = new FullFrameWriter({
      write: (_b, cb) => callbacks2.push(cb),
      onParsed: (n) => ack2.noteParsed(n),
    });
    writer2.push(bytes("q".repeat(10 * 1024)));
    writer2.reset();
    callbacks2.shift()!(); // stale parse callback
    c.advance(300);
    expect(told2).toEqual([]);

    writer2.push(bytes("r".repeat(5 * 1024)));
    callbacks2.shift()!();
    c.advance(250);
    expect(told2).toEqual([5 * 1024]);
    ack.dispose();
    ack2.dispose();
  });
});
