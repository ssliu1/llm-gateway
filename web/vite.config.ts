import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";

// In development the console talks to a gateway running on localhost:8080; in production nginx does this proxying.
export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: { "/admin/api": "http://localhost:8080", "/v1": "http://localhost:8080" },
  },
  test: { environment: "jsdom", setupFiles: "./src/test/setup.ts" },
  build: {
    rolldownOptions: {
      output: {
        // Vendor code is split by library family so no single file is huge and the browser can cache each part.
        codeSplitting: {
          groups: [
            {
              name: "react",
              test: /node_modules[\\/](react|react-dom|react-router|react-router-dom|scheduler)[\\/]/,
              priority: 40,
            },
            {
              name: "charts",
              test: /node_modules[\\/](recharts|d3-[^\\/]+|victory-vendor|decimal\.js-light)[\\/]/,
              priority: 30,
            },
            { name: "antd-rc", test: /node_modules[\\/](rc-[^\\/]+|@rc-component)[\\/]/, priority: 20 },
            { name: "antd-icons", test: /node_modules[\\/]@ant-design[\\/]/, priority: 15 },
            {
              name: "antd-data",
              test: /node_modules[\\/]antd[\\/](es|lib)[\\/](table|date-picker|form|select|pagination|tabs|calendar|upload|tree|transfer|config-provider|theme)[\\/]/,
              priority: 12,
            },
            { name: "antd", test: /node_modules[\\/]antd[\\/]/, priority: 10 },
          ],
        },
      },
    },
  },
});
