import type { ReactNode } from "react";
import { NavLink, useNavigate } from "react-router-dom";
import { Button, Dropdown, Tooltip } from "antd";
import {
  ApiOutlined,
  AuditOutlined,
  BarChartOutlined,
  ClusterOutlined,
  CodeOutlined,
  DashboardOutlined,
  ExperimentOutlined,
  FileDoneOutlined,
  LogoutOutlined,
  MoonOutlined,
  SunOutlined,
  TeamOutlined,
  UnorderedListOutlined,
  UserOutlined,
} from "@ant-design/icons";
import { session } from "../api";
import { useTheme } from "../useTheme";
import Brand from "./Brand";

const GROUPS: { title: string; items: { to: string; icon: ReactNode; label: string }[] }[] = [
  {
    title: "Monitor",
    items: [
      { to: "/", icon: <DashboardOutlined />, label: "Overview" },
      { to: "/live", icon: <UnorderedListOutlined />, label: "Requests" },
      { to: "/tasks", icon: <FileDoneOutlined />, label: "Tasks" },
      { to: "/topology", icon: <ClusterOutlined />, label: "Topology" },
    ],
  },
  {
    title: "Manage",
    items: [
      { to: "/tenants", icon: <TeamOutlined />, label: "Organizations & keys" },
      { to: "/providers", icon: <ApiOutlined />, label: "Providers & models" },
      { to: "/usage", icon: <BarChartOutlined />, label: "Usage" },
      { to: "/audit", icon: <AuditOutlined />, label: "Audit log" },
    ],
  },
  {
    title: "Tools",
    items: [
      { to: "/playground", icon: <CodeOutlined />, label: "Playground" },
      { to: "/chaos", icon: <ExperimentOutlined />, label: "Chaos" },
    ],
  },
];

// Navigation in groups, with the account menu and the theme switch at the bottom.
export default function Sidebar() {
  const navigate = useNavigate();
  const { mode, toggle } = useTheme();
  const themeLabel = mode === "dark" ? "Switch to light theme" : "Switch to dark theme";
  const signOut = () => {
    session.clear();
    navigate("/login");
  };

  return (
    <aside className="sidebar">
      <Brand />
      <nav>
        {GROUPS.map((group) => (
          <div key={group.title} className="nav-group">
            <div className="nav-title">{group.title}</div>
            {group.items.map((item) => (
              <NavLink key={item.to} to={item.to} end={item.to === "/"} className="nav-item">
                {item.icon}
                {item.label}
              </NavLink>
            ))}
          </div>
        ))}
      </nav>
      <div className="sidebar-foot">
        <Dropdown
          trigger={["click"]}
          placement="topLeft"
          menu={{ items: [{ key: "logout", icon: <LogoutOutlined />, label: "Sign out", onClick: signOut }] }}
        >
          <Button type="text" icon={<UserOutlined />} className="account">
            {session.name()}
          </Button>
        </Dropdown>
        <Tooltip title={themeLabel}>
          <Button
            type="text"
            aria-label={themeLabel}
            icon={mode === "dark" ? <SunOutlined /> : <MoonOutlined />}
            onClick={toggle}
          />
        </Tooltip>
      </div>
    </aside>
  );
}
