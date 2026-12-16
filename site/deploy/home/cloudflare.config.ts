import { defineConfig } from "cf/config";

// packmule.run. `npm run build` writes the files to site/public/home.
// packmule.sh redirects here with a zone redirect rule.
export default defineConfig({
  worker: {
    name: "packmule-home",
    compatibilityDate: "2026-12-01",
    domains: ["packmule.run", "www.packmule.run"],
    workersDev: false,
    assets: { notFoundHandling: "404-page" },
  },
});
