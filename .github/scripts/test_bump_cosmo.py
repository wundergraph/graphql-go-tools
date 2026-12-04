"""Exercise the rolling PR lifecycle against local git and an in-memory GitHub API."""

import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import bump_cosmo as bump


class SyncTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.addCleanup(os.chdir, Path.cwd())
        os.chdir(tmp.name)
        env = patch.dict(os.environ, GIT_CONFIG_GLOBAL=os.devnull, GIT_AUTHOR_NAME="Test", GIT_COMMITTER_NAME="Test",
                         GIT_AUTHOR_EMAIL="test@example.org", GIT_COMMITTER_EMAIL="test@example.org")
        env.start()
        self.addCleanup(env.stop)
        self.prs = []
        self.comments = {}
        self.tags = ["v2.35.0", "v2.35.1", "v2.35.2", "v2.36.0"]
        self.shas = {}
        bump.run("git", "init", "-qb", "master")
        Path("v2").mkdir()
        notes = ""
        for tag in self.tags:
            notes = f"## [{tag[1:]}](example)\n\n* Change for {tag}\n\n" + notes
            Path("v2/CHANGELOG.md").write_text(notes)
            bump.run("git", "add", "v2")
            bump.run("git", "commit", "-qm", tag)
            bump.run("git", "tag", tag)
            self.shas[tag] = bump.run("git", "rev-parse", "HEAD")

        bump.run("git", "init", "--bare", "-qb", "main", "origin")
        bump.run("git", "clone", "-q", "origin", "cosmo")
        for module in bump.MODULES:
            path = Path("cosmo", module)
            path.mkdir()
            (path / "go.mod").write_text(f"module {module}\nrequire {bump.ENGINE} v2.35.0\n")
            (path / "go.sum").touch()
        Path("cosmo/Makefile").write_text(
            "pin-engine:\n\tfor dir in router router-tests; do "
            f"(cd $$dir && go mod edit -require={bump.ENGINE}@$(COMMIT)); done\n")
        bump.git("add", ".")
        bump.git("commit", "-qm", "base")
        bump.git("push", "origin", "HEAD:main")

    def api(self, repo, path, method="GET", **fields):
        tag = os.environ["RELEASE_TAG"]
        if repo == bump.COSMO:
            if not path:
                return {"default_branch": "main"}
            if method == "POST":
                pr = dict(fields, number=len(self.prs) + 1, html_url="cosmo/pr", state="open")
                self.prs.append(pr)
                return pr
            if method == "PATCH":
                self.prs[-1].update(fields)
                return self.prs[-1]
            return [pr for pr in self.prs if all(pr[k] == v for k, v in
                    dict(fields, head=fields["head"].split(":")[1]).items())]
        if path.startswith("releases/tags/"):
            return {"draft": False}
        if path.startswith("commits/"):
            return [dict(merged_at="today", merge_commit_sha=self.shas[tag],
                         title=f"chore(master): release {tag[1:]}",
                         head={"ref": "release-please--branches--master--components--graphql-go-tools"},
                         base={"ref": "master"}, number=self.tags.index(tag), html_url="upstream/pr")]
        if method == "POST":
            self.comments[path] = [dict(fields, id=1, user={"login": "github-actions[bot]"})]
            return {}
        return self.comments.get(path.split("?")[0], [])

    def sync(self, tag):
        with patch.object(bump, "api", self.api), patch.dict(os.environ, RELEASE_TAG=tag):
            bump.sync()

    def test_lifecycle(self):
        self.sync("v2.35.1")
        self.sync("v2.35.2")
        self.assertEqual(len(self.prs), 1)
        body = self.prs[0]["body"]
        self.assertIn("Change for v2.35.1", body)
        self.assertIn("Change for v2.35.2", body)
        self.assertNotIn("Change for v2.35.0", body)
        self.assertNotIn("Change for v2.36.0", body)
        commit = bump.git("rev-parse", f"origin/{bump.BRANCH}")
        self.comments.clear()  # Retry after successful PR update but failed backlink.
        self.sync("v2.35.2")
        self.assertEqual(len(self.comments), 1)
        self.sync("v2.35.1")
        self.assertEqual(bump.git("rev-parse", f"origin/{bump.BRANCH}"), commit)
        bump.git("push", "origin", f"{commit}:main")
        self.prs[0].update(state="closed", merged_at="today")
        self.comments.clear()
        self.sync("v2.35.2")
        self.assertEqual(len(self.comments), 1)
        self.sync("v2.36.0")
        self.assertEqual(len(self.prs), 2)
        self.assertNotIn("Change for v2.35.2", self.prs[-1]["body"])


if __name__ == "__main__":
    unittest.main()
