// A state as a small coloured dot and a word.
export default function State({ label, color }: { label: string; color: string }) {
  return (
    <span className="state">
      <span className="dot" style={{ background: color }} />
      {label}
    </span>
  );
}
