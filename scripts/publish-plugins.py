#!/usr/bin/env python3
"""Build first-party plugins. Only the publish subcommand writes to GitHub."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]
REPO = "skrashevich/quasar-bridge"
BRANCH = "plugin-catalog"
CATALOG = ROOT / "plugins/catalog"
OFFICIAL = json.loads((CATALOG / "official.json").read_text())
DIST = ROOT / "dist/plugins"


def output(*args, cwd=ROOT):
    return subprocess.check_output(args, cwd=cwd, text=True).strip()


def run(*args, **kwargs):
    subprocess.run(args, check=True, **kwargs)


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def build():
    DIST.mkdir(parents=True)
    for plugin, example in OFFICIAL.items():
        print(f"Building {plugin}", flush=True)
        dst = DIST / plugin
        if example == "airplay":
            run("python3", "scripts/build-airplay-plugin.py", "--upx", "--output", dst)
            run("python3", "scripts/build-source-package.py")
            for name in ("quasar-bridge-source.tar.gz", "quasar-bridge-source.tar.gz.sha256"):
                shutil.copyfile(ROOT / "dist" / name, dst / name)
            src = ROOT
        else:
            src = ROOT / "dist" / ("src-" + plugin)
            run("sh", "plugins/export.sh", example, src)
            dst.mkdir()
            ready = src
            if (src / "build.sh").exists():
                run("sh", "-ec", "go test ./*.go && sh build.sh", cwd=src)
                ready = src / "dist"
            manifest = json.loads((ready / "plugin.json").read_text())
            for name in ["plugin.json", *(a["file"] for a in manifest["artifacts"].values())]:
                shutil.copyfile(ready / name, dst / name)
        for name in ("LICENSE", "NOTICE"):
            shutil.copyfile(src / name, dst / name)
        if json.loads((dst / "plugin.json").read_text())["id"] != plugin:
            raise ValueError(f"{plugin}: unexpected manifest ID")
        run("go", "test", "./internal/plugins", "-count=1", "-run", "^TestBuiltPlugin$",
            env=dict(os.environ, QUASAR_TEST_PLUGIN_DIR=str(dst)))


def source_digest(example):
    # Detect code changes even when a newer compiler produces different binaries.
    src = ROOT / "plugins" / ("airplay" if example == "airplay" else
                              ("template/" if example in ("go", "sh") else "examples/") + example)
    files = [p for p in src.rglob("*") if p.suffix in (".go", ".sh", ".json")
             and not p.name.endswith("_test.go") and "dist" not in p.parts]
    if example == "airplay":
        files.extend(sorted((ROOT / "internal/airplayrpc").glob("*.go")))
    return hashlib.sha256("".join(sha(p) for p in sorted(files)).encode()).hexdigest()


def release(plugin, commit, previous):
    directory = DIST / plugin
    manifest = json.loads((directory / "plugin.json").read_text())
    tag = f"{plugin}-v{manifest['version']}"
    print(f"Checking {tag}", flush=True)
    stamp = f"<!-- plugin-source {source_digest(OFFICIAL[plugin])} -->"
    # Never overwrite a published version, even on a retry or a scheduled refresh.
    query = ["gh", "release", "view", tag, "-R", REPO, "--json", "isDraft,isPrerelease,body"]
    result = subprocess.run(query, capture_output=True, text=True)
    if result.returncode:
        if "release not found" not in result.stderr.lower() or (previous and previous["tag"] == tag):
            raise RuntimeError(f"Failed to inspect {tag}: {result.stderr}")
        notes = (f"{manifest['summary']}\n\nУстановка в Quasar Bridge через **Расширения → Каталог**. "
                 f"[Исходный код](https://github.com/{REPO}/tree/{commit}/plugins).\n\n{stamp}")
        run("gh", "release", "create", tag, "-R", REPO, "--target", commit, "--latest=false",
            "--title", f"{manifest['name']} · {manifest['version']}", "--notes", notes,
            *sorted(directory.iterdir()))
    meta = json.loads(output(*query))
    if meta["isDraft"] or meta["isPrerelease"]:
        raise ValueError(f"{tag} is not a stable release")
    if stamp not in meta["body"]:
        raise ValueError(f"{tag} sources changed. Increase the plugin version.")
    with tempfile.TemporaryDirectory() as tmp:
        run("gh", "release", "download", tag, "-R", REPO, "--pattern", "plugin.json", "--dir", tmp)
        published = Path(tmp) / "plugin.json"
        digest = sha(published)
        remote = json.loads(published.read_text())
    if previous and previous["tag"] == tag and digest != previous["manifest_sha256"]:
        raise ValueError(f"{tag} was replaced")
    if not result.returncode:
        # A compiler upgrade can change binaries. Reuse the original release.
        if "linux-sh" not in manifest["artifacts"]:
            manifest["artifacts"] = remote["artifacts"]
        if manifest != remote:
            raise ValueError(f"{tag} changed. Increase the plugin version.")
    elif digest != sha(directory / "plugin.json"):
        raise ValueError(f"{tag} manifest upload failed")
    return {"repository": REPO, "tag": tag, "manifest_sha256": digest}


def publish():
    commit = output("git", "rev-parse", "HEAD")
    with tempfile.TemporaryDirectory() as tmp:
        checkout = Path(tmp) / "index"
        def git(*args):
            return output("git", "-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential",
                          *args, cwd=checkout)

        checkout.mkdir()
        git("init", "-q", "-b", BRANCH)
        git("remote", "add", "origin", f"https://github.com/{REPO}.git")
        path = checkout / "catalog.json"
        old = {"entries": [], "revocations": [], "sequence": 0}
        if git("ls-remote", "--heads", "origin", f"refs/heads/{BRANCH}"):
            git("fetch", "-q", "--depth=1", "origin", f"refs/heads/{BRANCH}")
            git("checkout", "-q", "-B", BRANCH, "FETCH_HEAD")
            old = json.loads(path.read_text())
        previous = {c["id"]: c for c in old["entries"]}
        staging = Path(tmp) / "inputs"
        for kind in ("entries", "revocations"):
            shutil.copytree(CATALOG / kind, staging / kind)
        for plugin in OFFICIAL:
            entry = staging / "entries" / (plugin + ".json")
            if entry.exists():
                raise ValueError(f"Conflicting entry: {plugin}")
            entry.write_text(json.dumps(release(plugin, commit, previous.get(plugin))))
        # Verify every release using the same parser and download checks as Bridge.
        index = json.loads(output("go", "run", "./plugins/catalog", staging))
        if index["sequence"] <= old["sequence"] or not {r["sha256"] for r in old["revocations"]}.issubset(
                {r["sha256"] for r in index["revocations"]}):
            raise ValueError("Catalog rollback or removed revocation")
        path.write_text(json.dumps(index, indent=2, ensure_ascii=False) + "\n")
        git("add", "catalog.json")
        if os.getenv("GITHUB_ACTIONS"):
            git("config", "user.name", "github-actions[bot]")
            git("config", "user.email", "41898282+github-actions[bot]@users.noreply.github.com")
        git("commit", "-qm", f"Publish catalog from {commit[:12]} [skip ci]")
        git("push", "origin", f"HEAD:refs/heads/{BRANCH}")
        print(f"Published {len(index['entries'])} plugins from {commit}", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["build", "publish"])
    os.chdir(ROOT)
    {"build": build, "publish": publish}[parser.parse_args().action]()
