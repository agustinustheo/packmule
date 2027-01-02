// Builds the static sites:
//   site/public/docs     -> docs.packmule.run (from docs/pages/*.md and docs/versions/*/*.md)
//   site/public/home     -> packmule.run      (from site/home)
//   site/public/redirect -> packmule.sh, docs.packmule.sh (from site/redirect)
// Every docs page is also published as Markdown for agents, with
// llms.txt as the index and llms-full.txt as all pages in one file.
import { cpSync, existsSync, mkdirSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { dirname, join, relative } from "node:path";
import { fileURLToPath } from "node:url";
import { marked } from "marked";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const out = join(root, "site/public");
const docsOut = join(out, "docs");
const homeOut = join(out, "home");
const DOCS_URL = "https://docs.packmule.run";
// Pages about the owner's own use of the host share the "tired boss" cover.
const BUSY_PAGES = new Set(["busy-host", "troubleshooting"]);

// Sidebar order. Steps first, then reference pages.
const NAV = [
  ["Start", ["index"]],
  ["Steps", ["install", "first-build-box", "github-runners", "share-build-boxes", "coordinator"]],
  ["Reference", ["commands", "config", "busy-host", "benchmarks", "security", "troubleshooting", "faq", "development", "changelog"]],
];

function parseVersionParts(name) {
  return name
    .replace(/^v/, "")
    .split(".")
    .map((part) => Number.parseInt(part, 10) || 0);
}

function compareVersionsDesc(a, b) {
  const pa = parseVersionParts(a);
  const pb = parseVersionParts(b);
  const len = Math.max(pa.length, pb.length);
  for (let i = 0; i < len; i++) {
    const diff = (pb[i] ?? 0) - (pa[i] ?? 0);
    if (diff !== 0) return diff;
  }
  return b.localeCompare(a);
}

function discoverVersions() {
  const versions = [
    { id: "latest", label: "Latest", prefix: "", dir: join(root, "docs/pages"), outDir: docsOut, isLatest: true },
  ];
  const versionsDir = join(root, "docs/versions");
  if (existsSync(versionsDir)) {
    const names = readdirSync(versionsDir)
      .filter((name) => statSync(join(versionsDir, name)).isDirectory())
      .sort(compareVersionsDesc);
    for (const name of names) {
      versions.push({
        id: name,
        label: name,
        prefix: `/${name}`,
        dir: join(versionsDir, name),
        outDir: join(docsOut, name),
        isLatest: false,
      });
    }
  }
  return versions;
}

function readPage(dir, slug) {
  const raw = readFileSync(join(dir, `${slug}.md`), "utf8");
  const match = raw.match(/^---\n([\s\S]*?)\n---\n\n?/);
  const meta = Object.fromEntries(
    match[1].split("\n").map((line) => {
      const i = line.indexOf(":");
      const val = line.slice(i + 1).trim();
      const unquoted =
        (val.startsWith('"') && val.endsWith('"')) || (val.startsWith("'") && val.endsWith("'"))
          ? val.slice(1, -1)
          : val;
      return [line.slice(0, i).trim(), unquoted];
    }),
  );
  return { slug, ...meta, body: raw.slice(match[0].length) };
}

function loadVersion(v) {
  const navGroups = NAV.map(([group, slugs]) => [
    group,
    slugs.filter((slug) => existsSync(join(v.dir, `${slug}.md`))),
  ]).filter(([, slugs]) => slugs.length > 0);
  const order = navGroups.flatMap(([, slugs]) => slugs);
  const pages = order.map((slug) => readPage(v.dir, slug));
  const bySlug = Object.fromEntries(pages.map((p) => [p.slug, p]));
  const range = bySlug.index?.range || "";
  return { ...v, navGroups, pages, bySlug, range };
}

const href = (prefix, slug) => (slug === "index" ? (prefix ? `${prefix}/` : "/") : `${prefix}/${slug}`);
const shortTitle = (p) => p.title.replace(/^Step \d+: /, "");
const escape = (s) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");

function renderBody(md, prefix) {
  // Links between pages are written as x.md so they work on GitHub and for agents.
  const html = marked.parse(md, { gfm: true });
  const seen = Object.create(null);
  return html
    // The same heading ids as on GitHub, so that x.md#section works in both places.
    .replace(/<h([1-6])>(.*?)<\/h\1>/g, (_, level, text) => {
      const slug = text
        .replace(/<[^>]*>|&[#\w]+;/g, "")
        .toLowerCase()
        .replace(/[^\p{L}\p{N}\s_-]/gu, "")
        .replace(/\s/g, "-");
      const n = (seen[slug] = (seen[slug] ?? -1) + 1);
      const id = n ? `${slug}-${n}` : slug;
      return `<h${level} id="${id}">${text} <a class="anchor" href="#${id}" aria-label="Link to this section">#</a></h${level}>`;
    })
    .replace(/href="([a-z0-9-]+)\.md(#[^"]*)?"/g, (_, slug, hash = "") => `href="${href(prefix, slug)}${hash}"`)
    // A wide table scrolls sideways inside this wrapper instead of squeezing its columns.
    .replace(/<table\b[^>]*>[\s\S]*?<\/table>/g, '<div class="table-wrap">$&</div>');
}

function renderNav(v, current) {
  return v.navGroups
    .map(
      ([group, slugs]) =>
        `<p class="group">${group}</p><ol${group === "Steps" ? "" : ' class="plain"'}>` +
        slugs
          .map((slug) => {
            const p = v.bySlug[slug];
            const label = slug === "index" ? "Overview" : shortTitle(p);
            const cur = slug === current ? ' aria-current="page"' : "";
            return `<li><a href="${href(v.prefix, slug)}"${cur}>${escape(label)}</a></li>`;
          })
          .join("") +
        "</ol>",
    )
    .join("");
}

function renderPager(v, i) {
  const prev = v.pages[i - 1];
  const next = v.pages[i + 1];
  const link = (p, dir) =>
    p
      ? `<a class="${dir}" href="${href(v.prefix, p.slug)}"><small>${dir === "prev" ? "← Previous" : "Next →"}</small>${escape(p.slug === "index" ? "Overview" : p.title)}</a>`
      : "<span></span>";
  return `<nav class="pager">${link(prev, "prev")}${link(next, "next")}</nav>`;
}

function renderVersionSelect(versions, currentVersion, slug) {
  const options = versions
    .map((v) => {
      const targetSlug = v.bySlug[slug] ? slug : "index";
      const url = href(v.prefix, targetSlug);
      const selected = v.id === currentVersion.id ? " selected" : "";
      return `<option value="${escape(url)}"${selected}>${escape(v.label)}</option>`;
    })
    .join("");
  return `<select class="version-select" aria-label="Docs version" onchange="if (this.value) location.href = this.value">${options}</select>`;
}

function renderBanner(latestVersion, currentVersion, slug) {
  if (currentVersion.isLatest) return "";
  const latestSlug = latestVersion.bySlug[slug] ? slug : "index";
  const latestHref = href(latestVersion.prefix, latestSlug);
  const rangePart = currentVersion.range ? ` (${escape(currentVersion.range)})` : "";
  return `<p class="version-banner">These docs are for packmule ${escape(currentVersion.label)}${rangePart}. <a href="${escape(latestHref)}">See the latest docs.</a></p>`;
}

function collectHtmlFiles(dir) {
  const files = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) {
      files.push(...collectHtmlFiles(full));
    } else if (entry.name.endsWith(".html")) {
      files.push(full);
    }
  }
  return files;
}

function checkInternalLinks(baseDir) {
  const htmlFiles = collectHtmlFiles(baseDir);
  const contents = new Map(htmlFiles.map((f) => [f, readFileSync(f, "utf8")]));
  const ids = new Map();
  const hasId = (file, hash) => {
    let set = ids.get(file);
    if (!set) {
      set = new Set(Array.from((contents.get(file) ?? readFileSync(file, "utf8")).matchAll(/ id="([^"]+)"/g), (m) => m[1]));
      ids.set(file, set);
    }
    return set.has(hash);
  };
  const exists = new Map();
  const isFile = (f) => {
    if (contents.has(f)) return true;
    if (!exists.has(f)) exists.set(f, existsSync(f) && statSync(f).isFile());
    return exists.get(f);
  };
  const broken = [];
  let checked = 0;
  const attrRe = /(?:href|src|value)="([/#][^"]*)"/g;
  for (const [file, content] of contents) {
    for (const match of content.matchAll(attrRe)) {
      const target = match[1];
      if (target.startsWith("//")) continue;
      checked++;
      const [path, hash] = target.split("#");
      const rel = path.split("?")[0].replace(/^\/+/, "");
      const targetFile = path
        ? [rel, `${rel}.html`, join(rel, "index.html")].map((f) => join(baseDir, f)).find(isFile)
        : file;
      if (!targetFile || (hash && !hasId(targetFile, hash))) {
        broken.push(`${relative(baseDir, file)} -> ${target}`);
      }
    }
  }
  if (broken.length > 0) {
    console.error(`broken internal links (${broken.length}):\n  ${broken.join("\n  ")}`);
    process.exit(1);
  }
  console.log(`verified ${checked} internal links across ${htmlFiles.length} HTML files (0 broken)`);
}

const template = readFileSync(join(root, "site/docs-template.html"), "utf8");
const versions = discoverVersions().map(loadVersion);
const latest = versions[0];

rmSync(out, { recursive: true, force: true });
mkdirSync(docsOut, { recursive: true });
cpSync(join(root, "site/assets"), join(docsOut, "assets"), { recursive: true });

let totalPages = 0;
for (const v of versions) {
  mkdirSync(v.outDir, { recursive: true });
  v.pages.forEach((p, i) => {
    const titleSuffix = v.isLatest ? "packmule docs" : `packmule ${v.label} docs`;
    const html = template
      .replaceAll("{{title}}", escape(p.slug === "index" ? titleSuffix : `${p.title} · ${titleSuffix}`))
      .replaceAll("{{md}}", `${v.prefix}/${p.slug}.md`)
      .replace("{{url}}", `${DOCS_URL}${v.prefix}/${p.slug === "index" ? "" : p.slug}`)
      .replace("{{ogImage}}", `${DOCS_URL}/assets/${BUSY_PAGES.has(p.slug) ? "og-busy" : "og-docs"}.png`)
      .replaceAll("{{homeHref}}", href(v.prefix, "index"))
      .replace("{{versionSelect}}", renderVersionSelect(versions, v, p.slug))
      .replace("{{banner}}", renderBanner(latest, v, p.slug))
      .replace("{{nav}}", renderNav(v, p.slug))
      .replace("{{body}}", renderBody(p.body, v.prefix))
      .replace("{{pager}}", renderPager(v, i));
    writeFileSync(join(v.outDir, `${p.slug}.html`), html);
    writeFileSync(
      join(v.outDir, `${p.slug}.md`),
      p.body.replace(/\]\(([a-z0-9-]+)\.md/g, `](${DOCS_URL}${v.prefix}/$1.md`),
    );
    totalPages++;
  });
}

const full = latest.pages
  .map((p) => `<!-- ${DOCS_URL}/${p.slug}.md -->\n\n${p.body.replace(/\]\(([a-z0-9-]+)\.md/g, `](${DOCS_URL}/$1.md`)}`)
  .join("\n\n");
writeFileSync(join(docsOut, "llms-full.txt"), full);

const list = (slugs) => slugs.map((s) => `- [${latest.bySlug[s].title}](${DOCS_URL}/${s}.md)`).join("\n");
const llms = readFileSync(join(root, "docs/llms.txt"), "utf8")
  .replace("{{steps}}", list(latest.navGroups[1][1]))
  .replace("{{reference}}", list(latest.navGroups[2][1]));
writeFileSync(join(docsOut, "llms.txt"), llms);
cpSync(join(root, "docs/_headers"), join(docsOut, "_headers"));
cpSync(join(root, "site/assets/favicon.ico"), join(docsOut, "favicon.ico"));
cpSync(join(root, "site/404.html"), join(docsOut, "404.html"));

mkdirSync(homeOut, { recursive: true });
cpSync(join(root, "site/home"), homeOut, { recursive: true });
cpSync(join(root, "site/assets"), join(homeOut, "assets"), { recursive: true });
writeFileSync(join(homeOut, "llms.txt"), llms);
cpSync(join(root, "site/404.html"), join(homeOut, "404.html"));
cpSync(join(root, "site/assets/favicon.ico"), join(homeOut, "favicon.ico"));

cpSync(join(root, "site/redirect"), join(out, "redirect"), { recursive: true });
cpSync(join(root, "site/assets/dragging-boss.png"), join(out, "redirect/dragging-boss.png"));
cpSync(join(root, "site/assets/favicon.ico"), join(out, "redirect/favicon.ico"));

checkInternalLinks(docsOut);
console.log(
  `built ${totalPages} docs pages (${versions.map((v) => `${v.label}: ${v.pages.length}`).join(", ")}) and the home page into site/public`,
);
