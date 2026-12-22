import { Suspense, lazy, useEffect, useState } from "react";
import { Navigate, Outlet, Route, Routes, useNavigate } from "react-router-dom";
import { session, setUnauthorizedHandler } from "./api";
import Login from "./pages/Login";
import { ErrorBoundary, LoadingState } from "./components/States";
import Sidebar from "./components/Sidebar";

// Pages are loaded on demand so the first screen (login) does not download the charting and table code.
const Live = lazy(() => import("./pages/Live"));
const Tasks = lazy(() => import("./pages/Tasks"));
const Topology = lazy(() => import("./pages/Topology"));
const Chaos = lazy(() => import("./pages/Chaos"));
const Playground = lazy(() => import("./pages/Playground"));
const Overview = lazy(() => import("./pages/Overview"));
const Tenants = lazy(() => import("./pages/Tenants"));
const Providers = lazy(() => import("./pages/Providers"));
const Usage = lazy(() => import("./pages/Usage"));
const Audit = lazy(() => import("./pages/Audit"));

// Shell shown to a logged-in admin: the sidebar and the active page.
function Shell() {
  return (
    <div className="shell">
      <Sidebar />
      <main className="content">
        <ErrorBoundary>
          <Suspense fallback={<LoadingState />}>
            <Outlet />
          </Suspense>
        </ErrorBoundary>
      </main>
    </div>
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
        <Route path="/live" element={<Live />} />
        <Route path="/tasks" element={<Tasks />} />
        <Route path="/topology" element={<Topology />} />
        <Route path="/chaos" element={<Chaos />} />
        <Route path="/playground" element={<Playground />} />
        <Route path="/tenants" element={<Tenants />} />
        <Route path="/providers" element={<Providers />} />
        <Route path="/usage" element={<Usage />} />
        <Route path="/audit" element={<Audit />} />
      </Route>
      <Route path="*" element={<Navigate to="/" replace />} />
    </Routes>
  );
}
