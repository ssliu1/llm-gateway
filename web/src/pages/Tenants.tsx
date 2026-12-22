import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import {
  Alert,
  Button,
  Drawer,
  Form,
  Input,
  InputNumber,
  Modal,
  Select,
  Space,
  Switch,
  Table,
  Tabs,
  Typography,
  App,
} from "antd";
import { CopyOutlined, PlusOutlined } from "@ant-design/icons";
import dayjs from "dayjs";
import { get, patch, post, type ApiKey, type Org, type Project, type Txn } from "../api";
import { money, num } from "../format";
import { toMicros, useAction } from "../components/hooks";
import PageTitle from "../components/PageTitle";

const when = (s: string) => dayjs(s).format("YYYY-MM-DD HH:mm");

// ---------- Organizations ----------

function Orgs() {
  const { data, isLoading } = useQuery({ queryKey: ["orgs"], queryFn: () => get<Org[]>("/orgs") });
  const [creating, setCreating] = useState(false);
  const [topUp, setTopUp] = useState<Org | null>(null);
  const [txnsOf, setTxnsOf] = useState<Org | null>(null);
  const [createForm] = Form.useForm();
  const [topUpForm] = Form.useForm();

  const create = useAction((v: { name: string }) => post("/orgs", v), {
    success: "Organization created",
    invalidate: [["orgs"]],
    onDone: () => setCreating(false),
  });
  const top = useAction(
    (v: { id: number; dollars: number }) => post(`/orgs/${v.id}/topup`, { amount_micros: toMicros(v.dollars) }),
    {
      success: "Balance topped up",
      invalidate: [["orgs"], ["txns"]],
      onDone: () => setTopUp(null),
    },
  );
  const txns = useQuery({
    queryKey: ["txns", txnsOf?.id],
    enabled: !!txnsOf,
    queryFn: () => get<Txn[]>(`/orgs/${txnsOf!.id}/txns?limit=100`),
  });

  return (
    <>
      <div className="toolbar toolbar-right">
        <Button type="primary" icon={<PlusOutlined />} onClick={() => setCreating(true)}>
          New organization
        </Button>
      </div>
      <Table
        rowKey="id"
        loading={isLoading}
        dataSource={data}
        pagination={false}
        columns={[
          { title: "Name", dataIndex: "name", render: (v) => <b>{v}</b> },
          { title: "Projects", dataIndex: "projects", width: 100 },
          { title: "Balance", dataIndex: "balance_micros", align: "right", render: (v: number) => money(v) },
          {
            title: "Reserved",
            dataIndex: "frozen_micros",
            align: "right",
            render: (v: number) => <span className="muted">{money(v)}</span>,
          },
          { title: "Created", dataIndex: "created_at", render: when },
          {
            title: "",
            align: "right",
            render: (_, o) => (
              <Space>
                <Button size="small" onClick={() => setTopUp(o)}>
                  Top up
                </Button>
                <Button size="small" onClick={() => setTxnsOf(o)}>
                  Ledger
                </Button>
              </Space>
            ),
          },
        ]}
      />

      <Modal
        title="New organization"
        open={creating}
        onCancel={() => setCreating(false)}
        onOk={() => createForm.submit()}
        confirmLoading={create.isPending}
        destroyOnHidden
      >
        <Form form={createForm} layout="vertical" onFinish={(v) => create.mutate(v)} preserve={false}>
          <Form.Item name="name" label="Name" rules={[{ required: true }]}>
            <Input autoFocus />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        title={`Top up ${topUp?.name ?? ""}`}
        open={!!topUp}
        onCancel={() => setTopUp(null)}
        onOk={() => topUpForm.submit()}
        confirmLoading={top.isPending}
        destroyOnHidden
      >
        <Form
          form={topUpForm}
          layout="vertical"
          onFinish={(v) => top.mutate({ id: topUp!.id, dollars: v.dollars })}
          preserve={false}
        >
          <Form.Item name="dollars" label="Amount ($)" rules={[{ required: true, type: "number", min: 0.000001 }]}>
            <InputNumber style={{ width: "100%" }} min={0} step={10} autoFocus />
          </Form.Item>
        </Form>
      </Modal>

      <Drawer
        title={`Balance ledger · ${txnsOf?.name ?? ""}`}
        size={640}
        open={!!txnsOf}
        onClose={() => setTxnsOf(null)}
      >
        <Table
          rowKey="id"
          size="small"
          loading={txns.isLoading}
          dataSource={txns.data}
          pagination={{ pageSize: 15, hideOnSinglePage: true }}
          columns={[
            { title: "Time", dataIndex: "created_at", render: when, width: 150 },
            {
              title: "Type",
              dataIndex: "type",
              width: 90,
            },
            { title: "Amount", dataIndex: "amount_micros", align: "right", render: (v: number) => money(v) },
            {
              title: "Request / reference",
              dataIndex: "request_id",
              render: (v: string) => <span className="mono">{v}</span>,
            },
          ]}
        />
      </Drawer>
    </>
  );
}

// ---------- Projects ----------

function Projects() {
  const { data, isLoading } = useQuery({ queryKey: ["projects"], queryFn: () => get<Project[]>("/projects") });
  const orgs = useQuery({ queryKey: ["orgs"], queryFn: () => get<Org[]>("/orgs") });
  const [open, setOpen] = useState(false);
  const [form] = Form.useForm();
  const create = useAction((v: { org_id: number; name: string }) => post("/projects", v), {
    success: "Project created",
    invalidate: [["projects"], ["orgs"]],
    onDone: () => setOpen(false),
  });

  return (
    <>
      <div className="toolbar toolbar-right">
        <Button type="primary" icon={<PlusOutlined />} onClick={() => setOpen(true)}>
          New project
        </Button>
      </div>
      <Table
        rowKey="id"
        loading={isLoading}
        dataSource={data}
        pagination={false}
        columns={[
          { title: "Project", dataIndex: "name", render: (v) => <b>{v}</b> },
          { title: "Organization", dataIndex: "org_name" },
          { title: "API keys", dataIndex: "keys", width: 110 },
        ]}
      />
      <Modal
        title="New project"
        open={open}
        onCancel={() => setOpen(false)}
        onOk={() => form.submit()}
        confirmLoading={create.isPending}
        destroyOnHidden
      >
        <Form form={form} layout="vertical" onFinish={(v) => create.mutate(v)} preserve={false}>
          <Form.Item name="org_id" label="Organization" rules={[{ required: true }]}>
            <Select
              options={(orgs.data ?? []).map((o) => ({ value: o.id, label: o.name }))}
              placeholder="Select an organization"
            />
          </Form.Item>
          <Form.Item name="name" label="Name" rules={[{ required: true }]}>
            <Input />
          </Form.Item>
        </Form>
      </Modal>
    </>
  );
}

// ---------- API keys ----------

interface KeyForm {
  project_id?: number;
  rpm?: number;
  tpm?: number;
  max_concurrency?: number;
  task_dollars?: number;
  daily_dollars?: number;
  monthly_dollars?: number;
  model_allowlist?: string[];
}

const limitText = (v: number, unit = "") => (v === 0 ? <span className="muted">unlimited</span> : `${num(v)}${unit}`);

function Keys() {
  const { message } = App.useApp();
  const { data, isLoading } = useQuery({ queryKey: ["keys"], queryFn: () => get<ApiKey[]>("/keys") });
  const projects = useQuery({ queryKey: ["projects"], queryFn: () => get<Project[]>("/projects") });
  const [editing, setEditing] = useState<ApiKey | "new" | null>(null);
  const [secret, setSecret] = useState("");
  const [form] = Form.useForm<KeyForm>();

  const save = useAction(
    (v: KeyForm) => {
      const body = {
        rpm: v.rpm ?? 0,
        tpm: v.tpm ?? 0,
        max_concurrency: v.max_concurrency ?? 0,
        run_budget_micros: toMicros(v.task_dollars),
        daily_budget_micros: toMicros(v.daily_dollars),
        monthly_budget_micros: toMicros(v.monthly_dollars),
        model_allowlist: v.model_allowlist ?? [],
      };
      return editing === "new"
        ? post<{ secret?: string }>("/keys", { ...body, project_id: v.project_id })
        : patch<{ secret?: string }>(`/keys/${(editing as ApiKey).id}`, body);
    },
    {
      invalidate: [["keys"], ["projects"]],
      onDone: (r) => {
        const created = r?.secret; // only present when a key was just created
        if (created) setSecret(created);
        else message.success("Key updated");
        setEditing(null);
      },
    },
  );
  const toggle = useAction((v: { id: number; disabled: boolean }) => patch(`/keys/${v.id}`, { disabled: v.disabled }), {
    success: "Key updated",
    invalidate: [["keys"]],
  });

  const openEditor = (k: ApiKey | "new") => {
    setEditing(k);
    form.resetFields();
    if (k !== "new") {
      form.setFieldsValue({
        rpm: k.rpm,
        tpm: k.tpm,
        max_concurrency: k.max_concurrency,
        task_dollars: k.run_budget_micros / 1_000_000,
        daily_dollars: k.daily_budget_micros / 1_000_000,
        monthly_dollars: k.monthly_budget_micros / 1_000_000,
        model_allowlist: k.model_allowlist,
      });
    }
  };

  return (
    <>
      <div className="toolbar toolbar-right">
        <Button type="primary" icon={<PlusOutlined />} onClick={() => openEditor("new")}>
          New API key
        </Button>
      </div>
      <Table
        rowKey="id"
        loading={isLoading}
        dataSource={data}
        className="nowrap"
        scroll={{ x: "max-content" }}
        pagination={{ pageSize: 15, hideOnSinglePage: true }}
        columns={[
          { title: "Key", dataIndex: "prefix", render: (v: string) => <span className="mono">{v}…</span> },
          {
            title: "Project",
            render: (_, k) => (
              <>
                {k.project_name} <span className="muted">· {k.org_name}</span>
              </>
            ),
          },
          { title: "RPM", dataIndex: "rpm", align: "right", render: (v: number) => limitText(v) },
          { title: "TPM", dataIndex: "tpm", align: "right", render: (v: number) => limitText(v) },
          { title: "Concurrency", dataIndex: "max_concurrency", align: "right", render: (v: number) => limitText(v) },
          {
            title: "Cap per task",
            dataIndex: "run_budget_micros",
            align: "right",
            render: (v: number) => (v === 0 ? <span className="muted">none</span> : money(v)),
          },
          {
            title: "Daily budget",
            dataIndex: "daily_budget_micros",
            align: "right",
            render: (v: number) => (v === 0 ? <span className="muted">none</span> : money(v)),
          },
          {
            title: "Monthly budget",
            dataIndex: "monthly_budget_micros",
            align: "right",
            render: (v: number) => (v === 0 ? <span className="muted">none</span> : money(v)),
          },
          {
            title: "Models",
            dataIndex: "model_allowlist",
            render: (v: string[]) => (v.length === 0 ? <span className="muted">all</span> : v.join(", ")),
          },
          { title: "Created", dataIndex: "created_at", render: when },
          {
            title: "Enabled",
            dataIndex: "disabled",
            render: (disabled: boolean, k) => (
              <Switch
                checked={!disabled}
                loading={toggle.isPending}
                onChange={(on) => toggle.mutate({ id: k.id, disabled: !on })}
              />
            ),
          },
          {
            title: "",
            fixed: "right", // the table can be wider than the window
            render: (_, k) => (
              <Button size="small" onClick={() => openEditor(k)}>
                Edit
              </Button>
            ),
          },
        ]}
      />

      <Modal
        title={editing === "new" ? "New API key" : "Edit API key"}
        open={editing !== null}
        onCancel={() => setEditing(null)}
        onOk={() => form.submit()}
        confirmLoading={save.isPending}
        destroyOnHidden
      >
        <Form form={form} layout="vertical" onFinish={(v) => save.mutate(v)} preserve={false}>
          {editing === "new" && (
            <Form.Item name="project_id" label="Project" rules={[{ required: true }]}>
              <Select
                placeholder="Select a project"
                options={(projects.data ?? []).map((p) => ({ value: p.id, label: `${p.name} · ${p.org_name}` }))}
              />
            </Form.Item>
          )}
          <div className="form-row">
            <Form.Item name="rpm" label="Requests / min">
              <InputNumber min={0} placeholder="0 = unlimited" />
            </Form.Item>
            <Form.Item name="tpm" label="Tokens / min">
              <InputNumber min={0} placeholder="0 = unlimited" />
            </Form.Item>
            <Form.Item name="max_concurrency" label="Concurrency">
              <InputNumber min={0} placeholder="0 = unlimited" />
            </Form.Item>
          </div>
          <div className="form-row">
            <Form.Item name="task_dollars" label="Cap per task ($)">
              <InputNumber min={0} placeholder="0 = none" />
            </Form.Item>
            <Form.Item name="daily_dollars" label="Daily budget ($)">
              <InputNumber min={0} placeholder="0 = none" />
            </Form.Item>
            <Form.Item name="monthly_dollars" label="Monthly budget ($)">
              <InputNumber min={0} placeholder="0 = none" />
            </Form.Item>
          </div>
          <Form.Item name="model_allowlist" label="Allowed models" extra="Leave empty to allow every model.">
            <Select mode="tags" tokenSeparators={[","]} placeholder="e.g. chat-default" />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        title="API key created"
        open={!!secret}
        onCancel={() => setSecret("")}
        footer={
          <Button type="primary" onClick={() => setSecret("")}>
            Done
          </Button>
        }
      >
        <Alert
          type="warning"
          showIcon
          title="Copy this key now. It is shown only once and cannot be retrieved later."
          style={{ marginBottom: 16 }}
        />
        <Typography.Paragraph
          copyable={{ icon: <CopyOutlined />, text: secret }}
          className="mono"
          style={{
            background: "var(--surfaceRaised)",
            border: "1px solid var(--border)",
            padding: 12,
            borderRadius: "var(--radius)",
            wordBreak: "break-all",
          }}
        >
          {secret}
        </Typography.Paragraph>
      </Modal>
    </>
  );
}

export default function Tenants() {
  return (
    <>
      <PageTitle title="Organizations & keys" />
      <Tabs
        items={[
          { key: "keys", label: "API keys", children: <Keys /> },
          { key: "orgs", label: "Organizations", children: <Orgs /> },
          { key: "projects", label: "Projects", children: <Projects /> },
        ]}
      />
    </>
  );
}
