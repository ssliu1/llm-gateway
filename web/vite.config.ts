import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// In development the console talks to a gateway running on localhost:8080; in production nginx does this proxying.
export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: { "/admin/api": "http://localhost:8080" },
  },
});
