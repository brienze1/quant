import { Terminal, type ITheme, type ITerminalOptions } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import type { Session, Config } from "../types";
import * as api from "../api";
import { terminalIO } from "./terminalInput";
import { getLiveFontSize } from "./fontSize";

// Session terminals OUTLIVE the views that show them.
//
// TerminalPane used to create an xterm on mount and dispose it on unmount, so
// every session-tab or workspace switch rebuilt the terminal by replaying the
// tail of the raw PTY byte stream. That replay cannot reproduce a TUI: Claude
// Code repaints with RELATIVE cursor moves ("up N lines, erase, redraw") that
// were computed against the screen as it stood at the time and at the width it
// had then. Replayed from an arbitrary cut point and at a different width they
// land on the wrong rows — orphaned "⎿" glyphs, blank gaps, half-erased
// blocks, and stray escape fragments like ";5;246m" where the cut split a
// sequence.
//
// The fix is the model every IDE terminal uses: the emulator lives with the
// process, the view only shows it. Each session owns one xterm here, fed by
// its own live "session:output" subscription whether or not it is on screen.
// Showing a session just moves the terminal's host element into the pane —
// no replay, no reparse, nothing for the TUI's cursor math to get wrong.
// Raw replay is now only the cold path: the first time a session is shown
// after launch, or after its terminal was evicted from the cache below.

/** Detached terminals kept alive beyond the ones on screen. Each holds its
 *  scrollback in memory, so the cache is bounded; the least recently shown
 *  is disposed first and falls back to the cold replay path next time. */
const MAX_DETACHED = 24;

export interface TermEntry {
  readonly sessionId: string;
  readonly archived: boolean;
  readonly term: Terminal;
  readonly fit: FitAddon;
  /** The element xterm was opened into. Moved between panes, never recreated. */
  readonly host: HTMLDivElement;
  /** Mirrors the pane's auto-scroll toggle; read by the output writer. */
  autoScroll: boolean;
  /** True while a write is being applied (the wheel handler ignores those). */
  isWriting: boolean;
}

interface InternalEntry extends TermEntry {
  attachedTo: HTMLElement | null;
  disposers: (() => void)[];
}

const entries = new Map<string, InternalEntry>();

export function buildTheme(
  tc: Record<string, string>,
  archived: boolean,
): ITheme {
  return {
    background: tc.termBg,
    foreground: tc.termFg,
    cursor: archived ? tc.bg : tc.termCursor,
    selectionBackground: tc.selectionBg,
    black: tc.termBlack,
    red: tc.termRed,
    green: tc.termGreen,
    yellow: tc.termYellow,
    blue: tc.termBlue,
    magenta: tc.termMagenta,
    cyan: tc.termCyan,
    white: tc.termWhite,
    brightBlack: tc.termBrightBlack,
    brightRed: tc.termBrightRed,
    brightGreen: tc.termBrightGreen,
    brightYellow: tc.termBrightYellow,
    brightBlue: tc.termBrightBlue,
    brightMagenta: tc.termBrightMagenta,
    brightCyan: tc.termBrightCyan,
    brightWhite: tc.termBrightWhite,
  };
}

function optionsFor(cfg: Config | null, archived: boolean): ITerminalOptions {
  return {
    cursorBlink: archived ? false : (cfg?.cursorBlink ?? true),
    cursorStyle: (cfg?.cursorStyle as "block" | "underline" | "bar") ?? "block",
    disableStdin: archived,
    fontFamily: cfg?.fontFamily
      ? `'${cfg.fontFamily}', 'Menlo', 'Monaco', monospace`
      : "'JetBrains Mono', 'Menlo', 'Monaco', monospace",
    fontSize: getLiveFontSize() ?? cfg?.fontSize ?? 13,
    lineHeight: cfg?.lineHeight ?? 1.2,
    scrollback: cfg?.scrollbackLines ?? 10000,
  };
}

/** Applies config + theme to a live terminal in place. Only touches options
 *  whose value actually changed: xterm re-measures and re-renders on every
 *  font option assignment, even an identical one. */
export function applyTerminalOptions(
  entry: TermEntry,
  cfg: Config | null,
  theme: ITheme,
): void {
  const next = { ...optionsFor(cfg, entry.archived), theme };
  const opts = entry.term.options as Record<string, unknown>;
  for (const [k, v] of Object.entries(next)) {
    if (k === "theme" ? JSON.stringify(opts[k]) !== JSON.stringify(v) : opts[k] !== v) {
      opts[k] = v;
    }
  }
}

function scrollIfFollowing(e: InternalEntry) {
  if (e.autoScroll && entries.get(e.sessionId) === e) e.term.scrollToBottom();
}

/** Writes `full` in chunks, yielding a frame between them so a large replay
 *  never blocks the renderer. */
function writeChunked(e: InternalEntry, full: string, onDone: () => void) {
  const chunkSize = 64 * 1024;
  let offset = 0;
  e.isWriting = true;
  const next = () => {
    if (entries.get(e.sessionId) !== e) return;
    if (offset >= full.length) {
      e.isWriting = false;
      onDone();
      return;
    }
    const piece = full.slice(offset, offset + chunkSize);
    offset += chunkSize;
    e.term.write(piece, () => requestAnimationFrame(next));
  };
  next();
}

/** Wires the data plane — replay, live output, exit notices, resync — once per
 *  terminal. It stays connected while the terminal is off screen, which is
 *  the whole point: the buffer is always current, so showing it is free. */
function connect(e: InternalEntry, session: Session) {
  const { term, sessionId } = e;

  if (e.archived) {
    api
      .getSessionOutput(sessionId)
      .then((output) => {
        if (entries.get(sessionId) !== e || !output) return;
        writeChunked(e, output, () => {
          term.write("\r\n\x1b[33m// archived session (read-only)\x1b[0m\r\n");
          scrollIfFollowing(e);
        });
      })
      .catch(() => {});
    return;
  }

  const onData = term.onData((data) => terminalIO.sendInput(sessionId, data));
  const onResize = term.onResize(({ rows, cols }) =>
    terminalIO.sendResize(sessionId, rows, cols),
  );
  e.disposers.push(() => onData.dispose(), () => onResize.dispose());

  // Live output that arrives while a replay is still being written is held
  // and flushed after it, so the two never interleave.
  let replaying = false;
  const liveQueue: string[] = [];

  const replay = (output: string, reset: boolean) => {
    if (entries.get(sessionId) !== e) return;
    if (reset) term.reset();
    replaying = true;
    writeChunked(e, output, () => {
      replaying = false;
      const queued = liveQueue.splice(0).join("");
      if (queued) live(queued);
      else scrollIfFollowing(e);
    });
  };

  const live = (data: string) => {
    e.isWriting = true;
    term.write(data, () => {
      e.isWriting = false;
      scrollIfFollowing(e);
    });
  };

  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const rt = (window as any)?.runtime;
  if (!rt?.EventsOn) return;

  e.disposers.push(
    rt.EventsOn("session:output", (d: { sessionId: string; data: string }) => {
      if (d.sessionId !== sessionId || entries.get(sessionId) !== e) return;
      if (replaying) liveQueue.push(d.data);
      else live(d.data);
    }),
    rt.EventsOn("session:exited", (d: { sessionId: string }) => {
      if (d.sessionId !== sessionId || entries.get(sessionId) !== e) return;
      term.write("\r\n\x1b[90m// session exited\x1b[0m\r\n");
    }),
  );

  // Remote-only recovery: the server emits `session:resync` after it had to
  // drop `session:output` events for a slow client (dropping mid-ANSI-stream
  // corrupts rendering). Re-fetch the buffer and repaint from scratch. Desktop
  // never receives this. `active` guards overlap; `queued` coalesces repeats.
  const resync = { active: false, queued: false };
  const startResync = () => {
    if (resync.active) {
      resync.queued = true;
      return;
    }
    resync.active = true;
    const finish = () => {
      resync.active = false;
      if (resync.queued && entries.get(sessionId) === e) {
        resync.queued = false;
        startResync();
      }
    };
    api
      .getSessionOutput(sessionId)
      .then((output) => {
        const go = () => {
          if (entries.get(sessionId) !== e) return;
          if (replaying) {
            requestAnimationFrame(go);
            return;
          }
          replay(output ?? "", true);
          finish();
        };
        go();
      })
      .catch(finish);
  };
  e.disposers.push(
    rt.EventsOn("session:resync", (d: { sessionIds: string[] }) => {
      if (d?.sessionIds?.includes(sessionId)) startResync();
    }),
  );

  // Cold path: a running session we have no terminal for yet. This is the
  // only time raw output is replayed on the desktop.
  if (session.status === "running") {
    replaying = true;
    api
      .getSessionOutput(sessionId)
      .then((output) => replay(output ?? "", false))
      .catch(() => {
        replaying = false;
        const queued = liveQueue.splice(0).join("");
        if (queued) live(queued);
      });
  }
}

function disposeEntry(e: InternalEntry) {
  if (entries.get(e.sessionId) === e) entries.delete(e.sessionId);
  for (const d of e.disposers.splice(0)) {
    try {
      d();
    } catch {
      // A failing unsubscribe must not keep the rest alive.
    }
  }
  if (!e.archived) terminalIO.dispose(e.sessionId);
  e.host.remove();
  e.term.dispose();
}

function evictDetached() {
  const detached = [...entries.values()].filter((e) => !e.attachedTo);
  // Map iteration order is LRU order: attach re-inserts at the end.
  for (let i = 0; i < detached.length - MAX_DETACHED; i++) {
    disposeEntry(detached[i]);
  }
}

/**
 * Shows the session's terminal inside `container`, creating it on first use.
 * An existing terminal is moved, not rebuilt: its buffer, scrollback, modes and
 * cursor survive, so a tab or workspace switch costs one DOM move and a refit.
 */
export function attachTerminal(
  session: Session,
  archived: boolean,
  cfg: Config | null,
  theme: ITheme,
  container: HTMLElement,
): TermEntry {
  let e = entries.get(session.id);
  if (e && e.archived !== archived) {
    // Archiving (or un-archiving) changes stdin and the data plane wholesale.
    disposeEntry(e);
    e = undefined;
  }

  if (e) {
    // Re-insert so Map order tracks recency for eviction.
    entries.delete(session.id);
    entries.set(session.id, e);
    e.attachedTo = container;
    container.appendChild(e.host);
    applyTerminalOptions(e, cfg, theme);
    return e;
  }

  const host = document.createElement("div");
  host.style.cssText = "width:100%;height:100%";
  container.appendChild(host);

  const term = new Terminal({ ...optionsFor(cfg, archived), theme, allowProposedApi: true });
  const fit = new FitAddon();
  term.loadAddon(fit);
  // open() measures the font, so the host must already be in the document.
  term.open(host);

  const created: InternalEntry = {
    sessionId: session.id,
    archived,
    term,
    fit,
    host,
    autoScroll: true,
    isWriting: false,
    attachedTo: container,
    disposers: [],
  };
  entries.set(session.id, created);
  connect(created, session);
  return created;
}

/** Takes the terminal off screen without touching its state. A no-op when the
 *  terminal has since been attached elsewhere (two panes, same session). */
export function detachTerminal(entry: TermEntry, container: HTMLElement): void {
  const e = entries.get(entry.sessionId);
  if (!e || e !== entry || e.attachedTo !== container) return;
  e.attachedTo = null;
  if (e.host.parentElement === container) container.removeChild(e.host);
  evictDetached();
}

/** Drops a session's terminal for good (e.g. the session was deleted). */
export function disposeTerminal(sessionId: string): void {
  const e = entries.get(sessionId);
  if (e) disposeEntry(e);
}
