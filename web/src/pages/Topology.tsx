import PageTitle from "../components/PageTitle";
import { EmptyState, ErrorState, LoadingState } from "../components/States";
import TopologyGraph from "../components/TopologyGraph";
import { useTopology } from "../components/useTopology";

export default function Topology() {
  const { data, isLoading, isError, error, refetch } = useTopology();
  return (
    <>
      <PageTitle title="Topology" />
      {isError ? (
        <ErrorState error={error} onRetry={() => refetch()} />
      ) : isLoading || !data ? (
        <LoadingState rows={8} />
      ) : data.providers.length === 0 ? (
        <div className="panel">
          <EmptyState title="No providers yet" hint="Add a provider under Providers & models and it appears here." />
        </div>
      ) : (
        <div className="panel">
          <div className="topology-wrap">
            <TopologyGraph data={data} />
          </div>
          <div className="panel-note">
            A thicker line means more requests in the last 5 seconds. The numbers are for this gateway instance.
          </div>
        </div>
      )}
    </>
  );
}
