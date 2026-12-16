#!/usr/bin/env bash
# Build the docs site for docs.packmule.run into site/public.
# docs/ holds the hand-written pages. README.md is the source of the full text,
# so the Markdown copies for agents are made from it here.
set -euo pipefail
cd "$(dirname "$0")/.."
out=site/public
rm -rf "$out"
mkdir -p "$out"
cp -R docs/. "$out/"
repo=https://github.com/agustinustheo/packmule
sed -e "s#](route/#](${repo}/blob/main/route/#g" \
    -e "s#](LICENSE)#](${repo}/blob/main/LICENSE)#g" \
    -e "s#href=\"LICENSE\"#href=\"${repo}/blob/main/LICENSE\"#g" \
    -e 's#src="assets/#src="/assets/#g' \
    README.md > "$out/index.md"
cp "$out/index.md" "$out/llms-full.txt"
echo "built $out"
