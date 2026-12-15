import { Component, type ErrorInfo, type ReactNode } from "react";
import { Button, Empty, Result, Skeleton } from "antd";
import { ReloadOutlined } from "@ant-design/icons";

// Loading placeholder shaped like a page of cards, so the layout does not jump when data arrives.
export function LoadingState({ rows = 6 }: { rows?: number }) {
  return (
    <div className="panel fade-in" style={{ padding: 24 }}>
      <Skeleton active paragraph={{ rows }} />
    </div>
  );
}

// Shown when a request failed; the server message is displayed in plain words with a retry button.
export function ErrorState({ error, onRetry }: { error: unknown; onRetry?: () => void }) {
  const message = error instanceof Error ? error.message : "Something went wrong";
  return (
    <div className="panel fade-in">
      <Result
        status="warning"
        title="Could not load this data"
        subTitle={message}
        extra={
          onRetry && (
            <Button icon={<ReloadOutlined />} onClick={onRetry}>
              Try again
            </Button>
          )
        }
      />
    </div>
  );
}

export function EmptyState({ title, hint, action }: { title: string; hint?: string; action?: ReactNode }) {
  return (
    <Empty
      image={Empty.PRESENTED_IMAGE_SIMPLE}
      description={
        <div>
          <div style={{ fontWeight: 600 }}>{title}</div>
          {hint && <div className="muted">{hint}</div>}
        </div>
      }
      style={{ padding: "36px 0" }}
    >
      {action}
    </Empty>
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
