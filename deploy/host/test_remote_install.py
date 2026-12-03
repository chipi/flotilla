#!/usr/bin/env python3
"""remote-install.sh's functions that need no root, run under its own `set -euo pipefail`.

The script as a whole needs root and a real host (the e2e installs it on Linux); these run one function
cut out of it, with the paths pointed at a temporary folder:

- check_launchctl on macOS with a config that has no launchd action: grep finds no label and exits 1;
  the install must go on (2026-12-03: the laptop's install ended silently after enrolment, no service).
- refuse_enrolled: remove refuses an enrolled agent unless --force, and lets an unenrolled one through.
- start_systemd restarts a running agent, and start_launchd waits for the old job to unload before its bootstrap.
"""
import os
import re
import subprocess
import sys
import tempfile
import textwrap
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


def stubs(scripts):
    """A folder of stub commands for PATH, each recording its arguments to calls; the folder."""
    d = tempfile.mkdtemp()
    for name, body in scripts.items():
        p = os.path.join(d, name)
        with open(p, "w") as f:
            f.write("#!/usr/bin/env bash\necho \"%s $*\" >> %s/calls\n%s\n" % (name, d, body))
        os.chmod(p, 0o755)
    return d


def calls(d):
    p = os.path.join(d, "calls")
    return open(p).read().splitlines() if os.path.exists(p) else []


class StartService(unittest.TestCase):
    """2026-12-03, upgrading to sha-67b600c: on Linux `enable --now` left the running agent on its old binary
    (UPGRADE PASS, still the old version); on macOS bootstrap ran while bootout's job was still unloading and failed
    with 5 (Input/output error), leaving the agent down."""

    def test_systemd_restarts_a_running_agent(self):
        d = stubs({"systemctl": ""})
        p = run(function("start_systemd") + "start_systemd\n", {"PATH": d + os.pathsep + os.environ["PATH"]})
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertIn("systemctl restart flotilla-host", calls(d))

    def test_launchd_waits_for_the_old_job_to_unload(self):
        # print finds the old job twice more after bootout; a bootstrap before it is gone fails with 5
        body = textwrap.dedent("""\
            c="$(dirname "$0")/printed"
            case "$1" in
              bootout) echo 0 > "$c" ;;
              print) n=$(cat "$c"); echo $((n+1)) > "$c"; [ "$n" -lt 2 ] && exit 0; exit 113 ;;
              bootstrap) n=$(cat "$c"); [ "$n" -lt 3 ] && { echo "Bootstrap failed: 5: Input/output error" >&2; exit 5; }; exit 0 ;;
            esac""")
        d = stubs({"launchctl": body, "sleep": ""})
        p = run("die() { echo \"INSTALL FAIL: $*\" >&2; exit 1; }\n" + function("start_launchd") + "start_launchd\necho AFTER\n",
                {"PATH": d + os.pathsep + os.environ["PATH"], "LABEL": "com.flotilla.host", "PLIST": "/x.plist"})
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertIn("AFTER", p.stdout)
        self.assertEqual([c for c in calls(d) if c.startswith("launchctl bootstrap")], ["launchctl bootstrap system /x.plist"])

    def test_launchd_already_loaded_is_not_a_failure(self):
        # bootout left it loaded (print keeps finding it) and bootstrap says 5: the agent runs, the install goes on
        d = stubs({"launchctl": '[ "$1" = bootstrap ] && { echo "Bootstrap failed: 5" >&2; exit 5; }; exit 0', "sleep": ""})
        p = run("die() { echo \"INSTALL FAIL: $*\" >&2; exit 1; }\n" + function("start_launchd") + "start_launchd\necho AFTER\n",
                {"PATH": d + os.pathsep + os.environ["PATH"], "LABEL": "com.flotilla.host", "PLIST": "/x.plist"})
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertIn("AFTER", p.stdout)

    def test_launchd_that_never_loads_fails_the_install(self):
        d = stubs({"launchctl": '[ "$1" = bootstrap ] && exit 5; [ "$1" = print ] && exit 113; exit 0', "sleep": ""})
        p = run("die() { echo \"INSTALL FAIL: $*\" >&2; exit 1; }\n" + function("start_launchd") + "start_launchd\necho AFTER\n",
                {"PATH": d + os.pathsep + os.environ["PATH"], "LABEL": "com.flotilla.host", "PLIST": "/x.plist"})
        self.assertEqual(p.returncode, 1)
        self.assertNotIn("AFTER", p.stdout)
        self.assertIn("INSTALL FAIL: launchd", p.stderr)


if __name__ == "__main__":
    sys.exit(unittest.main())
