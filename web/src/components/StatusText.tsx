import { useTheme } from "../useTheme";

// The HTTP status of a request with a small marker. Success stays quiet; 4xx is amber and 5xx red.
export default function StatusText({ status, code }: { status: number; code?: string }) {
  const { palette } = useTheme();
  const cancelled = status === 499; // the client went away, so nothing failed
  const color = status < 400 || cancelled ? undefined : status < 500 ? palette.warn : palette.err;
  return (
    <span className="status num" style={{ color }}>
      <i style={{ background: color ?? palette.edge }} />
      {cancelled ? "cancelled" : status}
      {code && <span className="mono">{code}</span>}
    </span>
  );
}
