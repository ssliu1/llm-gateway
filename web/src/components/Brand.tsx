// The mark is one request that can go to two providers. Same drawing as public/favicon.svg and docs/assets/logo.svg
// (which has a thin border, because GitHub also shows it on a dark page).
export default function Brand() {
  return (
    <div className="brand">
      <svg viewBox="0 0 32 32" width={22} height={22} aria-hidden="true">
        <rect width="32" height="32" rx="7" fill="var(--text)" />
        <path
          d="M5 16h7c6 0 4-7.5 10-7.5h5M12 16c6 0 4 7.5 10 7.5h5"
          fill="none"
          stroke="var(--bg)"
          strokeWidth="3.2"
          strokeLinecap="round"
        />
      </svg>
      LLM Gateway
    </div>
  );
}
