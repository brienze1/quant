import { useEffect, useRef } from "react";
import "@xterm/xterm/css/xterm.css";
import type { Session, Config } from "../types";
import { terminalIO } from "../terminal/terminalInput";
import {
  attachTerminal,
  buildTheme,
  detachTerminal,
  type TermEntry,
} from "../terminal/terminalRegistry";
import { useTheme } from "../theme";

interface TerminalPaneProps {
  session: Session;
  isArchived: boolean;
  onStart: (id: string, rows: number, cols: number) => void;
  onResume: (id: string, rows: number, cols: number) => void;
  termConfig: Config | null;
  /** Expose auto-scroll state to parent */
  autoScroll: boolean;
  onAutoScrollChange: (value: boolean) => void;
}

export function TerminalPane({
  session,
  isArchived,
  onStart,
  onResume,
  termConfig,
  autoScroll,
  onAutoScrollChange,
}: TerminalPaneProps) {
  const { theme } = useTheme();
  const tc = theme.colors;

  const wrapperRef = useRef<HTMLDivElement>(null);
  const termContainerRef = useRef<HTMLDivElement>(null);
  const thumbRef = useRef<HTMLDivElement>(null);
  // The session's terminal while this pane shows it. The terminal itself is
  // owned by the registry and outlives the pane — see terminalRegistry.ts.
  const entryRef = useRef<TermEntry | null>(null);
  const sessionIdRef = useRef(session.id);
  const autoScrollRef = useRef(autoScroll);
  const themeRef = useRef(tc);
  const onAutoScrollChangeRef = useRef(onAutoScrollChange);

  sessionIdRef.current = session.id;
  autoScrollRef.current = autoScroll;
  themeRef.current = tc;
  onAutoScrollChangeRef.current = onAutoScrollChange;
  if (entryRef.current) entryRef.current.autoScroll = autoScroll;

  useEffect(() => {
    if (!termConfig) return;
    const container = termContainerRef.current;
    if (!container) return;

    const entry = attachTerminal(
      session,
      isArchived,
      termConfig,
      buildTheme(themeRef.current as unknown as Record<string, string>, isArchived),
      container,
    );
    entryRef.current = entry;
    entry.autoScroll = autoScrollRef.current;
    const { term, fit } = entry;
    let alive = true;
    const cleanups: (() => void)[] = [];

    // Size the grid to this pane. If it differs from the size the terminal
    // had, xterm reflows and its onResize tells the PTY, so the agent redraws
    // at the new width — exactly what a resized native terminal does.
    try {
      fit.fit();
    } catch {
      // Pane not laid out yet; the ResizeObserver below fits it once it is.
    }
    // The PTY may still be at a size from before (or have never heard one):
    // sync it explicitly. terminalIO drops it when it is already current.
    if (!isArchived) terminalIO.sendResize(session.id, term.rows, term.cols);
    term.refresh(0, term.rows - 1);
    if (autoScrollRef.current) term.scrollToBottom();

    const syncAutoScroll = (isAtBottom: boolean) => {
      if (!isAtBottom && autoScrollRef.current) {
        autoScrollRef.current = false;
        entry.autoScroll = false;
        onAutoScrollChangeRef.current(false);
      }
      if (isAtBottom && !autoScrollRef.current) {
        autoScrollRef.current = true;
        entry.autoScroll = true;
        onAutoScrollChangeRef.current(true);
      }
    };

    // Hide native scrollbar: push xterm-viewport 20px wider so the scrollbar
    // falls outside .xterm which has overflow:hidden — then overlay custom thumb
    const viewport = term.element?.querySelector(".xterm-viewport") as HTMLElement | null;
    const updateThumb = () => {
      const thumb = thumbRef.current;
      if (!viewport || !thumb) return;
      const ratio = viewport.clientHeight / viewport.scrollHeight;
      if (ratio >= 1) { thumb.style.display = "none"; return; }
      thumb.style.display = "block";
      thumb.style.height = `${Math.max(ratio * viewport.clientHeight, 24)}px`;
      thumb.style.top = `${(viewport.scrollTop / viewport.scrollHeight) * viewport.clientHeight}px`;
    };
    if (viewport) {
      viewport.style.width = "calc(100% + 20px)";
      viewport.addEventListener("scroll", updateThumb);
      const onWheel = () => {
        requestAnimationFrame(() => {
          if (!alive || entry.isWriting) return;
          const buf = term.buffer.active;
          syncAutoScroll(buf.viewportY >= buf.baseY);
        });
      };
      viewport.addEventListener("wheel", onWheel);
      cleanups.push(() => {
        viewport.removeEventListener("scroll", updateThumb);
        viewport.removeEventListener("wheel", onWheel);
      });
    }
    const thumbOnResize = term.onResize(updateThumb);
    const thumbOnLineFeed = term.onLineFeed(updateThumb);
    cleanups.push(() => thumbOnResize.dispose(), () => thumbOnLineFeed.dispose());
    updateThumb();

    // Touch scrolling: iOS never fires `wheel`, and xterm's scrollable
    // `.xterm-viewport` is a *sibling* of the touched `.xterm-screen`, so native
    // touch-panning finds no scrollable ancestor. Translate finger drags into
    // `scrollLines` on the terminal directly. Attach to `term.element` (the
    // `.xterm` div that contains `.xterm-screen`) so the listeners are torn down
    // with the terminal; they are removed again when this pane lets go of it.
    const isTouch = 'ontouchstart' in window || navigator.maxTouchPoints > 0;
    if (isTouch && term.element) {
      const touchTarget = term.element;
      // iOS WebKit will claim a vertical drag as a native scroll of xterm's
      // `.xterm-viewport` (it has `overflow-y: scroll`) and then deliver
      // non-cancelable touchmoves — so our handler nudges the buffer but WebKit
      // fights it and it reads as "doesn't scroll". Declaring `touch-action:none`
      // on the touch surface (the `.xterm` div + its viewport/screen children)
      // tells WebKit we own the gesture, so every touchmove reaches us cancelable
      // and `scrollLines` is the sole scroll mechanism (no native fight).
      touchTarget.style.touchAction = 'none';
      touchTarget.querySelectorAll<HTMLElement>('.xterm-viewport, .xterm-screen').forEach((el) => {
        el.style.touchAction = 'none';
      });
      let lastY = 0;
      // Accumulate fractional finger travel so small/slow drags (less than one
      // row of pixels) still scroll instead of being truncated to zero.
      let accum = 0;
      // Recent touchmove samples (position + timestamp), used at touchend to
      // derive a flick velocity for momentum scrolling. Pruned to the last
      // 100ms of travel so a long, slow drag doesn't skew the flick estimate.
      let samples: { t: number; y: number }[] = [];
      let momentumFrame: number | null = null;

      // Applies a raw pixel delta (already in "scroll" sign convention — see
      // onTouchMove) to the terminal: accumulates fractional row travel,
      // scrolls whole rows, and replicates the wheel handler's auto-scroll
      // toggle. Shared by plain dragging (onTouchMove) and the momentum loop
      // so both scroll identically.
      const applyDelta = (dyPx: number) => {
        accum += dyPx;
        const rowPx = term.element ? term.element.clientHeight / term.rows : 18;
        const rows = Math.trunc(accum / rowPx);
        if (rows === 0) return;
        // Retain the sub-row remainder for the next move.
        accum -= rows * rowPx;
        // TUI apps that own scrolling never move xterm's viewport, so scrollLines
        // is a silent no-op for them: claude code enables mouse tracking (wheel
        // becomes SGR mouse reports) and alt-screen apps have no scrollback (wheel
        // becomes arrow keys). Re-emit the finger travel as wheel events so
        // xterm's own wheel pipeline routes it exactly as it does on desktop.
        const appOwnsScroll =
          term.modes.mouseTrackingMode !== 'none' || term.buffer.active.type === 'alternate';
        if (appOwnsScroll) {
          const screenEl = term.element?.querySelector('.xterm-screen');
          if (screenEl) {
            for (let i = 0; i < Math.abs(rows); i++) {
              screenEl.dispatchEvent(
                new WheelEvent('wheel', {
                  deltaY: Math.sign(rows) * rowPx,
                  deltaMode: 0,
                  bubbles: true,
                  cancelable: true,
                })
              );
            }
          }
          return;
        }
        term.scrollLines(rows);
        // iOS never fires `wheel`, so replicate the wheel handler's
        // auto-scroll toggle here: pause the incoming-output snap-back while
        // the user reads scrollback, and restore it when they drag back to
        // the bottom. Read the terminal's CURRENT buffer position (post-scroll).
        const buf = term.buffer.active;
        const isAtBottom = buf.viewportY >= buf.baseY;
        syncAutoScroll(isAtBottom);
      };

      const cancelMomentum = () => {
        if (momentumFrame !== null) {
          cancelAnimationFrame(momentumFrame);
          momentumFrame = null;
        }
      };

      // Kicks off an iOS-like momentum loop after a flick. `v` is in px/ms,
      // already in the same sign convention as applyDelta's input. Decay is
      // time-normalized (per-16.7ms frame) so it feels the same on 120Hz and
      // 60Hz displays; the loop self-terminates once the terminal backing it
      // is disposed/replaced or the velocity decays below the stop threshold.
      const startMomentum = (initialV: number) => {
        let v = initialV;
        let lastFrameTime = performance.now();
        const step = (now: number) => {
          // Belt-and-braces: the pane let go of the terminal out from under
          // us (the cleanup's cancelMomentum should normally catch this first).
          if (!alive) {
            momentumFrame = null;
            return;
          }
          const dt = now - lastFrameTime;
          lastFrameTime = now;
          applyDelta(v * dt);
          v *= Math.pow(0.95, dt / 16.7);
          if (Math.abs(v) < 0.05) {
            momentumFrame = null;
            return;
          }
          momentumFrame = requestAnimationFrame(step);
        };
        momentumFrame = requestAnimationFrame(step);
      };

      const onTouchStart = (e: TouchEvent) => {
        // Finger down = grab: kill any in-flight momentum immediately.
        cancelMomentum();
        lastY = e.touches[0].clientY;
        accum = 0;
        samples = [];
      };
      const onTouchMove = (e: TouchEvent) => {
        const y = e.touches[0].clientY;
        // Finger DOWN (y increases) reveals earlier scrollback (scroll up).
        const dy = -(y - lastY);
        lastY = y;
        applyDelta(dy);
        const now = performance.now();
        samples.push({ t: now, y });
        while (samples.length > 0 && now - samples[0].t > 100) {
          samples.shift();
        }
        e.preventDefault();
      };
      const onTouchEnd = () => {
        const now = performance.now();
        while (samples.length > 0 && now - samples[0].t > 100) {
          samples.shift();
        }
        lastY = 0;
        accum = 0;
        const collected = samples;
        samples = [];
        if (collected.length < 2 || now - collected[collected.length - 1].t > 80) {
          // Too few samples, or the finger paused before lifting off — no flick.
          return;
        }
        const first = collected[0];
        const last = collected[collected.length - 1];
        const dt = last.t - first.t;
        if (dt <= 0) return;
        // Same sign convention as onTouchMove's dy: negate finger movement.
        let v = -((last.y - first.y) / dt);
        v = Math.max(-5, Math.min(5, v));
        if (Math.abs(v) > 0.3) {
          startMomentum(v);
        }
      };
      const onTouchCancel = () => {
        cancelMomentum();
        lastY = 0;
        accum = 0;
        samples = [];
      };
      touchTarget.addEventListener('touchstart', onTouchStart, { passive: true });
      touchTarget.addEventListener('touchmove', onTouchMove, { passive: false });
      touchTarget.addEventListener('touchend', onTouchEnd, { passive: true });
      touchTarget.addEventListener('touchcancel', onTouchCancel, { passive: true });
      cleanups.push(() => {
        cancelMomentum();
        touchTarget.removeEventListener('touchstart', onTouchStart);
        touchTarget.removeEventListener('touchmove', onTouchMove);
        touchTarget.removeEventListener('touchend', onTouchEnd);
        touchTarget.removeEventListener('touchcancel', onTouchCancel);
      });
    }


    // A session that is not running yet is started (or resumed) as soon as a
    // pane shows it, at that pane's grid size.
    if (!isArchived && (session.status === "idle" || session.status === "paused")) {
      const status = session.status;
      const timer = setTimeout(() => {
        if (!alive) return;
        try {
          fit.fit();
        } catch {
          // Keep the current grid size.
        }
        const { rows, cols } = term;
        if (status === "idle") onStart(session.id, rows, cols);
        else onResume(session.id, rows, cols);
      }, 100);
      cleanups.push(() => clearTimeout(timer));
    }

    return () => {
      alive = false;
      for (const c of cleanups.splice(0)) c();
      if (entryRef.current === entry) entryRef.current = null;
      // Off screen, not gone: the terminal keeps receiving output.
      detachTerminal(entry, container);
    };
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [session.id, isArchived, termConfig]);

  // Re-apply the xterm theme LIVE when the theme colors change, without
  // recreating the terminal (which would otherwise require closing/reopening
  // the session to pick up a theme switch).
  useEffect(() => {
    const entry = entryRef.current;
    if (!entry) return;
    entry.term.options.theme = buildTheme(tc as unknown as Record<string, string>, isArchived);
  }, [tc, isArchived]);

  useEffect(() => {
    const container = termContainerRef.current;
    if (!container) return;

    const observer = new ResizeObserver(() => {
      const entry = entryRef.current;
      if (entry) {
        try {
          entry.fit.fit();
          // Shrinking (e.g. the on-screen keyboard opening) keeps the scroll
          // offset fixed from the top of the buffer, so the visible rows can
          // end up showing old output instead of following the latest line.
          if (entry.autoScroll) entry.term.scrollToBottom();
        } catch {
          // Ignore fit errors during disposal.
        }
      }
    });

    observer.observe(container);
    return () => observer.disconnect();
  }, [session.id]);

  // Listen for refit events (e.g. after session restart)
  useEffect(() => {
    const handleRefit = () => {
      const entry = entryRef.current;
      if (entry && !entry.archived) {
        try {
          entry.fit.fit();
          const { rows, cols } = entry.term;
          terminalIO.sendResize(sessionIdRef.current, rows, cols);
        } catch {
          // Ignore fit errors during disposal.
        }
      }
    };
    window.addEventListener("terminal:refit", handleRefit);
    return () => window.removeEventListener("terminal:refit", handleRefit);
  }, []);

  // Live font-size updates (Cmd+=/Cmd+-/Cmd+0): mutate the existing terminal's
  // options in place rather than recreating it, then re-fit and let the PTY
  // know about the resulting row/col change.
  useEffect(() => {
    const handleFontSize = (e: Event) => {
      const size = (e as CustomEvent<number>).detail;
      const entry = entryRef.current;
      if (!entry || typeof size !== "number") return;
      const term = entry.term;
      term.options.fontSize = size;
      try {
        entry.fit.fit();
        if (!isArchived) {
          terminalIO.sendResize(sessionIdRef.current, term.rows, term.cols);
        }
      } catch {
        // Ignore fit errors during disposal.
      }
    };
    window.addEventListener("terminal:fontsize", handleFontSize);
    return () => window.removeEventListener("terminal:fontsize", handleFontSize);
  }, [isArchived]);

  return (
    <div ref={wrapperRef} className="flex-1 min-h-0 min-w-0" style={{ position: "relative" }}>
      <div
        ref={termContainerRef}
        style={{ position: "absolute", inset: 0, padding: "4px 0 0 4px" }}
      />
      {/* custom scrollbar track — transparent overlay, matches the Apple-style
          thin scrollbar treatment in style.css (track is transparent everywhere) */}
      <div style={{ position: "absolute", right: 0, top: 0, width: 4, height: "100%", backgroundColor: "transparent", pointerEvents: "none" }} />
      {/* custom scrollbar thumb — pill radius to match migrated overlay scrollbars */}
      <div
        ref={thumbRef}
        style={{ position: "absolute", right: 0, top: 0, width: 4, height: 24, backgroundColor: "var(--q-scrollbar-thumb)", borderRadius: 999, pointerEvents: "none", display: "none" }}
      />
    </div>
  );
}
