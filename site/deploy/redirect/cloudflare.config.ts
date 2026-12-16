import { defineConfig } from "cf/config";

// packmule.sh and www.packmule.sh: a "tired boss" page that sends the
// visitor on to packmule.run after a moment. `npm run build` writes the
// files to site/public/redirect.
export default defineConfig({
  worker: {
    name: "packmule-redirect",
    compatibilityDate: "2026-12-01",
    domains: ["packmule.sh", "www.packmule.sh"],
    workersDev: false,
    assets: { notFoundHandling: "single-page-application" },
  },
});
