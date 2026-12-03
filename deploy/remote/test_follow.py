#!/usr/bin/env python3
"""Tests for follow.sh: the remote stack follows flotillad's version.

follow.sh runs for real against a throwaway origin and its clone (the deploy checkout), with a stub `systemctl` on
PATH that records its calls, so what it checks out, what it writes to .env and when it restarts the stack are
exercised without a machine.
"""
import os
import shutil
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
FOLLOW = os.path.join(HERE, "follow.sh")


def sh(cmd, cwd=None, env=None, check=True):
    r = subprocess.run(cmd, cwd=cwd, env=env, capture_output=True, text=True)
    if check and r.returncode != 0:
        raise AssertionError(f"{cmd}: {r.returncode}\n{r.stdout}\n{r.stderr}")
    return r


def git(repo, *args):
    return sh(["git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@example", *args]).stdout.strip()


class Follow(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        origin = os.path.join(self.tmp, "origin")
        os.makedirs(origin)
        git(origin, "init", "-q", "-b", "main")
        for n in ("one", "two"):
            with open(os.path.join(origin, n), "w") as f:
                f.write(n)
            git(origin, "add", n)
            git(origin, "commit", "-q", "-m", n)
        self.main = git(origin, "rev-parse", "--short=7", "HEAD")
        self.first = git(origin, "rev-parse", "--short=7", "HEAD~1")
        git(origin, "checkout", "-q", "-b", "side")
        with open(os.path.join(origin, "side"), "w") as f:
            f.write("side")
        git(origin, "add", "side")
        git(origin, "commit", "-q", "-m", "side")
        self.side = git(origin, "rev-parse", "--short=7", "HEAD")
        git(origin, "checkout", "-q", "main")
        self.checkout = os.path.join(self.tmp, "checkout")
        sh(["git", "clone", "-q", origin, self.checkout])
        git(self.checkout, "checkout", "-q", "--detach", self.first)
        git(self.checkout, "fetch", "-q", "origin", "side")

        self.remote = os.path.join(self.tmp, "remote")
        for ident in ("w-bugfix", "w-bugfix-act"):
            os.makedirs(os.path.join(self.remote, "state", ident))
        with open(os.path.join(self.remote, ".env"), "w") as f:
            f.write(f"FLOTILLA_NODE=n\nFLOTILLA_TAG=sha-{self.first}\nFLOTILLA_HOSTS_ADDR=a:1\n")
        bindir = os.path.join(self.tmp, "bin")
        os.makedirs(bindir)
        self.calls = os.path.join(self.tmp, "systemctl.calls")
        with open(os.path.join(bindir, "systemctl"), "w") as f:
            f.write(f'#!/usr/bin/env bash\necho "$*" >> {self.calls}\n')
        os.chmod(os.path.join(bindir, "systemctl"), 0o755)
        self.env = dict(os.environ, PATH=bindir + os.pathsep + os.environ["PATH"], FLOTILLA_REMOTE=self.remote,
                        FLOTILLA_CHECKOUT=self.checkout)

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def refused(self, ident, version):
        with open(os.path.join(self.remote, "state", ident, "flotillad-version"), "w") as f:
            f.write(version + "\n")

    def noted(self, ident, version):
        os.makedirs(os.path.join(self.remote, "follow"), exist_ok=True)
        with open(os.path.join(self.remote, "follow", ident + ".version"), "w") as f:
            f.write(version + "\n")

    def follow(self):
        return sh(["bash", FOLLOW], env=self.env, check=False)

    def tag(self):
        with open(os.path.join(self.remote, ".env")) as f:
            return [l.split("=", 1)[1].strip() for l in f if l.startswith("FLOTILLA_TAG=")][0]

    def restarts(self):
        if not os.path.exists(self.calls):
            return []
        with open(self.calls) as f:
            return f.read().splitlines()

    def left(self):
        return [i for i in os.listdir(os.path.join(self.remote, "state"))
                if os.path.exists(os.path.join(self.remote, "state", i, "flotillad-version"))]

    def test_follows_a_commit_on_main(self):
        self.refused("w-bugfix", f"sha-{self.main}")
        self.refused("w-bugfix-act", f"sha-{self.main}")
        r = self.follow()
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(self.tag(), f"sha-{self.main}")
        self.assertEqual(git(self.checkout, "rev-parse", "--short=7", "HEAD"), self.main)
        self.assertEqual(self.restarts(), ["--user restart flotilla-remote.service"])
        self.assertEqual(self.left(), [])
        with open(os.path.join(self.remote, ".env")) as f:
            self.assertIn("FLOTILLA_HOSTS_ADDR=a:1", f.read())

    def test_a_commit_not_on_main_is_not_followed(self):
        self.refused("w-bugfix", f"sha-{self.side}")
        r = self.follow()
        self.assertEqual(r.returncode, 1)
        self.assertIn("not a commit on origin/main", r.stderr)
        self.assertEqual(self.tag(), f"sha-{self.first}")
        self.assertEqual(git(self.checkout, "rev-parse", "--short=7", "HEAD"), self.first)
        self.assertEqual(self.restarts(), [])
        self.assertEqual(self.left(), [])

    def test_a_version_that_is_not_a_tag_is_ignored(self):
        self.refused("w-bugfix", "sha-1234567; reboot")
        r = self.follow()
        self.assertEqual(r.returncode, 0)
        self.assertIn("ignored a version that is not a tag", r.stdout)
        self.assertEqual(self.restarts(), [])
        self.assertEqual(self.left(), [])

    def test_already_at_the_tag_restarts_nothing(self):
        self.refused("w-bugfix", f"sha-{self.first}")
        r = self.follow()
        self.assertEqual(r.returncode, 0)
        self.assertIn("already at", r.stdout)
        self.assertEqual(self.restarts(), [])

    def test_a_tag_tried_in_the_last_ten_minutes_is_not_tried_again(self):
        self.refused("w-bugfix", f"sha-{self.side}")
        self.assertEqual(self.follow().returncode, 1)
        self.refused("w-bugfix", f"sha-{self.side}")
        r = self.follow()
        self.assertEqual(r.returncode, 0)
        self.assertIn("tried in the last 10 minutes", r.stdout)
        self.assertEqual(self.left(), [])

    def test_follows_a_note_in_the_follow_directory(self):
        self.noted("w-bugfix", f"sha-{self.main}")
        r = self.follow()
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(self.tag(), f"sha-{self.main}")
        self.assertEqual(self.restarts(), ["--user restart flotilla-remote.service"])
        self.assertEqual(os.listdir(os.path.join(self.remote, "follow")), [])

    def test_nothing_written_does_nothing(self):
        r = self.follow()
        self.assertEqual(r.returncode, 0)
        self.assertIn("nothing to follow", r.stdout)
        self.assertEqual(self.restarts(), [])


class PathUnit(unittest.TestCase):
    # systemd watches a path's directories with inotify, which stops at the first wildcard: a glob in a directory
    # (state/*/flotillad-version) never sees a file written under it, so the stack never followed (2026-12-03).
    def test_no_wildcard_in_a_watched_directory(self):
        with open(os.path.join(HERE, "flotilla-remote-follow.path")) as f:
            paths = [l.split("=", 1)[1].strip() for l in f if l.startswith("Path")]
        self.assertTrue(paths)
        for p in paths:
            self.assertFalse(any(c in os.path.dirname(p) for c in "*?["), p)


if __name__ == "__main__":
    unittest.main(verbosity=2)
