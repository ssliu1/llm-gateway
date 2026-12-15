import { useState } from "react";
import { useNavigate } from "react-router-dom";
import { Alert, Button, Card, Form, Input, Typography } from "antd";
import { LockOutlined, UserOutlined } from "@ant-design/icons";
import { post, session } from "../api";

export default function Login() {
  const navigate = useNavigate();
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);

  const onFinish = async (v: { username: string; password: string }) => {
    setLoading(true);
    setError("");
    try {
      const r = await post<{ token: string; name: string }>("/login", v);
      session.save(r.token, r.name);
      navigate("/");
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setLoading(false);
    }
  };

  return (
    <div className="login-wrap">
      <Card className="login-card" variant="borderless" style={{ boxShadow: "0 12px 40px rgba(79,70,229,0.12)" }}>
        <div className="brand" style={{ padding: 0, marginBottom: 4 }}>
          <div className="brand-logo">G</div>
          LLM Gateway
        </div>
        <Typography.Paragraph type="secondary">Sign in to the admin console</Typography.Paragraph>
        {error && <Alert type="error" message={error} showIcon style={{ marginBottom: 16 }} />}
        <Form layout="vertical" onFinish={onFinish} requiredMark={false}>
          <Form.Item name="username" label="Username" rules={[{ required: true }]}>
            <Input prefix={<UserOutlined />} autoFocus autoComplete="username" />
          </Form.Item>
          <Form.Item name="password" label="Password" rules={[{ required: true }]}>
            <Input.Password prefix={<LockOutlined />} autoComplete="current-password" />
          </Form.Item>
          <Button type="primary" htmlType="submit" block loading={loading} size="large">
            Sign in
          </Button>
        </Form>
      </Card>
    </div>
  );
}
