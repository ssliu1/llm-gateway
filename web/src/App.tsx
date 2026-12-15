import { Suspense, lazy, useEffect, useState } from "react";
import { Navigate, Outlet, Route, Routes, useLocation, useNavigate } from "react-router-dom";
import { Avatar, Button, Dropdown, Layout, Menu, Spin } from "antd";
import {
  ApiOutlined,
  AuditOutlined,
  BarChartOutlined,
  DashboardOutlined,
  LogoutOutlined,
  TeamOutlined,
  UserOutlined,
} from "@ant-design/icons";
import { session, setUnauthorizedHandler } from "./api";
import Login from "./pages/Login";

// Pages are loaded on demand so the first screen (login) does not download the charting and table code.
const Overview = lazy(() => import("./pages/Overview"));
const Tenants = lazy(() => import("./pages/Tenants"));
const Providers = lazy(() => import("./pages/Providers"));
const Usage = lazy(() => import("./pages/Usage"));
const Audit = lazy(() => import("./pages/Audit"));

const { Sider, Header, Content } = Layout;

const menuItems = [
  { key: "/", icon: <DashboardOutlined />, label: "Overview" },
  { key: "/tenants", icon: <TeamOutlined />, label: "Organizations & Keys" },
  { key: "/providers", icon: <ApiOutlined />, label: "Providers & Models" },
  { key: "/usage", icon: <BarChartOutlined />, label: "Usage" },
  { key: "/audit", icon: <AuditOutlined />, label: "Audit Log" },
];

// Shell shown to a logged-in admin: sidebar navigation, a header with the account menu, and the active page.
function Shell() {
  const location = useLocation();
  const navigate = useNavigate();
  const selected = menuItems
    .map((m) => m.key)
    .filter((k) => (k === "/" ? location.pathname === "/" : location.pathname.startsWith(k)));

  return (
    <Layout style={{ minHeight: "100vh" }}>
      <Sider width={260} theme="light" style={{ borderRight: "1px solid #eceef5" }}>
        <div className="brand">
          <div className="brand-logo">G</div>
          LLM Gateway
        </div>
        <Menu
          mode="inline"
          selectedKeys={selected}
          items={menuItems}
          onClick={(e) => navigate(e.key)}
          style={{ border: 0, padding: "0 12px" }}
        />
      </Sider>
      <Layout>
        <Header
          style={{
            display: "flex",
            justifyContent: "flex-end",
            alignItems: "center",
            borderBottom: "1px solid #eceef5",
            padding: "0 24px",
          }}
        >
          <Dropdown
            menu={{
              items: [
                {
                  key: "logout",
                  icon: <LogoutOutlined />,
                  label: "Sign out",
                  onClick: () => {
                    session.clear();
                    navigate("/login");
                  },
                },
              ],
            }}
          >
            <Button type="text">
              <Avatar size="small" icon={<UserOutlined />} style={{ background: "#4f46e5" }} /> {session.name()}
            </Button>
          </Dropdown>
        </Header>
        <Content>
          <div className="content">
            <Suspense fallback={<Spin style={{ display: "block", margin: "80px auto" }} />}>
              <Outlet />
            </Suspense>
          </div>
        </Content>
      </Layout>
    </Layout>
  );
}

// Redirects to the login page when there is no token.
function RequireAuth() {
  return session.token() ? <Shell /> : <Navigate to="/login" replace />;
}

export default function App() {
  const navigate = useNavigate();
  const [, force] = useState(0);

  // An expired token (API answers 401) sends the user back to the login page.
  useEffect(() => {
    setUnauthorizedHandler(() => {
      navigate("/login");
      force((n) => n + 1);
    });
  }, [navigate]);

  return (
    <Routes>
      <Route path="/login" element={<Login />} />
      <Route element={<RequireAuth />}>
        <Route path="/" element={<Overview />} />
        <Route path="/tenants" element={<Tenants />} />
        <Route path="/providers" element={<Providers />} />
        <Route path="/usage" element={<Usage />} />
        <Route path="/audit" element={<Audit />} />
      </Route>
      <Route path="*" element={<Navigate to="/" replace />} />
    </Routes>
  );
}
