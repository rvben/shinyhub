"""Narrow Go tests only for known internal source changes on a green parent."""

import json
import os
from pathlib import Path
import re
import subprocess
import sys

# These tests scan Go source outside their import graph. The configuration
# inventory includes test files. The other scans exclude them.
SOURCE_READERS = {"cmd/shinyhub", "internal/metrics", "internal/ui", "internal/httpbuf"}
FILE = re.compile(r"internal/(?:[A-Za-z0-9_-]+/)+[A-Za-z0-9_-]+\.go")


def read(*args):
    return subprocess.check_output(args, text=True, timeout=60)


def changed(base):
    base = read("git", "rev-parse", "--verify", "--end-of-options", base + "^{commit}").strip()
    paths = read("git", "diff", "--no-renames", "--name-only", "-z", base, "--")
    paths += read("git", "ls-files", "--others", "--exclude-standard", "-z")
    files = paths.split("\0")[:-1]
    if not all(FILE.fullmatch(f) and Path(f).is_file() and not Path(f).is_symlink() for f in files):
        return []
    return files


def graph(race):
    fields = "Dir,ImportPath,Deps,TestImports,XTestImports,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles"
    flags = ["-race"] if race else []
    data = read("go", "list", "-mod=readonly", *flags, "-json=" + fields, "./...")
    decoder = json.JSONDecoder()
    pos = 0
    while pos < len(data):
        pkg, pos = decoder.raw_decode(data, pos)
        yield pkg
        while pos < len(data) and data[pos].isspace():
            pos += 1


def packages(files, race=False):
    if not files:
        return []
    sources = {}
    paths = {}
    deps = {}
    test_imports = {}
    for pkg in graph(race):
        directory = Path(pkg["Dir"]).relative_to(Path.cwd()).as_posix()
        name = pkg["ImportPath"]
        paths[name] = directory
        deps[name] = set(pkg.get("Deps", []))
        test_imports[name] = set(pkg.get("TestImports", [])) | set(pkg.get("XTestImports", []))
        for key in ("GoFiles", "CgoFiles", "TestGoFiles", "XTestGoFiles"):
            for file in pkg.get(key, []):
                sources[f"{directory}/{file}"] = name

    # A missing file can mean a build constraint or a nested module.
    if not all(f in sources for f in files):
        return []
    affected = {sources[f] for f in files if not f.endswith("_test.go")}
    readers = {"internal/config"}
    if affected:
        readers.update(SOURCE_READERS)
        # Deps is transitive. A dependency imported only by tests affects that
        # test binary, but cannot propagate to users of the package.
        affected |= {name for name, imports in deps.items() if imports & affected}
        affected |= {name for name, imports in test_imports.items() if imports & affected}
    affected.update(sources[f] for f in files)
    selected = readers | {paths[name] for name in affected}
    if not selected.issubset(paths.values()) or not all(
        re.fullmatch(r"[a-zA-Z0-9_/-]+", path) for path in selected
    ):
        return []
    return sorted("./" + path for path in selected)


def parent_run(base):
    repo = os.environ["GITHUB_REPOSITORY"]
    query = f"repos/{repo}/actions/workflows/ci.yml/runs?event=push&branch=main&head_sha={base}&per_page=1"
    return json.loads(read("gh", "api", query))["workflow_runs"][0]


def green(base):
    run = parent_run(base)
    return (run["head_sha"] == base and run["head_branch"] == "main" and run["event"] == "push"
            and run["status"] == "completed" and run["conclusion"] == "success")


def ci_files():
    base = os.environ.get("PUSH_BEFORE", "")
    if not re.fullmatch("[0-9a-f]{40}", base) or base == "0" * 40:
        return []
    if read("git", "rev-parse", "HEAD^").strip() != base:
        return []
    files = changed(base)
    return files if files and green(base) else []


def output(key, value):
    with open(os.environ["GITHUB_OUTPUT"], "a") as out:
        print(f"{key}={value}", file=out)


def main():
    mode = sys.argv[1]
    try:
        if mode == "check":
            files = ci_files()
            if files:
                output("files", " ".join(files))
            else:
                print("Using full Go suites")
            return
        if mode == "plan":
            files = os.environ["CHANGED_GO_FILES"].split()
            normal = packages(files)
            race = packages(files, race=True)
            if normal and race:
                for key, chosen in (("normal", normal), ("race", race)):
                    print(key, *chosen)
                    output(key, " ".join(chosen))
            else:
                print("Using full Go suites")
            return
        if mode != "local":
            raise SystemExit("expected check, plan or local")
        selected = packages(changed(os.environ.get("BASE", "HEAD")))
    except (OSError, subprocess.SubprocessError, ValueError, IndexError, KeyError, TypeError) as exc:
        print(f"Using full Go suites ({exc})", file=sys.stderr)
        if mode != "local":
            return
        selected = []
    print(" ".join(selected) or "./...")


if __name__ == "__main__":
    main()
