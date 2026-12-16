import { defineConfig } from "cf/config";

// docs.packmule.run. `npm run build` writes the files to site/public/docs.
export default defineConfig({
  worker: {
    name: "packmule-docs",
    compatibilityDate: "2026-12-01",
    domains: ["docs.packmule.run"],
    workersDev: false,
    assets: { htmlHandling: "drop-trailing-slash", notFoundHandling: "404-page" },
  },
});
