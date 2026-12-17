import { defineConfig } from "cf/config";

// packmule.sh, www.packmule.sh and docs.packmule.sh: a "dragging boss" page
// that sends the visitor on to packmule.run, or docs.packmule.run from
// docs.packmule.sh, after a moment. `npm run build` writes the
// files to site/public/redirect.
export default defineConfig({
  worker: {
    name: "packmule-redirect",
    compatibilityDate: "2026-12-01",
    domains: ["packmule.sh", "www.packmule.sh", "docs.packmule.sh"],
    workersDev: false,
    assets: { notFoundHandling: "single-page-application" },
  },
});
