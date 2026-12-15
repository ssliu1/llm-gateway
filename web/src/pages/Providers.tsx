import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Badge, Button, Form, Input, InputNumber, Modal, Select, Space, Switch, Table, Tabs, Tag, Tooltip } from "antd";
import { MinusCircleOutlined, PlusOutlined } from "@ant-design/icons";
import dayjs from "dayjs";
import { get, patch, post, put, type Model, type Price, type Provider } from "../api";
import { money } from "../format";
import { toMicros, useAction } from "../components/hooks";
import PageTitle from "../components/PageTitle";

const KINDS = [
  { value: "openai_compat", label: "OpenAI-compatible" },
  { value: "anthropic", label: "Anthropic" },
  { value: "mock", label: "Mock (testing)" },
];

const BREAKER_COLOR: Record<string, string> = { closed: "green", half_open: "gold", open: "red" };

// ---------- Providers ----------

function Providers() {
  const { data, isLoading } = useQuery({
    queryKey: ["providers"],
    queryFn: () => get<Provider[]>("/providers"),
    refetchInterval: 10_000, // health status changes on its own
  });
  const [editing, setEditing] = useState<Provider | "new" | null>(null);
  const [form] = Form.useForm();

  const save = useAction(
    (v: { name?: string; kind?: string; base_url: string; secret?: string }) =>
      editing === "new"
        ? post("/providers", v)
        : // The credential is write-only: an empty field means "keep the current one".
          patch(`/providers/${(editing as Provider).id}`, {
            base_url: v.base_url,
            ...(v.secret ? { secret: v.secret } : {}),
          }),
    { success: "Provider saved", invalidate: [["providers"]], onDone: () => setEditing(null) },
  );
  const toggle = useAction(
    (v: { id: number; enabled: boolean }) => patch(`/providers/${v.id}`, { enabled: v.enabled }),
    {
      success: "Provider updated",
      invalidate: [["providers"]],
    },
  );

  const openEditor = (p: Provider | "new") => {
    setEditing(p);
    form.resetFields();
    if (p !== "new") form.setFieldsValue({ base_url: p.base_url });
  };

  return (
    <>
      <div style={{ marginBottom: 12, textAlign: "right" }}>
        <Button type="primary" icon={<PlusOutlined />} onClick={() => openEditor("new")}>
          New provider
        </Button>
      </div>
      <Table
        rowKey="id"
        loading={isLoading}
        dataSource={data}
        pagination={false}
        scroll={{ x: 900 }}
        columns={[
          { title: "Name", dataIndex: "name", render: (v) => <b>{v}</b> },
          {
            title: "Type",
            dataIndex: "kind",
            render: (v: string) => <Tag>{KINDS.find((k) => k.value === v)?.label ?? v}</Tag>,
          },
          { title: "Base URL", dataIndex: "base_url", render: (v: string) => <span className="mono">{v}</span> },
          {
            title: "Credential",
            dataIndex: "has_secret",
            render: (v: boolean) => (v ? <Tag color="green">encrypted</Tag> : <span className="muted">none</span>),
          },
          {
            title: "Health",
            render: (_, p) => (
              <Space>
                <Tooltip
                  title={
                    p.probe_error ||
                    (p.probed_at ? `last probe ${dayjs(p.probed_at).format("HH:mm:ss")}` : "no probe yet")
                  }
                >
                  <Badge
                    status={p.probe_ok === null ? "default" : p.probe_ok ? "success" : "error"}
                    text={p.probe_ok === null ? "unknown" : p.probe_ok ? `${p.probe_latency_ms} ms` : "down"}
                  />
                </Tooltip>
                <Tag color={BREAKER_COLOR[p.breaker] ?? "default"}>breaker: {p.breaker}</Tag>
              </Space>
            ),
          },
          {
            title: "Enabled",
            dataIndex: "enabled",
            render: (on: boolean, p) => (
              <Switch checked={on} onChange={(v) => toggle.mutate({ id: p.id, enabled: v })} />
            ),
          },
          {
            title: "",
            render: (_, p) => (
              <Button size="small" onClick={() => openEditor(p)}>
                Edit
              </Button>
            ),
          },
        ]}
      />
      <Modal
        title={editing === "new" ? "New provider" : `Edit ${(editing as Provider | null)?.name ?? ""}`}
        open={editing !== null}
        onCancel={() => setEditing(null)}
        onOk={() => form.submit()}
        confirmLoading={save.isPending}
        destroyOnHidden
      >
        <Form form={form} layout="vertical" onFinish={(v) => save.mutate(v)} preserve={false}>
          {editing === "new" && (
            <>
              <Form.Item name="name" label="Name" rules={[{ required: true }]}>
                <Input />
              </Form.Item>
              <Form.Item name="kind" label="Type" rules={[{ required: true }]}>
                <Select options={KINDS} />
              </Form.Item>
            </>
          )}
          <Form.Item
            name="base_url"
            label="Base URL"
            rules={[{ required: true, pattern: /^https?:\/\//, message: "Must start with http:// or https://" }]}
          >
            <Input placeholder="https://api.openai.com" />
          </Form.Item>
          <Form.Item
            name="secret"
            label="API key / credential"
            extra={
              editing === "new"
                ? "Stored encrypted (AES-GCM). It is never shown again."
                : "Leave blank to keep the current credential."
            }
          >
            <Input.Password autoComplete="new-password" />
          </Form.Item>
        </Form>
      </Modal>
    </>
  );
}

// ---------- Models and routes ----------

interface RouteForm {
  provider_id: number;
  upstream_model: string;
  priority: number;
  weight: number;
  enabled: boolean;
}

function Models() {
  const { data, isLoading } = useQuery({ queryKey: ["models"], queryFn: () => get<Model[]>("/models") });
  const providers = useQuery({ queryKey: ["providers"], queryFn: () => get<Provider[]>("/providers") });
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<Model | null>(null);
  const [createForm] = Form.useForm();
  const [routesForm] = Form.useForm<{ routes: RouteForm[] }>();

  const create = useAction((v: { alias: string; description?: string }) => post("/models", v), {
    success: "Model created",
    invalidate: [["models"]],
    onDone: () => setCreating(false),
  });
  const saveRoutes = useAction((v: { routes?: RouteForm[] }) => put(`/models/${editing!.id}/routes`, v.routes ?? []), {
    success: "Routes saved. The gateway applies them within seconds.",
    invalidate: [["models"]],
    onDone: () => setEditing(null),
  });

  const providerOptions = (providers.data ?? []).map((p) => ({ value: p.id, label: p.name }));

  return (
    <>
      <div style={{ marginBottom: 12, textAlign: "right" }}>
        <Button type="primary" icon={<PlusOutlined />} onClick={() => setCreating(true)}>
          New model alias
        </Button>
      </div>
      <Table
        rowKey="id"
        loading={isLoading}
        dataSource={data}
        pagination={false}
        columns={[
          { title: "Alias (what clients request)", dataIndex: "alias", render: (v) => <b className="mono">{v}</b> },
          {
            title: "Description",
            dataIndex: "description",
            render: (v: string) => v || <span className="muted">—</span>,
          },
          {
            title: "Routing (priority → provider · upstream model · weight)",
            dataIndex: "routes",
            render: (routes: Model["routes"]) =>
              routes.length === 0 ? (
                <Tag color="red">no routes</Tag>
              ) : (
                <Space size={[4, 4]} wrap>
                  {routes.map((r) => (
                    <Tag
                      key={r.id}
                      color={r.enabled ? (r.priority === 0 ? "blue" : "default") : undefined}
                      style={r.enabled ? undefined : { textDecoration: "line-through" }}
                    >
                      P{r.priority} · {r.provider_name} · {r.upstream_model} · w{r.weight}
                    </Tag>
                  ))}
                </Space>
              ),
          },
          {
            title: "",
            render: (_, m) => (
              <Button
                size="small"
                onClick={() => {
                  setEditing(m);
                  routesForm.setFieldsValue({
                    routes: m.routes.map((r) => ({
                      provider_id: r.provider_id,
                      upstream_model: r.upstream_model,
                      priority: r.priority,
                      weight: r.weight,
                      enabled: r.enabled,
                    })),
                  });
                }}
              >
                Edit routes
              </Button>
            ),
          },
        ]}
      />

      <Modal
        title="New model alias"
        open={creating}
        onCancel={() => setCreating(false)}
        onOk={() => createForm.submit()}
        confirmLoading={create.isPending}
        destroyOnHidden
      >
        <Form form={createForm} layout="vertical" onFinish={(v) => create.mutate(v)} preserve={false}>
          <Form.Item name="alias" label="Alias" rules={[{ required: true }]}>
            <Input placeholder="e.g. chat-default" />
          </Form.Item>
          <Form.Item name="description" label="Description">
            <Input />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        title={`Routes · ${editing?.alias ?? ""}`}
        width={820}
        open={!!editing}
        onCancel={() => setEditing(null)}
        onOk={() => routesForm.submit()}
        confirmLoading={saveRoutes.isPending}
        destroyOnHidden
      >
        <p className="muted">
          Lower priority numbers are tried first. Providers in the same priority group share traffic by weight; the next
          group is used for failover.
        </p>
        <Form form={routesForm} layout="vertical" onFinish={(v) => saveRoutes.mutate(v)} preserve={false}>
          <Form.List name="routes">
            {(fields, { add, remove }) => (
              <>
                {fields.map((f) => (
                  <Space key={f.key} align="start" style={{ display: "flex" }}>
                    <Form.Item name={[f.name, "provider_id"]} rules={[{ required: true }]}>
                      <Select style={{ width: 170 }} placeholder="Provider" options={providerOptions} />
                    </Form.Item>
                    <Form.Item name={[f.name, "upstream_model"]} rules={[{ required: true }]}>
                      <Input style={{ width: 200 }} placeholder="Upstream model" />
                    </Form.Item>
                    <Form.Item name={[f.name, "priority"]} initialValue={0}>
                      <InputNumber min={0} addonBefore="Priority" style={{ width: 140 }} />
                    </Form.Item>
                    <Form.Item name={[f.name, "weight"]} initialValue={1}>
                      <InputNumber min={1} addonBefore="Weight" style={{ width: 130 }} />
                    </Form.Item>
                    <Form.Item name={[f.name, "enabled"]} valuePropName="checked" initialValue={true}>
                      <Switch />
                    </Form.Item>
                    <MinusCircleOutlined onClick={() => remove(f.name)} style={{ marginTop: 9, color: "var(--err)" }} />
                  </Space>
                ))}
                <Button
                  type="dashed"
                  icon={<PlusOutlined />}
                  onClick={() => add({ priority: 0, weight: 1, enabled: true })}
                >
                  Add route
                </Button>
              </>
            )}
          </Form.List>
        </Form>
      </Modal>
    </>
  );
}

// ---------- Prices ----------

function Prices() {
  const { data, isLoading } = useQuery({ queryKey: ["prices"], queryFn: () => get<Price[]>("/prices") });
  const providers = useQuery({ queryKey: ["providers"], queryFn: () => get<Provider[]>("/providers") });
  const [open, setOpen] = useState(false);
  const [form] = Form.useForm();
  const create = useAction(
    (v: { provider_id: number; upstream_model: string; input: number; output: number }) =>
      post("/prices", {
        provider_id: v.provider_id,
        upstream_model: v.upstream_model,
        input_per_mtok_micros: toMicros(v.input),
        output_per_mtok_micros: toMicros(v.output),
      }),
    { success: "Price added", invalidate: [["prices"]], onDone: () => setOpen(false) },
  );

  return (
    <>
      <div style={{ marginBottom: 12, textAlign: "right" }}>
        <Button type="primary" icon={<PlusOutlined />} onClick={() => setOpen(true)}>
          New price
        </Button>
      </div>
      <p className="muted" style={{ marginTop: 0 }}>
        Prices are per million tokens. A new row takes effect immediately; older rows stay as history.
      </p>
      <Table
        rowKey="id"
        loading={isLoading}
        dataSource={data}
        pagination={{ pageSize: 15, hideOnSinglePage: true }}
        columns={[
          { title: "Provider", dataIndex: "provider_name" },
          {
            title: "Upstream model",
            dataIndex: "upstream_model",
            render: (v: string) => <span className="mono">{v}</span>,
          },
          {
            title: "Input / 1M tokens",
            dataIndex: "input_per_mtok_micros",
            align: "right",
            render: (v: number) => money(v),
          },
          {
            title: "Output / 1M tokens",
            dataIndex: "output_per_mtok_micros",
            align: "right",
            render: (v: number) => money(v),
          },
          {
            title: "Effective from",
            dataIndex: "effective_from",
            render: (v: string) => dayjs(v).format("YYYY-MM-DD HH:mm"),
          },
        ]}
      />
      <Modal
        title="New price"
        open={open}
        onCancel={() => setOpen(false)}
        onOk={() => form.submit()}
        confirmLoading={create.isPending}
        destroyOnHidden
      >
        <Form form={form} layout="vertical" onFinish={(v) => create.mutate(v)} preserve={false}>
          <Form.Item name="provider_id" label="Provider" rules={[{ required: true }]}>
            <Select options={(providers.data ?? []).map((p) => ({ value: p.id, label: p.name }))} />
          </Form.Item>
          <Form.Item name="upstream_model" label="Upstream model" rules={[{ required: true }]}>
            <Input />
          </Form.Item>
          <Space size="middle">
            <Form.Item name="input" label="Input ($ / 1M tokens)" rules={[{ required: true }]}>
              <InputNumber min={0} step={0.1} style={{ width: 200 }} />
            </Form.Item>
            <Form.Item name="output" label="Output ($ / 1M tokens)" rules={[{ required: true }]}>
              <InputNumber min={0} step={0.1} style={{ width: 200 }} />
            </Form.Item>
          </Space>
        </Form>
      </Modal>
    </>
  );
}

export default function ProvidersPage() {
  return (
    <>
      <PageTitle title="Providers & Models" />
      <Tabs
        items={[
          { key: "providers", label: "Providers", children: <Providers /> },
          { key: "models", label: "Models & routing", children: <Models /> },
          { key: "prices", label: "Prices", children: <Prices /> },
        ]}
      />
    </>
  );
}
