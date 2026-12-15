import type { ReactNode } from "react";

// Page heading with an optional area on the right for actions (buttons, filters).
export default function PageTitle({ title, extra }: { title: string; extra?: ReactNode }) {
  return (
    <div className="page-title">
      <h2>{title}</h2>
      <div>{extra}</div>
    </div>
  );
}
