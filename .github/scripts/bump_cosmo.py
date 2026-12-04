"""Synchronize Cosmo's rolling engine bump PR with a published v2 release."""

import itertools
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile

UPSTREAM = "wundergraph/graphql-go-tools"
COSMO = "wundergraph/cosmo"
BRANCH = "automation/bump-graphql-go-tools-v2"
ENGINE = "github.com/wundergraph/graphql-go-tools/v2"
MODULES = ("router", "router-tests")


def run(*args, cwd=None, env=None):
    return subprocess.run(args, cwd=cwd, env=env, text=True,
                          stdout=subprocess.PIPE, check=True).stdout.strip()


def api(repo, path, method="GET", **fields):
    env = os.environ.copy()
    if repo == COSMO:
        env["GH_TOKEN"] = env["COSMO_TOKEN"]
    args = ["gh", "api", "--method", method, f"repos/{repo}/{path}".rstrip("/")]
    for key, value in fields.items():
        args.extend(["-f", f"{key}={value}"])
    return json.loads(run(*args, env=env))


def version(tag):
    match = re.fullmatch(r"v2\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?", tag)
    if not match:
        raise ValueError(f"Expected a v2 module version, got {tag!r}")
    minor, patch, pre = match.groups()
    parts = [(0, int(p)) if p.isdigit() else (1, p) for p in (pre or "").split(".")]
    return int(minor), int(patch), pre is None, parts


def changelog(content, old, target):
    headings = {m[1]: m.start() for m in re.finditer(
        r"^## \[([^\]]+)\]", content, re.MULTILINE)}
    start, end = (headings[tag[1:]] for tag in (target, old))
    if start >= end:
        raise ValueError(f"Invalid changelog range {old}..{target}")
    return content[start:end].strip()


def engine_version(manifest):
    with tempfile.NamedTemporaryFile(mode="w", suffix=".mod") as mod:
        mod.write(manifest)
        mod.flush()
        data = json.loads(run("go", "mod", "edit", "-json", mod.name))
    return next(req["Version"] for req in data["Require"] if req["Path"] == ENGINE)


def git(*args):
    return run("git", *args, cwd="cosmo")


def release_pr(sha, tag):
    prs = api(UPSTREAM, f"commits/{sha}/pulls")
    matches = [p for p in prs if p["merged_at"] and p["merge_commit_sha"] == sha
               and p["head"]["ref"] == f"release-please--branches--{p['base']['ref']}--components--graphql-go-tools"
               and p["title"].endswith(f"release {tag[1:]}")]
    if len(matches) != 1:
        raise ValueError(f"Expected one merged engine release PR for {tag} at {sha}")
    return matches[0]


def backlink(number, url):
    marker = "<!-- cosmo-engine-bump -->"
    body = f"{marker}\nCosmo dependency bump: {url}"
    endpoint = f"issues/{number}/comments"
    for page in itertools.count(1):
        comments = api(UPSTREAM, f"{endpoint}?per_page=100&page={page}")
        for comment in comments:
            if comment["user"]["login"] == "github-actions[bot]" and marker in comment["body"]:
                if comment["body"] != body:
                    api(UPSTREAM, f"issues/comments/{comment['id']}", "PATCH", body=body)
                return
        if len(comments) < 100:
            break
    api(UPSTREAM, endpoint, "POST", body=body)


def sync():
    tag = os.environ["RELEASE_TAG"]
    target = version(tag)
    release = api(UPSTREAM, f"releases/tags/{tag}")
    sha = run("git", "rev-parse", f"refs/tags/{tag}^{{commit}}")
    if release["draft"] or os.environ.get("RELEASE_SHA") not in (None, "", sha):
        raise ValueError(f"Expected published release {tag} at {sha}")

    base = api(COSMO, "")["default_branch"]
    git("fetch", "origin", f"refs/heads/{base}")
    git("checkout", "--detach", "FETCH_HEAD")
    old = engine_version(Path("cosmo/router/go.mod").read_text())
    title = f"fix(router): bump graphql-go-tools to {tag}"
    query = dict(base=base, head=f"wundergraph:{BRANCH}")
    if version(old) >= target:
        # A retry can arrive after the PR merged but before the backlink succeeded.
        for pr in api(COSMO, "pulls", state="closed", **query):
            if pr["merged_at"] and pr["title"] == title:
                backlink(release_pr(sha, tag)["number"], pr["html_url"])
                break
        return

    ref = f"refs/heads/{BRANCH}"
    remote = git("ls-remote", "--heads", "origin", ref).split()
    if remote:
        git("fetch", "origin", ref)
        if git("rev-parse", "FETCH_HEAD") != remote[0]:
            raise RuntimeError("Cosmo bump branch changed during fetch")
        pending = engine_version(git("show", "FETCH_HEAD:router/go.mod"))
        if version(pending) > target:
            return

    upstream_pr = release_pr(sha, tag)
    notes = changelog(run("git", "show", f"{sha}:v2/CHANGELOG.md"), old, tag)
    body = (f"Updates `{ENGINE}` from {old} to {tag} in router and router-tests.\n\n"
            f"Release PR: {upstream_pr['html_url']}\n\n"
            f"[Compare {old} to {tag}](https://github.com/{UPSTREAM}/compare/{old}...{tag})"
            f"\n\n## graphql-go-tools changelog\n\n{notes}")

    subprocess.run(["make", "pin-engine", f"COMMIT={tag}"], cwd="cosmo", check=True)
    for module in MODULES:
        if engine_version(Path(f"cosmo/{module}/go.mod").read_text()) != tag:
            raise ValueError(f"{module} did not resolve to {tag}")
        git("add", f"{module}/go.mod", f"{module}/go.sum")

    # Preserve the commit (and CI results) when retrying the same update.
    if not remote or git("rev-parse", "FETCH_HEAD^{tree}") != git("write-tree"):
        git("-c", "user.name=github-actions[bot]", "-c",
            "user.email=41898282+github-actions[bot]@users.noreply.github.com",
            "commit", "-m", title)
        git("push", f"--force-with-lease={ref}:{remote[0] if remote else ''}",
            "origin", f"HEAD:{ref}")

    prs = api(COSMO, "pulls", state="open", **query)
    if prs:
        pr = api(COSMO, f"pulls/{prs[0]['number']}", "PATCH", title=title, body=body)
    else:
        pr = api(COSMO, "pulls", "POST", head=BRANCH, base=base, title=title, body=body)
    backlink(upstream_pr["number"], pr["html_url"])


if __name__ == "__main__":
    sync()
