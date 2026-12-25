/**
 * Bounded coalescing for the Full herdr view's xterm writes.
 *
 * `full.ts` used to hand every `herdr_data` message (a 32 KiB PTY read block on the computer) to xterm separately.
 * Under high throughput those messages arrive faster than xterm parses them, so the browser pays one parser enqueue,
 * one write callback and one acknowledgement bookkeeping pass per block. This writer keeps one write in flight and
 * merges the blocks that accumulate behind it into a single write; when the backlog crosses the high watermark the
 * next batch is pipelined instead of waiting for the callback, so the pending buffer stays bounded.
 *
 * The acknowledgement contract is unchanged: a batch is counted exactly once, in its write callback (xterm has then
 * parsed it), and `reset`/`dispose` invalidate pending bytes and late callbacks so a view switch or reconnect can
 * never count bytes it discarded or count the same batch twice.
 */

export interface FullFrameWriteSink {
  write(bytes: Uint8Array, parsed: () => void): void;
  /** Called once per flushed batch after xterm parsed it, with the batch length. */
  onParsed?(bytes: number): void;
}

export interface FullFrameWriterOptions {
  /** Pending bytes at which another xterm write is pipelined even while one is still parsing. */
  watermarkBytes?: number;
  /** Maximum bytes in one xterm write; a larger backlog is split into bounded batches. */
  maxBatchBytes?: number;
}

/** Pending bytes at which another xterm write is pipelined even while one is still parsing. */
const DEFAULT_WATERMARK_BYTES = 256 << 10;
const DEFAULT_MAX_BATCH_BYTES = 256 << 10;

export class FullFrameWriter {
  private pending: Uint8Array[] = [];
  private pendingBytes = 0;
  private inFlight = 0;
  private generation = 0;
  private disposed = false;
  private readonly watermarkBytes: number;
  private readonly maxBatchBytes: number;

  constructor(
    private readonly sink: FullFrameWriteSink,
    options: FullFrameWriterOptions = {},
  ) {
    this.watermarkBytes = options.watermarkBytes ?? DEFAULT_WATERMARK_BYTES;
    this.maxBatchBytes = options.maxBatchBytes ?? DEFAULT_MAX_BATCH_BYTES;
  }

  /** Bytes waiting for the next xterm write (the write in flight is no longer counted here). */
  get queuedBytes(): number {
    return this.pendingBytes;
  }

  push(bytes: Uint8Array): void {
    if (this.disposed || bytes.length === 0) return;
    this.pending.push(bytes);
    this.pendingBytes += bytes.length;
    this.pump();
  }

  /** Drop everything not yet handed to xterm and detach the callbacks of batches still parsing. */
  reset(): void {
    this.generation++;
    this.pending = [];
    this.pendingBytes = 0;
    this.inFlight = 0;
  }

  dispose(): void {
    this.disposed = true;
    this.reset();
  }

  private pump(): void {
    if (this.disposed) return;
    // With nothing in flight, drain everything (split by the batch cap). With a write parsing, only pipeline once the
    // pending backlog reaches the watermark; otherwise the next write waits for the parse callback and coalesces.
    while (this.pending.length && (this.inFlight === 0 || this.pendingBytes >= this.watermarkBytes)) {
      const batch = this.takeBatch();
      if (batch.length === 0) break;
      const generation = this.generation;
      this.inFlight++;
      this.sink.write(batch, () => {
        if (this.disposed || generation !== this.generation) return;
        this.inFlight = Math.max(0, this.inFlight - 1);
        this.sink.onParsed?.(batch.length);
        this.pump();
      });
    }
  }

  /** Take up to the batch cap from the front of the queue, splitting an oversized chunk when needed. */
  private takeBatch(): Uint8Array {
    const parts: Uint8Array[] = [];
    let total = 0;
    while (this.pending.length) {
      const next = this.pending[0]!;
      const room = this.maxBatchBytes - total;
      if (next.length <= room) {
        parts.push(next);
        total += next.length;
        this.pending.shift();
      } else {
        parts.push(next.slice(0, room));
        total += room;
        this.pending[0] = next.slice(room);
      }
      if (total >= this.maxBatchBytes) break;
    }
    this.pendingBytes -= total;
    if (parts.length === 1) return parts[0]!;
    const merged = new Uint8Array(total);
    let offset = 0;
    for (const part of parts) {
      merged.set(part, offset);
      offset += part.length;
    }
    return merged;
  }
}
