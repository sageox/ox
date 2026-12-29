"""Run scripts/smoketest/smoke-test.sh against a fake SageOx server.

The run is given a HOME that holds a login, standing in for the developer's
own. Two promises are checked: nothing runs after a sign-in that fails, and
that login is never touched, not even by a run that is force-killed.
"""

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import unittest


SMOKE_TEST = Path(__file__).resolve().parent / "smoketest" / "smoke-test.sh"
EMAIL = "test-ox-cli@sageox.ai"
# Quotes, a backslash and a space: a password pasted into JSON by hand breaks.
PASSWORD = "fixture \"pass\\word' 1"
USER_CODE = "ABCD2345"
REAL_LOGIN = b'{"tokens": {"https://sageox.ai": {"access_token": "the-developers-own"}}}\n'

# Stands in for ox: records each call and the environment it saw, and signs in
# the way `ox login` does, by polling until the device code is approved.
FAKE_OX = f"#!{sys.executable}\n" + r'''
import json, os, pathlib, sys, time, urllib.error, urllib.request

root = pathlib.Path(__file__).resolve().parent
with (root / "calls.jsonl").open("a") as log:
    log.write(json.dumps({"args": sys.argv[1:], "env": dict(os.environ), "cwd": os.getcwd()}) + "\n")
args = sys.argv[1:]
config = pathlib.Path(os.environ.get("XDG_CONFIG_HOME") or os.environ["HOME"] + "/.config") / "sageox"

if args[:1] == ["login"]:
    print("Visit: https://test.sageox.ai/device?user_code=ABCD2345")
    print("Code:  ABCD2345  (match this in your browser)", flush=True)
    for _ in range(100):
        try:
            urllib.request.urlopen(os.environ["SAGEOX_ENDPOINT"] + "/fake/approved").read()
            break
        except urllib.error.HTTPError:
            time.sleep(0.05)
    else:
        sys.exit("never approved")
    config.mkdir(parents=True, exist_ok=True)
    (config / "auth.json").write_text("smoke-test login")
elif args == ["team", "list", "--json"]:
    print(json.dumps({"teams": [{"team_id": "team_b"}, {"team_id": "team_a"}]}))
elif args[:1] == ["init"]:
    if (root / "hang-in-init").exists():
        (root / "init-reached").touch()
        time.sleep(60)
    if "--team" not in args:
        sys.exit("cannot choose a team without interactive input")
    pathlib.Path(".sageox").mkdir(exist_ok=True)
    pathlib.Path(".sageox/.repo_fake").touch()
    pathlib.Path(".sageox/config.json").write_text("{}")
elif args == ["status", "--json"]:
    signed_in = (config / "auth.json").exists()
    print(json.dumps({"auth": {"authenticated": signed_in, "user": {"email": "test-ox-cli@sageox.ai"}},
                      "project": {"initialized": True}}))
elif args == ["agent", "prime", "--format", "json"]:
    print(json.dumps({"status": "fresh", "agent_id": "OxTest", "agent_supported": True, "attribution": {}}))
elif args == ["session", "list"]:
    if (root / "fail-session-list").exists():
        sys.exit("session list broke")
    print("No sessions")
'''


class FakeServer(BaseHTTPRequestHandler):
    """The sign-in and device-approval endpoints the web app serves."""

    def log_message(self, *args):
        pass

    def reply(self, status, body, cookie=None):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        if cookie:
            self.send_header("Set-Cookie", cookie)
        self.end_headers()
        self.wfile.write(data)

    def signed_in(self):
        return "session=fake-session" in (self.headers.get("Cookie") or "")

    def do_GET(self):
        state = self.server.state
        if self.path == "/fake/approved":
            return self.reply(200 if state["approved"] else 425, {})
        if self.path == f"/api/auth/device?user_code={USER_CODE}" and self.signed_in():
            state["claimed"] = True
            return self.reply(200, {"user_code": USER_CODE, "status": "pending"})
        return self.reply(404, {"message": "Not Found"})

    def do_POST(self):
        state = self.server.state
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
        if self.path == "/api/auth/sign-in/email":
            if body != {"email": EMAIL, "password": PASSWORD}:
                return self.reply(401, {"code": "INVALID_EMAIL_OR_PASSWORD"})
            return self.reply(200, {"token": "fake-session"}, "session=fake-session; Path=/; HttpOnly")
        if self.path == "/api/auth/device/approve" and self.signed_in():
            # Better Auth refuses a cookie-bearing POST without a trusted Origin,
            # and an approval for a code this session has not looked up first.
            if self.headers.get("Origin") != self.server.origin or not state["claimed"]:
                return self.reply(403, {"code": "FORBIDDEN"})
            if state["refuse_approval"] or body != {"userCode": USER_CODE}:
                return self.reply(400, {"error": "invalid_request"})
            state["approved"] = True
            return self.reply(200, {"success": True})
        return self.reply(404, {"message": "Not Found"})


class SmokeTestScriptTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.root, ignore_errors=True)
        self.home = self.root / "home"
        self.login = self.home / ".config" / "sageox" / "auth.json"
        self.login.parent.mkdir(parents=True)
        self.login.write_bytes(REAL_LOGIN)
        self.home_before = self.home_files()
        self.ox = self.root / "ox"
        self.ox.write_text(FAKE_OX)
        self.ox.chmod(0o755)

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), FakeServer)
        self.server.origin = f"http://127.0.0.1:{self.server.server_port}"
        self.server.state = {"claimed": False, "approved": False, "refuse_approval": False}
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)

    def home_files(self):
        return {str(p.relative_to(self.home)): p.read_bytes() for p in self.home.rglob("*") if p.is_file()}

    def environment(self, password, **extra):
        env = {
            "PATH": os.environ["PATH"],
            "HOME": str(self.home),
            "TMPDIR": str(self.root),
            "SAGEOX_ENDPOINT": self.server.origin,
            "OX_BINARY": str(self.ox),
            "GIT_CONFIG_GLOBAL": "/dev/null",
            **extra,
        }
        if password is not None:
            env["SAGEOX_CI_PASSWORD"] = password
        return env

    def run_smoke_test(self, password=PASSWORD, **extra):
        return subprocess.run(["bash", str(SMOKE_TEST)], env=self.environment(password, **extra),
                              capture_output=True, text=True, timeout=60)

    def calls(self):
        log = self.root / "calls.jsonl"
        return [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []

    def commands(self):
        return [" ".join(call["args"]) for call in self.calls()]

    def assert_only_sign_in_ran(self, result):
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual([c for c in self.commands() if not c.startswith("login")], [])
        self.assertEqual(self.home_files(), self.home_before)

    def test_wrong_password_stops_before_any_other_command(self):
        result = self.run_smoke_test("wrong")
        self.assert_only_sign_in_ran(result)
        self.assertNotIn("wrong", result.stdout + result.stderr)

    def test_missing_password_stops_before_any_command(self):
        result = self.run_smoke_test(None)
        self.assert_only_sign_in_ran(result)
        self.assertEqual(self.commands(), [])
        self.assertIn("SAGEOX_CI_PASSWORD", result.stdout + result.stderr)

    def test_refused_device_approval_stops_before_any_other_command(self):
        self.server.state["refuse_approval"] = True
        self.assert_only_sign_in_ran(self.run_smoke_test())

    def test_full_run_signs_in_and_leaves_the_developers_login_alone(self):
        result = self.run_smoke_test()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("init --quiet --team team_a", self.commands())
        self.assertEqual(self.home_files(), self.home_before)
        self.assertNotIn(PASSWORD, result.stdout + result.stderr)

    # Without SAGEOX_CI_TEAM_ID the video import never runs. Counted as passed,
    # it told a release that import works when nothing had checked it.
    def test_a_check_that_did_not_run_is_reported_as_skipped(self):
        result = self.run_smoke_test()
        output = re.sub(r"\x1b\[[0-9;]*m", "", result.stdout)
        self.assertEqual(result.returncode, 0, output + result.stderr)
        self.assertFalse([c for c in self.commands() if c.startswith("import")])
        self.assertIn("[SKIP] ox import (video)", output)
        self.assertNotIn("[PASS] ox import (video)", output)
        self.assertRegex(output, r"Tests run: +8\n")
        self.assertRegex(output, r"Tests passed: +8\n")
        self.assertRegex(output, r"Tests skipped: +1\n")
        self.assertNotIn("All smoke tests passed", output)

    def test_a_skipped_check_does_not_hide_a_failed_one(self):
        (self.root / "fail-session-list").touch()
        result = self.run_smoke_test()
        output = re.sub(r"\x1b\[[0-9;]*m", "", result.stdout)
        self.assertEqual(result.returncode, 1, output + result.stderr)
        self.assertIn("[FAIL] ox session list", output)
        self.assertRegex(output, r"Tests failed: +1\n")
        self.assertRegex(output, r"Tests skipped: +1\n")

    # A token, or an agent id, from the developer's shell would point ox at
    # their account or session; the keychain is shared by every HOME.
    def test_ox_sees_neither_the_developers_environment_nor_the_password(self):
        self.run_smoke_test(SAGEOX_TOKEN="the-developers-own", SAGEOX_AGENT_ID="OxDev1")
        calls = self.calls()
        self.assertTrue(calls)
        for call in calls:
            # run inside the ox checkout, ox would use the checkout's own team
            self.assertIn("/ox-smoke.", call["cwd"], call["args"])
            env = call["env"]
            self.assertNotEqual(env["HOME"], str(self.home), call["args"])
            for name in ("SAGEOX_TOKEN", "SAGEOX_AGENT_ID", "SAGEOX_CI_PASSWORD"):
                self.assertNotIn(name, env, call["args"])
            self.assertTrue(env.get("OX_GIT_CREDENTIALS_FILE"), "ox would use the OS keychain")

    def test_force_killed_run_leaves_the_developers_login_alone(self):
        (self.root / "hang-in-init").touch()
        run = subprocess.Popen(["bash", str(SMOKE_TEST)], env=self.environment(PASSWORD),
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
        try:
            deadline = time.time() + 30
            while not (self.root / "init-reached").exists():
                self.assertLess(time.time(), deadline, "the run never reached ox init")
                time.sleep(0.05)
        finally:
            os.killpg(run.pid, signal.SIGKILL)
            run.wait()
            for call in self.calls():  # a killed run cannot remove its own directory
                shutil.rmtree(call["env"].get("SMOKE_TEST_WORKDIR", ""), ignore_errors=True)
        self.assertEqual(self.home_files(), self.home_before)


if __name__ == "__main__":
    unittest.main()
