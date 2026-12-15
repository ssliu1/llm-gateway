import { App } from "antd";
import { useMutation, useQueryClient, type QueryKey } from "@tanstack/react-query";

// Wraps useMutation with the behaviour every form on the console needs: show the server's error message on failure,
// show a success toast, and refresh the listed queries afterwards.
export function useAction<TVars, TResult = unknown>(
  fn: (vars: TVars) => Promise<TResult>,
  opts: { success?: string; invalidate?: QueryKey[]; onDone?: (result: TResult) => void },
) {
  const { message } = App.useApp();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: fn,
    onSuccess: (result) => {
      if (opts.success) message.success(opts.success);
      opts.invalidate?.forEach((k) => qc.invalidateQueries({ queryKey: k }));
      opts.onDone?.(result);
    },
    onError: (e: Error) => message.error(e.message),
  });
}

// Converts a dollar amount typed by the user into integer micro-units, avoiding floating point drift.
export const toMicros = (dollars: number | null | undefined) => Math.round((dollars ?? 0) * 1_000_000);
