import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Drawer, Segmented, Table } from "antd";
import dayjs from "dayjs";
import { get, type Page, type Task, type UsageEvent } from "../api";
import { money, ms, num } from "../format";
import PageTitle from "../components/PageTitle";
import State from "../components/State";
import StatusText from "../components/StatusText";
import { useTheme } from "../useTheme";

const RANGES = [
  { label: "Last hour", value: 1 },
  { label: "Last 24 hours", value: 24 },
  { label: "Last 7 days", value: 24 * 7 },
];
const PAGE_SIZE = 20;
const MAX_CALLS = 200; // the most the API returns at once

// The calls of one task, newest first.
function Calls({ task }: { task: Task }) {
  const { data, isLoading } = useQuery({
    queryKey: ["task-calls", task.run_id],
    queryFn: () => get<Page<UsageEvent>>(`/usage/events?run_id=${task.run_id}&limit=${MAX_CALLS}`),
  });
  return (
    <>
      <p className="muted" style={{ marginTop: 0 }}>
        {`${money(task.cost_micros)} spent${task.cap_micros ? ` of ${money(task.cap_micros)}` : ""}. `}
        {task.stopped && "The cap stopped at least one call. Refused calls are not listed. "}
        {data && data.total > MAX_CALLS && `Showing the last ${MAX_CALLS} of ${num(data.total)} calls.`}
      </p>
      <Table
        rowKey="request_id"
        loading={isLoading}
        dataSource={data?.items}
        className="nowrap"
        scroll={{ x: "max-content" }}
        pagination={{ pageSize: PAGE_SIZE, hideOnSinglePage: true, showSizeChanger: false }}
        columns={[
          { title: "Time", dataIndex: "created_at", render: (v: string) => dayjs(v).format("MM-DD HH:mm:ss") },
          { title: "Status", dataIndex: "status", render: (s: number) => <StatusText status={s} /> },
          { title: "Model", dataIndex: "model" },
          {
            title: "Tokens in / out",
            align: "right",
            render: (_, e) => `${num(e.prompt_tokens)} / ${num(e.completion_tokens)}`,
          },
          { title: "Cost", dataIndex: "cost_micros", align: "right", render: (v: number) => money(v) },
          { title: "Latency", dataIndex: "latency_ms", align: "right", render: (v: number) => ms(v) },
        ]}
      />
    </>
  );
}

export default function Tasks() {
  const { palette } = useTheme();
  const [hours, setHours] = useState(24);
  const [page, setPage] = useState(1);
  const [open, setOpen] = useState<Task | null>(null);
  const { data, isLoading } = useQuery({
    queryKey: ["tasks", hours, page],
    queryFn: () => {
      const from = dayjs().subtract(hours, "hour").toISOString();
      return get<Page<Task>>(`/tasks?from=${from}&limit=${PAGE_SIZE}&offset=${(page - 1) * PAGE_SIZE}`);
    },
    refetchInterval: 10_000,
  });

  return (
    <>
      <PageTitle
        title="Tasks"
        extra={
          <Segmented
            options={RANGES}
            value={hours}
            onChange={(v) => {
              setHours(v);
              setPage(1);
            }}
          />
        }
      />
      <p className="muted" style={{ marginTop: 0 }}>
        Calls with the same X-Run-Id, or the same first user message, are one task. Set the cap per task in the API key.
      </p>
      <Table
        rowKey="run_id"
        loading={isLoading}
        dataSource={data?.items}
        className="nowrap"
        scroll={{ x: "max-content" }}
        onRow={(t) => ({ onClick: () => setOpen(t), style: { cursor: "pointer" } })}
        pagination={{
          current: page,
          pageSize: PAGE_SIZE,
          total: data?.total ?? 0,
          showSizeChanger: false,
          onChange: setPage,
          showTotal: (n) => `${num(n)} tasks`,
        }}
        columns={[
          {
            title: "Started",
            dataIndex: "started_at",
            render: (v: string) => <a>{dayjs(v).format("MM-DD HH:mm:ss")}</a>,
          },
          { title: "Last activity", dataIndex: "last_at", render: (v: string) => dayjs(v).format("MM-DD HH:mm:ss") },
          { title: "Key", dataIndex: "key_prefix", render: (v: string) => <span className="mono">{v}…</span> },
          { title: "Calls", dataIndex: "requests", align: "right", render: num },
          {
            title: "Tokens in / out",
            align: "right",
            render: (_, t) => `${num(t.tokens_in)} / ${num(t.tokens_out)}`,
          },
          { title: "Cost", dataIndex: "cost_micros", align: "right", render: (v: number) => money(v) },
          {
            title: "Cap",
            dataIndex: "cap_micros",
            align: "right",
            render: (v: number) => (v === 0 ? <span className="muted">none</span> : money(v)),
          },
          {
            title: "State",
            dataIndex: "stopped",
            render: (stopped: boolean) =>
              stopped ? <State label="Stopped by cap" color={palette.warn} /> : <State label="OK" color={palette.ok} />,
          },
        ]}
      />
      <Drawer title="Task" open={!!open} onClose={() => setOpen(null)} size={760} destroyOnHidden>
        {open && <Calls task={open} />}
      </Drawer>
    </>
  );
}
