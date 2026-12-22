import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { App, Button, DatePicker, Input, Select, Table, Tabs } from "antd";
import { DownloadOutlined } from "@ant-design/icons";
import { Bar, BarChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import dayjs, { type Dayjs } from "dayjs";
import { downloadCsv, get, type Org, type Page, type SummaryRow, type UsageEvent } from "../api";
import { compact, money, ms, num } from "../format";
import ChartTip from "../components/ChartTip";
import PageTitle from "../components/PageTitle";
import RequestDrawer from "../components/RequestDrawer";
import StatusText from "../components/StatusText";
import { useTheme } from "../useTheme";

const GROUPS = [
  { value: "day", label: "By day" },
  { value: "hour", label: "By hour" },
  { value: "model", label: "By model" },
  { value: "key", label: "By API key" },
  { value: "project", label: "By project" },
  { value: "org", label: "By organization" },
  { value: "provider", label: "By provider" },
];

interface Filters {
  range: [Dayjs, Dayjs];
  org_id?: number;
  model?: string;
}

// Query-string pieces shared by every usage request.
function filterQuery(f: Filters) {
  const q = new URLSearchParams({
    from: f.range[0].startOf("day").toISOString(),
    to: f.range[1].endOf("day").add(1, "millisecond").toISOString(),
  });
  if (f.org_id) q.set("org_id", String(f.org_id));
  if (f.model) q.set("model", f.model);
  return q;
}

// Hours come as UTC timestamps; everything else is already a name or a date.
const groupLabel = (label: string) => (/T.*Z$/.test(label) ? dayjs(label).format("MM-DD HH:mm") : label);

function Summary({ filters }: { filters: Filters }) {
  const { message } = App.useApp();
  const { palette } = useTheme();
  const [groupBy, setGroupBy] = useState("day");
  const q = filterQuery(filters);
  q.set("group_by", groupBy);
  const { data, isLoading } = useQuery({
    queryKey: ["usage-summary", q.toString()],
    queryFn: () => get<SummaryRow[]>(`/usage/summary?${q}`),
  });

  return (
    <>
      <div className="toolbar">
        <Select value={groupBy} onChange={setGroupBy} options={GROUPS} style={{ width: 180 }} />
        <Button
          className="toolbar-end"
          icon={<DownloadOutlined />}
          onClick={() =>
            downloadCsv(`/usage/export.csv?${q}`, `usage-${groupBy}.csv`).catch((e: Error) => message.error(e.message))
          }
        >
          Export CSV
        </Button>
      </div>
      {data && data.length > 0 && (
        <div className="panel" style={{ marginBottom: 16 }}>
          <div className="panel-title">Requests</div>
          <div style={{ height: 220 }}>
            <ResponsiveContainer>
              <BarChart data={data} margin={{ top: 4, right: 20, bottom: 8, left: 4 }}>
                <CartesianGrid vertical={false} stroke={palette.grid} />
                <XAxis
                  dataKey="label"
                  tickFormatter={groupLabel}
                  tick={{ fontSize: 12, fill: palette.textMuted }}
                  tickLine={false}
                  tickMargin={8}
                  axisLine={{ stroke: palette.border }}
                  minTickGap={16}
                />
                <YAxis
                  allowDecimals={false}
                  tickFormatter={compact}
                  tick={{ fontSize: 12, fill: palette.textMuted }}
                  tickLine={false}
                  axisLine={false}
                  width={52}
                />
                <Tooltip
                  isAnimationActive={false}
                  cursor={{ fill: palette.grid }}
                  content={({ active, payload }) => {
                    const row = payload?.[0]?.payload as SummaryRow | undefined;
                    if (!active || !row) return null;
                    return (
                      <ChartTip
                        title={groupLabel(row.label)}
                        rows={[{ name: "Requests", color: palette.data, value: num(row.requests) }]}
                      />
                    );
                  }}
                />
                <Bar
                  dataKey="requests"
                  fill={palette.data}
                  maxBarSize={36}
                  radius={[3, 3, 0, 0]}
                  isAnimationActive={false}
                />
              </BarChart>
            </ResponsiveContainer>
          </div>
        </div>
      )}
      <Table
        rowKey="group"
        loading={isLoading}
        dataSource={data}
        pagination={{ pageSize: 20, hideOnSinglePage: true }}
        summary={(rows) => {
          const sum = (f: (r: SummaryRow) => number) => rows.reduce((a, r) => a + f(r), 0);
          if (rows.length === 0) return null;
          return (
            <Table.Summary.Row style={{ fontWeight: 600 }}>
              <Table.Summary.Cell index={0}>Total</Table.Summary.Cell>
              <Table.Summary.Cell index={1} align="right">
                {num(sum((r) => r.requests))}
              </Table.Summary.Cell>
              <Table.Summary.Cell index={2} align="right">
                {num(sum((r) => r.cached_requests))}
              </Table.Summary.Cell>
              <Table.Summary.Cell index={3} align="right">
                {num(sum((r) => r.errors))}
              </Table.Summary.Cell>
              <Table.Summary.Cell index={4} align="right">
                {num(sum((r) => r.tokens_in))}
              </Table.Summary.Cell>
              <Table.Summary.Cell index={5} align="right">
                {num(sum((r) => r.tokens_in_cached))}
              </Table.Summary.Cell>
              <Table.Summary.Cell index={6} align="right">
                {num(sum((r) => r.tokens_out))}
              </Table.Summary.Cell>
              <Table.Summary.Cell index={7} align="right">
                {money(sum((r) => r.cost_micros))}
              </Table.Summary.Cell>
              <Table.Summary.Cell index={8} />
            </Table.Summary.Row>
          );
        }}
        columns={[
          { title: "Group", dataIndex: "label", render: groupLabel },
          { title: "Requests", dataIndex: "requests", align: "right", render: num },
          { title: "Cached", dataIndex: "cached_requests", align: "right", render: num },
          {
            title: "Errors",
            dataIndex: "errors",
            align: "right",
            render: (v: number) => (v > 0 ? <span style={{ color: "var(--err)" }}>{num(v)}</span> : 0),
          },
          { title: "Input tokens", dataIndex: "tokens_in", align: "right", render: num },
          { title: "Cached input", dataIndex: "tokens_in_cached", align: "right", render: num },
          { title: "Output tokens", dataIndex: "tokens_out", align: "right", render: num },
          { title: "Cost", dataIndex: "cost_micros", align: "right", render: (v: number) => money(v) },
          { title: "Avg latency", dataIndex: "avg_latency_ms", align: "right", render: (v: number) => ms(v) },
        ]}
      />
    </>
  );
}

function Events({ filters }: { filters: Filters }) {
  const [result, setResult] = useState("");
  const [page, setPage] = useState(1);
  const [detail, setDetail] = useState<string | null>(null);
  const pageSize = 20;
  const q = filterQuery(filters);
  if (result) q.set("result", result);
  q.set("limit", String(pageSize));
  q.set("offset", String((page - 1) * pageSize));
  const { data, isLoading } = useQuery({
    queryKey: ["usage-events", q.toString()],
    queryFn: () => get<Page<UsageEvent>>(`/usage/events?${q}`),
  });

  return (
    <>
      <Select
        value={result}
        onChange={(v) => {
          setResult(v);
          setPage(1);
        }}
        style={{ width: 180, marginBottom: 12 }}
        options={[
          { value: "", label: "All requests" },
          { value: "ok", label: "Successful" },
          { value: "error", label: "Errors" },
          { value: "cached", label: "Cache hits" },
        ]}
      />
      <Table
        rowKey="request_id"
        loading={isLoading}
        dataSource={data?.items}
        className="nowrap"
        scroll={{ x: "max-content" }}
        pagination={{
          current: page,
          pageSize,
          total: data?.total ?? 0,
          showSizeChanger: false,
          onChange: setPage,
          showTotal: (t) => `${num(t)} requests`,
        }}
        columns={[
          {
            title: "Time",
            dataIndex: "created_at",
            width: 160,
            render: (v: string) => dayjs(v).format("MM-DD HH:mm:ss"),
          },
          {
            title: "Status",
            dataIndex: "status",
            width: 110,
            render: (s: number) => <StatusText status={s} />,
          },
          { title: "Key", dataIndex: "key_prefix", render: (v: string) => <span className="mono">{v}…</span> },
          { title: "Model", dataIndex: "model" },
          {
            title: "Provider",
            dataIndex: "provider",
            render: (v: string, e) =>
              e.cached ? <span className="muted">cache</span> : v || <span className="muted">—</span>,
          },
          {
            title: "Tokens in/out",
            align: "right",
            render: (_, e) => `${num(e.prompt_tokens)} / ${num(e.completion_tokens)}`,
          },
          { title: "Cost", dataIndex: "cost_micros", align: "right", render: (v: number) => money(v) },
          { title: "TTFT", dataIndex: "ttft_ms", align: "right", render: (v: number) => (v ? ms(v) : "—") },
          { title: "Latency", dataIndex: "latency_ms", align: "right", render: (v: number) => ms(v) },
          {
            title: "Request ID",
            dataIndex: "request_id",
            render: (v: string) => (
              <a className="mono" onClick={() => setDetail(v)}>
                {v}
              </a>
            ),
          },
        ]}
      />
      <RequestDrawer requestId={detail} onClose={() => setDetail(null)} />
    </>
  );
}

export default function Usage() {
  const [filters, setFilters] = useState<Filters>({ range: [dayjs().subtract(6, "day"), dayjs()] });
  const orgs = useQuery({ queryKey: ["orgs"], queryFn: () => get<Org[]>("/orgs") });

  return (
    <>
      <PageTitle title="Usage" />
      <div className="toolbar">
        <DatePicker.RangePicker
          allowClear={false}
          value={filters.range}
          onChange={(v) => v && v[0] && v[1] && setFilters({ ...filters, range: [v[0], v[1]] })}
          presets={[
            { label: "Today", value: [dayjs(), dayjs()] },
            { label: "Last 7 days", value: [dayjs().subtract(6, "day"), dayjs()] },
            { label: "Last 30 days", value: [dayjs().subtract(29, "day"), dayjs()] },
          ]}
        />
        <Select
          allowClear
          placeholder="All organizations"
          style={{ width: 200 }}
          value={filters.org_id}
          onChange={(v) => setFilters({ ...filters, org_id: v })}
          options={(orgs.data ?? []).map((o) => ({ value: o.id, label: o.name }))}
        />
        <Input.Search
          allowClear
          placeholder="Model alias"
          style={{ width: 200 }}
          onSearch={(v) => setFilters({ ...filters, model: v || undefined })}
        />
      </div>
      <Tabs
        items={[
          { key: "summary", label: "Summary", children: <Summary filters={filters} /> },
          { key: "events", label: "Requests", children: <Events filters={filters} /> },
        ]}
      />
    </>
  );
}
