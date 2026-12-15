import { useQuery } from "@tanstack/react-query";
import { get, type Topology } from "../api";

// Polls the topology every 1.5 seconds; the numbers inside it describe the last few seconds, so it must stay fresh.
export function useTopology() {
  return useQuery({
    queryKey: ["topology"],
    queryFn: () => get<Topology>("/topology"),
    refetchInterval: 1500,
    staleTime: 0,
  });
}
