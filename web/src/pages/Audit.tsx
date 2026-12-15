import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Select, Table, Tag } from "antd";
import dayjs from "dayjs";
import { get, type AuditEntry, type Page } from "../api";
import { num } from "../format";
import PageTitle from "../components/PageTitle";

const ACTION_GROUPS = [
  { value: "", label: "All actions" },
  { value: "key.", label: "API keys" },
  { value: "org.", label: "Organizations & balance" },
  { value: "project.", label: "Projects" },
  { value: "provider.", label: "Providers" },
  { value: "model.", label: "Models & routes" },
  { value: "price.", label: "Prices" },
];

// Pretty-prints the stored JSON snapshot of an object before/after a change.
function Json({ title, raw }: { title: string; raw: string | null }) {
  if (!raw)
    return (
      <div style={{ flex: 1 }}>
        <div className="muted">{title}</div>
        <span className="muted">—</span>
      </div>
    );
  let text = raw;
  try {
    text = JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    /* keep the raw text */
  }
  return (
    <div style={{ flex: 1, minWidth: 0 }}>
      <div className="muted" style={{ marginBottom: 4 }}>
        {title}
      </div>
      <pre className="json">{text}</pre>
    </div>
  );
}

export default function Audit() {
  const [action, setAction] = useState("");
  const [page, setPage] = useState(1);
  const pageSize = 20;
  const q = new URLSearchParams({ limit: String(pageSize), offset: String((page - 1) * pageSize) });
  if (action) q.set("action", action);
  const { data, isLoading } = useQuery({
    queryKey: ["audit", q.toString()],
    queryFn: () => get<Page<AuditEntry>>(`/audit?${q}`),
  });

  return (
    <>
      <PageTitle
        title="Audit Log"
        extra={
          <Select
            value={action}
            onChange={(v) => {
              setAction(v);
              setPage(1);
            }}
            options={ACTION_GROUPS}
            style={{ width: 220 }}
          />
        }
      />
      <Table
        rowKey="id"
        loading={isLoading}
        dataSource={data?.items}
        pagination={{
          current: page,
          pageSize,
          total: data?.total ?? 0,
          showSizeChanger: false,
          onChange: setPage,
          showTotal: (t) => `${num(t)} entries`,
        }}
        expandable={{
          rowExpandable: (e) => !!(e.before || e.after),
          expandedRowRender: (e) => (
            <div style={{ display: "flex", gap: 16 }}>
              <Json title="Before" raw={e.before} />
              <Json title="After" raw={e.after} />
            </div>
          ),
        }}
        columns={[
          {
            title: "Time",
            dataIndex: "created_at",
            width: 190,
            render: (v: string) => (
              <span style={{ whiteSpace: "nowrap" }}>{dayjs(v).format("YYYY-MM-DD HH:mm:ss")}</span>
            ),
          },
          { title: "Admin", dataIndex: "admin", width: 120 },
          { title: "Action", dataIndex: "action", render: (v: string) => <Tag color="purple">{v}</Tag> },
          { title: "Target", dataIndex: "target", render: (v: string) => <span className="mono">{v}</span> },
        ]}
      />
    </>
  );
}
