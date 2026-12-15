import { Space, Tag } from "antd";
import PageTitle from "../components/PageTitle";
import { EmptyState, ErrorState, LoadingState } from "../components/States";
import TopologyGraph from "../components/TopologyGraph";
import { useTopology } from "../components/useTopology";

export default function Topology() {
  const { data, isLoading, isError, error, refetch } = useTopology();
  return (
    <>
      <PageTitle
        title="Topology"
        extra={
          <Space size={4}>
            <Tag color="success">closed</Tag>
            <Tag color="warning">half-open</Tag>
            <Tag color="error">open</Tag>
          </Space>
        }
      />
      {isError ? (
        <ErrorState error={error} onRetry={() => refetch()} />
      ) : isLoading || !data ? (
        <LoadingState rows={8} />
      ) : data.providers.length === 0 ? (
        <div className="panel">
          <EmptyState title="No providers yet" hint="Add a provider under Providers & Models and it appears here." />
        </div>
      ) : (
        <div className="panel fade-in" style={{ padding: 20 }}>
          <TopologyGraph data={data} />
          <div className="muted" style={{ marginTop: 8, fontSize: 12.5 }}>
            Line width is the request rate of the last 5 seconds; colour is the circuit breaker state. Rates describe
            this gateway instance.
          </div>
        </div>
      )}
    </>
  );
}
