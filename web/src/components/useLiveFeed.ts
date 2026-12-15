import { useEffect, useRef, useState } from "react";
import { streamEvents, type LiveEvent } from "../api";

const MAX_ROWS = 200;

// Subscribes to the live request stream. While paused, new requests are counted but not shown, so the list stands
// still for reading; resuming shows them all. The connection is re-opened with a growing delay if it drops.
export function useLiveFeed(paused: boolean) {
  const [events, setEvents] = useState<LiveEvent[]>([]); // newest first
  const [connected, setConnected] = useState(false);
  const [pending, setPending] = useState(0);
  const pausedRef = useRef(paused);
  const held = useRef<LiveEvent[]>([]);

  useEffect(() => {
    pausedRef.current = paused;
    if (!paused && held.current.length > 0) {
      const merged = held.current;
      held.current = [];
      setPending(0);
      setEvents((prev) => [...merged, ...prev].slice(0, MAX_ROWS));
    }
  }, [paused]);

  useEffect(() => {
    const ctl = new AbortController();
    let retry = 0;
    let seen = -1; // highest sequence number shown, so a reconnect backlog does not duplicate rows

    const onEvent = (e: LiveEvent) => {
      if (e.seq <= seen) return;
      seen = e.seq;
      retry = 0;
      setConnected(true);
      if (pausedRef.current) {
        held.current = [e, ...held.current].slice(0, MAX_ROWS);
        setPending(held.current.length);
      } else {
        setEvents((prev) => [e, ...prev].slice(0, MAX_ROWS));
      }
    };

    (async () => {
      while (!ctl.signal.aborted) {
        try {
          await streamEvents<LiveEvent>("/live/stream?backlog=40", onEvent, ctl.signal);
        } catch {
          // fall through to the retry below; an abort ends the loop
        }
        if (ctl.signal.aborted) return;
        setConnected(false);
        retry += 1;
        await new Promise((r) => setTimeout(r, Math.min(1000 * retry, 5000)));
      }
    })();
    return () => ctl.abort();
  }, []);

  return { events, connected, pending };
}
