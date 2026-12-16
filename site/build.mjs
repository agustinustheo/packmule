// Builds the two static sites:
//   site/public/docs  -> docs.packmule.run (from docs/pages/*.md)
//   site/public/home  -> packmule.run      (from site/home)
//   site/public/redirect -> packmule.sh    (from site/redirect)
// Every docs page is also published as Markdown for agents, with
// llms.txt as the index and llms-full.txt as all pages in one file.
import { cpSync, mkdirSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { marked } from "marked";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const out = join(root, "site/public");
const docsOut = join(out, "docs");
const homeOut = join(out, "home");
const DOCS_URL = "https://docs.packmule.run";

// Sidebar order. Steps first, then reference pages.
const NAV = [
  ["Start", ["index"]],
  ["Steps", ["install", "first-build-box", "github-runners", "share-build-boxes", "coordinator"]],
  ["Reference", ["commands", "config", "busy-host", "security", "troubleshooting", "faq", "development"]],
];

function readPage(slug) {
  const raw = readFileSync(join(root, "docs/pages", `${slug}.md`), "utf8");
  const match = raw.match(/^---\n([\s\S]*?)\n---\n\n?/);
  const meta = Object.fromEntries(
    match[1].split("\n").map((line) => {
      const i = line.indexOf(":");
      return [line.slice(0, i).trim(), line.slice(i + 1).trim()];
    }),
  );
  return { slug, ...meta, body: raw.slice(match[0].length) };
}

const order = NAV.flatMap(([, slugs]) => slugs);
const pages = order.map(readPage);
const bySlug = Object.fromEntries(pages.map((p) => [p.slug, p]));
const href = (slug) => (slug === "index" ? "/" : `/${slug}`);
const shortTitle = (p) => p.title.replace(/^Step \d+: /, "");
const escape = (s) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");

function renderBody(md) {
  // Links between pages are written as x.md so they work on GitHub and for agents.
  const html = marked.parse(md, { gfm: true });
  return html.replace(/href="([a-z0-9-]+)\.md(#[^"]*)?"/g, (_, slug, hash = "") => `href="${href(slug)}${hash}"`);
}

function nav(current) {
  return NAV.map(
    ([group, slugs]) =>
      `<p class="group">${group}</p><ol${group === "Steps" ? "" : ' class="plain"'}>` +
      slugs
        .map((slug) => {
          const p = bySlug[slug];
          const label = slug === "index" ? "Overview" : shortTitle(p);
          const cur = slug === current ? ' aria-current="page"' : "";
          return `<li><a href="${href(slug)}"${cur}>${escape(label)}</a></li>`;
        })
        .join("") +
      "</ol>",
  ).join("");
}

function pager(i) {
  const prev = pages[i - 1];
  const next = pages[i + 1];
  const link = (p, dir) =>
    p ? `<a class="${dir}" href="${href(p.slug)}"><small>${dir === "prev" ? "← Previous" : "Next →"}</small>${escape(p.slug === "index" ? "Overview" : p.title)}</a>` : "<span></span>";
  return `<nav class="pager">${link(prev, "prev")}${link(next, "next")}</nav>`;
}

const template = readFileSync(join(root, "site/docs-template.html"), "utf8");

rmSync(out, { recursive: true, force: true });
mkdirSync(docsOut, { recursive: true });
cpSync(join(root, "assets"), join(docsOut, "assets"), { recursive: true });

pages.forEach((p, i) => {
  const html = template
    .replaceAll("{{title}}", escape(p.slug === "index" ? "packmule docs" : `${p.title} · packmule docs`))
    .replaceAll("{{md}}", `/${p.slug}.md`)
    .replace("{{nav}}", nav(p.slug))
    .replace("{{body}}", renderBody(p.body))
    .replace("{{pager}}", pager(i));
  writeFileSync(join(docsOut, `${p.slug}.html`), html);
  writeFileSync(join(docsOut, `${p.slug}.md`), p.body.replace(/\]\(([a-z0-9-]+)\.md/g, `](${DOCS_URL}/$1.md`));
});

const full = pages
  .map((p) => `<!-- ${DOCS_URL}/${p.slug}.md -->\n\n${p.body.replace(/\]\(([a-z0-9-]+)\.md/g, `](${DOCS_URL}/$1.md`)}`)
  .join("\n\n");
writeFileSync(join(docsOut, "llms-full.txt"), full);

const list = (slugs) => slugs.map((s) => `- [${bySlug[s].title}](${DOCS_URL}/${s}.md)`).join("\n");
const llms = readFileSync(join(root, "docs/llms.txt"), "utf8")
  .replace("{{steps}}", list(NAV[1][1]))
  .replace("{{reference}}", list(NAV[2][1]));
writeFileSync(join(docsOut, "llms.txt"), llms);
cpSync(join(root, "docs/_headers"), join(docsOut, "_headers"));
cpSync(join(root, "site/404.html"), join(docsOut, "404.html"));

mkdirSync(homeOut, { recursive: true });
cpSync(join(root, "site/home"), homeOut, { recursive: true });
cpSync(join(root, "assets"), join(homeOut, "assets"), { recursive: true });
writeFileSync(join(homeOut, "llms.txt"), llms);
cpSync(join(root, "site/404.html"), join(homeOut, "404.html"));

cpSync(join(root, "site/redirect"), join(out, "redirect"), { recursive: true });
cpSync(join(root, "assets/dragging-boss.png"), join(out, "redirect/dragging-boss.png"));

console.log(`built ${pages.length} docs pages and the home page into site/public`);
