#!/usr/bin/env python3
"""remote-install.sh's functions that need no root, run under its own `set -euo pipefail`.

The script as a whole needs root and a real host (the e2e installs it on Linux); these run one function
cut out of it, with the paths pointed at a temporary folder:

- check_launchctl on macOS with a config that has no launchd action: grep finds no label and exits 1;
  the install must go on (2026-12-03: the laptop's install ended silently after enrolment, no service).
- refuse_enrolled: remove refuses an enrolled agent unless --force, and lets an unenrolled one through.
"""
import os
import re
import subprocess
import sys
import tempfile
import unittest

SCRIPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "remote-install.sh")


def function(name):
    with open(SCRIPT) as f:
        m = re.search(r"^%s\(\) \{\n.*?^\}\n" % re.escape(name), f.read(), re.S | re.M)
    if not m:
        raise AssertionError("no function %s in remote-install.sh" % name)
    return m.group(0)


def run(body, env):
    prog = "set -euo pipefail\nsay() { echo \"  $*\"; }\n" + body
    return subprocess.run(["bash", "-c", prog], capture_output=True, text=True, env=dict(os.environ, **env))


class CheckLaunchctl(unittest.TestCase):
    def config(self, text):
        d = tempfile.mkdtemp()
        with open(os.path.join(d, "config.json"), "w") as f:
            f.write(text)
        return d

    def test_no_label_goes_on(self):
        etc = self.config('{"host": "laptop", "actions": {"disk.df": {"class": "read", "argv": ["/bin/df"]}}}')
        p = run(function("check_launchctl") + "check_launchctl\necho AFTER\n", {"OS": "Darwin", "ETC": etc})
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertIn("AFTER", p.stdout)

    def test_label_is_checked(self):
        etc = self.config('{"actions": {"b": {"pre": {"label": "system/com.example.job"}}}}')
        stub = 'as_agent() { echo "$@" > "$ETC/asked"; echo "state = running"; }\nAGENT_USER=_flotilla\n'
        p = run(stub + function("check_launchctl") + "check_launchctl\necho AFTER\n", {"OS": "Darwin", "ETC": etc})
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertIn("can read system/com.example.job", p.stdout)
        with open(os.path.join(etc, "asked")) as f:
            self.assertEqual(f.read().split(), ["/bin/launchctl", "print", "system/com.example.job"])

    def test_linux_skips(self):
        p = run(function("check_launchctl") + "check_launchctl\necho AFTER\n", {"OS": "Linux", "ETC": "/nonexistent"})
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertIn("AFTER", p.stdout)


class RefuseEnrolled(unittest.TestCase):
    def state(self, enrolled):
        d = tempfile.mkdtemp()
        if enrolled:
            with open(os.path.join(d, "cert.pem"), "w") as f:
                f.write("-----BEGIN CERTIFICATE-----\n")
        return d

    def test_enrolled_is_refused(self):
        p = run(function("refuse_enrolled") + "refuse_enrolled\necho AFTER\n", {"STATE": self.state(True), "FORCE": "0"})
        self.assertEqual(p.returncode, 1)
        self.assertNotIn("AFTER", p.stdout)
        self.assertIn("REMOVE REFUSED", p.stderr)
        self.assertIn("upgrade", p.stderr)

    def test_force_goes_on(self):
        p = run(function("refuse_enrolled") + "refuse_enrolled\necho AFTER\n", {"STATE": self.state(True), "FORCE": "1"})
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertIn("AFTER", p.stdout)

    def test_not_enrolled_goes_on(self):
        p = run(function("refuse_enrolled") + "refuse_enrolled\necho AFTER\n", {"STATE": self.state(False), "FORCE": "0"})
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertIn("AFTER", p.stdout)


if __name__ == "__main__":
    sys.exit(unittest.main())
