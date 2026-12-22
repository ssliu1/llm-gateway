import { Component, type ErrorInfo, type ReactNode } from "react";
import { Button, Skeleton } from "antd";

// Loading placeholder shaped like a panel, so the layout does not jump when data arrives.
export function LoadingState({ rows = 6 }: { rows?: number }) {
  return (
    <div className="panel" style={{ padding: 20 }}>
      <Skeleton active paragraph={{ rows }} />
    </div>
  );
}

// Nothing to show yet: what is missing and what to do about it.
export function EmptyState({ title, hint, action }: { title: string; hint?: string; action?: ReactNode }) {
  return (
    <div className="empty">
      <b>{title}</b>
      {hint && <div className="muted">{hint}</div>}
      {action}
    </div>
  );
}

// Shown when a request failed: the server's message in plain words and a retry button.
export function ErrorState({ error, onRetry }: { error: unknown; onRetry?: () => void }) {
  return (
    <div className="panel">
      <EmptyState
        title="Could not load this data"
        hint={error instanceof Error ? error.message : "Something went wrong"}
        action={onRetry && <Button onClick={onRetry}>Try again</Button>}
      />
    </div>
  );
}

// Catches render errors so one broken page shows a message instead of a blank screen.
export class ErrorBoundary extends Component<{ children: ReactNode }, { error: Error | null }> {
  state = { error: null as Error | null };
  static getDerivedStateFromError(error: Error) {
    return { error };
  }
  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error("console render error", error, info.componentStack);
  }
  render() {
    if (!this.state.error) return this.props.children;
    return <ErrorState error={this.state.error} onRetry={() => this.setState({ error: null })} />;
  }
}
