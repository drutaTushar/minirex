import { defineConfig } from "vite";
import copilot from "../vite-copilot.mjs";   // serves the page under copilot's /proxy/<port>/

export default defineConfig({
  plugins: [copilot()],
});
