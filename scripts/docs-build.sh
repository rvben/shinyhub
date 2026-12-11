#!/usr/bin/env bash
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
./scripts/docs-check-tracked.sh
python3 scripts/brand-assets.py check

# The pinned Zensical version builds every file under docs, including ignored
# internal notes. Stage only Git-visible sources, including new public edits.
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
python3 - "$work" <<'PY'
import pathlib
import shutil
import subprocess
import sys

stage = pathlib.Path(sys.argv[1])
files = subprocess.check_output(
    ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "docs"]
)
for name in set(files.decode().split("\0")):
    if not name:
        continue
    source = pathlib.Path(name)
    if not source.is_file():
        continue
    destination = stage / source
    destination.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(source, destination)
shutil.copy2("zensical.toml", stage / "zensical.toml")
shutil.copytree("docs-theme", stage / "docs-theme")
PY
# The logo downloads are the application's own SVGs, copied under public names.
python3 scripts/brand-assets.py stage "$work/docs"
(
  cd "$work"
  zensical build --clean
  # Each page's link-preview card is drawn from its built title and section.
  if python3 -c "import PIL" 2>/dev/null; then
    python3 "$root/scripts/social-cards.py" site site
  else
    uv run --no-project --with "$(grep -i '^pillow==' "$root/scripts/docs-requirements.txt")" \
      python3 "$root/scripts/social-cards.py" site site
  fi
  bash "$root/scripts/docs-verify-payload.sh"
)
# site/ contains generated output only. Replace stale pages after a successful
# build so removed documents cannot survive in the local preview.
mkdir -p site
rsync -a --delete "$work/site/" site/
