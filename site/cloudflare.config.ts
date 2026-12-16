import { defineConfig } from "cf/config";

// Static docs for docs.packmule.run. The files come from site/public,
// which scripts/build-docs.sh builds from docs/ and README.md.
export default defineConfig({
  worker: {
    name: "packmule-docs",
    compatibilityDate: "2026-12-01",
    domains: ["docs.packmule.run"],
    workersDev: false,
    assets: { htmlHandling: "auto-trailing-slash" },
  },
});
