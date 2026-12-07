import { defineConfig } from "vite";
import copilot from "../../minirex/vite-copilot.mjs";   // serves the page under copilot's /proxy/<port>/

export default defineConfig({
  plugins: [copilot()],
});
