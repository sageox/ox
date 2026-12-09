"""Run install.sh's release install against a fake GitHub (issue #1333)."""

import hashlib
import io
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time
import unittest
from urllib.parse import urlparse


REPO_ROOT = Path(__file__).resolve().parents[1]
INSTALL_SH = REPO_ROOT / "scripts" / "install.sh"
VERSION = "v0.25.0"
PLATFORM = "linux_amd64"
ARCHIVE = f"ox_{VERSION[1:]}_{PLATFORM}.tar.gz"
RELEASES = "https://github.com/sageox/ox/releases"
SYSTEM_TOOLS = ["bash", "cat", "chmod", "cut", "dirname", "basename", "grep",
                "env", "gzip", "head", "mkdir", "mktemp", "mv", "rm", "sed", "sha256sum",
                "sleep", "tail", "tar", "tr", "uname"]

# Stands in for curl or wget. api.github.com always answers like an IP that has
# used its 60 anonymous requests this hour; github.com serves the release.
FAKE_DOWNLOADER = f"#!{sys.executable}\n" + r'''
import json
import os
from pathlib import Path
import sys

root = Path(os.environ["OX_INSTALL_TEST_ROOT"])
tool = Path(sys.argv[0]).name
args = sys.argv[1:]
urls = [a for a in args if a.startswith("https://")]
url = urls[-1]
with (root / "requests.jsonl").open("a") as log:
    log.write(json.dumps({"tool": tool, "args": args}) + "\n")

if url.startswith("https://api.github.com/"):
    if tool == "wget":
        sys.stderr.write("  HTTP/1.1 403 rate limit exceeded\n")
        sys.exit(8)
    sys.stderr.write("curl: (22) The requested URL returned error: 403\n")
    sys.exit(22)

releases = "https://github.com/sageox/ox/releases"
tag_url = releases + "/tag/" + os.environ["OX_INSTALL_TEST_VERSION"]
if url == releases + "/latest":
    if tool == "curl":
        sys.stdout.write(tag_url)
        sys.exit(0)
    sys.stderr.write("  HTTP/1.1 302 Found\n  Location: " + tag_url + "\n")
    sys.exit(8)

assets = root / "assets"
prefix = releases + "/download/" + os.environ["OX_INSTALL_TEST_VERSION"] + "/"
asset = assets / url[len(prefix):] if url.startswith(prefix) else None
if asset is None or not asset.is_file():
    sys.exit(22 if tool == "curl" else 8)
out = None
for flag in ("-o", "-O"):
    if flag in args:
        out = args[args.index(flag) + 1]
if out in (None, "/dev/null"):
    if tool == "curl" and "-w" in args:
        sys.stdout.write("200")
    sys.exit(0)
Path(out).write_bytes(asset.read_bytes())
'''


class InstallFromReleaseTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="ox-install-sh-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()
        self.bin = self.root / "bin"
        self.bin.mkdir()
        for tool in SYSTEM_TOOLS:
            path = shutil.which(tool)
            if path is None:
                self.skipTest(f"{tool} is required")
            (self.bin / tool).symlink_to(path)
        self.install_dir = self.root / "install"
        self.install_dir.mkdir()
        assets = self.root / "assets"
        assets.mkdir()
        archive = io.BytesIO()
        with tarfile.open(fileobj=archive, mode="w:gz") as tar:
            body = b"#!/bin/sh\necho ox\n"
            info = tarfile.TarInfo("ox")
            info.size = len(body)
            info.mode = 0o755
            tar.addfile(info, io.BytesIO(body))
        (assets / ARCHIVE).write_bytes(archive.getvalue())
        digest = hashlib.sha256(archive.getvalue()).hexdigest()
        (assets / "checksums.txt").write_text(f"{digest}  {ARCHIVE}\n")

    def use_downloader(self, tool):
        path = self.bin / tool
        path.write_text(FAKE_DOWNLOADER)
        path.chmod(0o755)

    def install(self):
        script = (f'source "{INSTALL_SH}"\n'
                  f'default_install_dir() {{ echo "{self.install_dir}"; }}\n'
                  f'install_from_release {PLATFORM}\n')
        env = {"PATH": str(self.bin), "HOME": str(self.root),
               "TMPDIR": str(self.root), "OX_INSTALL_TEST_ROOT": str(self.root),
               "OX_INSTALL_TEST_VERSION": VERSION}
        return subprocess.run([str(self.bin / "bash"), "-c", script], env=env,
                              cwd=self.root, capture_output=True, text=True,
                              timeout=60)

    def finish(self):
        """Run the closing step after a release install and capture what it prints."""
        script = (f'source "{INSTALL_SH}"\n'
                  f'default_install_dir() {{ echo "{self.install_dir}"; }}\n'
                  f'install_from_release {PLATFORM} >/dev/null\n'
                  f'finish_install\n')
        env = {"PATH": f"{self.install_dir}:{self.bin}", "HOME": str(self.root),
               "TMPDIR": str(self.root), "OX_INSTALL_TEST_ROOT": str(self.root),
               "OX_INSTALL_TEST_VERSION": VERSION}
        return subprocess.run([str(self.bin / "bash"), "-c", script], env=env,
                              cwd=self.root, capture_output=True, text=True,
                              timeout=60)

    def requested_urls(self):
        log = self.root / "requests.jsonl"
        if not log.exists():
            return []
        return [a for line in log.read_text().splitlines()
                for a in json.loads(line)["args"] if a.startswith("https://")]

    def assert_installed_without_api(self, result):
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertTrue((self.install_dir / "ox").is_file())
        self.assertIn(f"Latest version: {VERSION}", result.stdout)
        self.assertIn("Verifying checksum...", result.stdout)
        urls = self.requested_urls()
        self.assertFalse([u for u in urls if urlparse(u).hostname == "api.github.com"], urls)
        self.assertIn(f"{RELEASES}/download/{VERSION}/{ARCHIVE}", urls)
        self.assertIn(f"{RELEASES}/download/{VERSION}/checksums.txt", urls)

    def test_installs_with_curl_when_api_rate_limited(self):
        self.use_downloader("curl")
        self.assert_installed_without_api(self.install())

    def test_installs_with_wget_when_api_rate_limited(self):
        self.use_downloader("wget")
        self.assert_installed_without_api(self.install())

    def test_still_refuses_archive_that_fails_checksum(self):
        self.use_downloader("curl")
        (self.root / "assets" / "checksums.txt").write_text(f"{'0' * 64}  {ARCHIVE}\n")
        result = self.install()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Checksum verification failed", result.stdout + result.stderr)
        self.assertFalse((self.install_dir / "ox").exists())

    def test_platform_without_archive_falls_back(self):
        self.use_downloader("curl")
        (self.root / "assets" / ARCHIVE).unlink()
        result = self.install()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("No prebuilt archive available", result.stdout + result.stderr)
        self.assertFalse((self.install_dir / "ox").exists())

    def test_next_steps_cover_a_repo_that_is_already_set_up(self):
        """A second machine has no guide: `ox init` joins a repo that already has .sageox/.

        Failure prevented: the installer names one path, for a new repo, so a
        coworker on a second machine runs `ox init`, hits the old "pull first"
        stop, and has no line to read that says what an existing repo needs.
        """
        self.use_downloader("curl")
        result = self.finish()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        steps = result.stdout.split("Get started:", 1)[1]
        self.assertIn("New repo", steps)
        self.assertIn("Existing repo", steps)
        existing = steps.split("Existing repo", 1)[1]
        self.assertIn(".sageox/", existing)
        self.assertIn("git pull", existing)
        self.assertIn("ox login", existing)
        self.assertIn("ox init", existing)


class ZshenvPathTest(unittest.TestCase):
    """The installer adds ox to ~/.zshenv itself instead of printing a line to paste.

    A hook that runs in `zsh -c`, and any zsh that starts an AI coding tool,
    reads ~/.zshenv. Printed advice went unread (issue #1280), so sessions
    never recorded. The block written here must match the one
    `ox doctor --fix-slug ox-in-path` writes (internal/doctor/checks/zshenv_path.go).
    """

    BLOCK_START = "# >>> ox >>>"
    BLOCK_END = "# <<< ox <<<"

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="ox-install-zshenv-")
        self.addCleanup(self.temp.cleanup)
        self.home = Path(self.temp.name).resolve() / "home"
        self.home.mkdir()
        self.bin = Path(self.temp.name).resolve() / "bin"
        self.bin.mkdir()
        for tool in SYSTEM_TOOLS:
            path = shutil.which(tool)
            if path is None:
                self.skipTest(f"{tool} is required")
            (self.bin / tool).symlink_to(path)
        self.install_dir = self.home / ".local" / "bin"
        self.zshenv = self.home / ".zshenv"

    def block_line(self, directory=None):
        """The one line inside the block. It skips the export when the directory
        is already a PATH entry, so a nested zsh does not add it again."""
        directory = directory or self.install_dir
        return f'case ":$PATH:" in *":{directory}:"*) ;; *) export PATH="${{PATH:+$PATH:}}{directory}" ;; esac'

    def block(self, directory=None):
        return f'{self.BLOCK_START}\n{self.block_line(directory)}\n{self.BLOCK_END}\n'

    def warn(self, shell="/bin/zsh", **extra_env):
        script = (f'source "{INSTALL_SH}"\n'
                  f'print_path_warning "{self.install_dir}/ox"\n')
        env = {"PATH": str(self.bin), "HOME": str(self.home), "SHELL": shell}
        env.update(extra_env)
        return subprocess.run([str(self.bin / "bash"), "-c", script], env=env,
                              cwd=self.home, capture_output=True, text=True,
                              timeout=60)

    def test_zsh_install_writes_the_block_and_says_how_to_undo(self):
        result = self.warn()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.zshenv.read_text(), self.block())
        out = result.stdout
        self.assertIn("~/.zshenv", out)
        self.assertIn("Open a new terminal, then restart your AI coding tool", out)
        self.assertIn(self.BLOCK_START, out, "must say which lines to delete to undo")
        self.assertIn("SAGEOX_NO_MODIFY_PATH", out)
        self.assertNotIn("Add this line to", out, "the line is written, not left for the user")

    def test_running_the_installer_twice_keeps_one_block(self):
        self.warn()
        self.warn()
        self.assertEqual(self.zshenv.read_text(), self.block())

    def test_existing_content_is_kept_and_the_block_starts_on_its_own_line(self):
        self.zshenv.write_text("export EDITOR=vim")  # no trailing newline
        self.warn()
        self.assertEqual(self.zshenv.read_text(), "export EDITOR=vim\n\n" + self.block())

        self.zshenv.write_text("export EDITOR=vim\n")
        self.warn()
        self.assertEqual(self.zshenv.read_text(), "export EDITOR=vim\n\n" + self.block())

    def test_opt_out_prints_the_line_and_writes_nothing(self):
        result = self.warn(SAGEOX_NO_MODIFY_PATH="1")
        self.assertFalse(self.zshenv.exists())
        self.assertIn("Add this line to ~/.zshenv", result.stdout)
        self.assertIn(f'export PATH="$PATH:{self.install_dir}"', result.stdout)
        self.assertIn("SAGEOX_NO_MODIFY_PATH", result.stdout)

    def test_a_symlinked_zshenv_is_left_to_the_dotfile_manager(self):
        target = self.home / "dotfiles-zshenv"
        target.write_text("managed=1\n")
        self.zshenv.symlink_to(target)
        result = self.warn()
        self.assertEqual(target.read_text(), "managed=1\n")
        self.assertIn("Add this line to ~/.zshenv", result.stdout)
        self.assertIn("symlink", result.stdout)

    def test_zdotdir_means_zsh_reads_another_file(self):
        result = self.warn(ZDOTDIR=str(self.home / "zdot"))
        self.assertFalse(self.zshenv.exists())
        self.assertIn("ZDOTDIR", result.stdout)
        self.assertIn(f"Add this line to {self.home}/zdot/.zshenv", result.stdout)

    def test_a_block_naming_another_directory_is_not_edited_by_the_installer(self):
        old = self.block(self.home / "old" / "bin")
        self.zshenv.write_text(old)
        result = self.warn()
        self.assertEqual(self.zshenv.read_text(), old)
        self.assertIn("ox doctor --fix-slug ox-in-path", result.stdout)

    def test_other_shells_keep_the_advice_and_no_file_is_written(self):
        for shell in ("/bin/bash", "/usr/bin/fish", "/bin/sh"):
            result = self.warn(shell=shell)
            self.assertEqual(sorted(p.name for p in self.home.iterdir()), [], shell)
            self.assertIn("Then restart your AI coding tool", result.stdout, shell)

    def test_a_directory_with_a_newline_is_never_written_into_zshenv(self):
        script = (f'source "{INSTALL_SH}"\n'
                  f"print_path_warning $'{self.home}/bad\\nrm -rf ~/ox'\n")
        env = {"PATH": str(self.bin), "HOME": str(self.home), "SHELL": "/bin/zsh"}
        result = subprocess.run([str(self.bin / "bash"), "-c", script], env=env,
                                cwd=self.home, capture_output=True, text=True, timeout=60)
        self.assertFalse(self.zshenv.exists(), result.stdout)
        self.assertIn("newline", result.stdout)

    def test_a_colon_in_the_directory_is_never_written(self):
        script = (f'source "{INSTALL_SH}"\n'
                  f'print_path_warning "{self.home}/a:v1/bin/ox"\n')
        env = {"PATH": str(self.bin), "HOME": str(self.home), "SHELL": "/bin/zsh"}
        result = subprocess.run([str(self.bin / "bash"), "-c", script], env=env,
                                cwd=self.home, capture_output=True, text=True, timeout=60)
        self.assertFalse(self.zshenv.exists(), result.stdout)
        self.assertIn("colon", result.stdout)

    def test_a_new_zshenv_is_private_even_under_a_loose_umask(self):
        script = (f'umask 0002\nsource "{INSTALL_SH}"\n'
                  f'print_path_warning "{self.install_dir}/ox"\n')
        env = {"PATH": str(self.bin), "HOME": str(self.home), "SHELL": "/bin/zsh"}
        subprocess.run([str(self.bin / "bash"), "-c", script], env=env,
                       cwd=self.home, capture_output=True, text=True, timeout=60)
        self.assertEqual(oct(self.zshenv.stat().st_mode & 0o777), "0o600")

    def finish(self, shell="/bin/zsh", on_path=False, install_dir=None, setup="", **extra_env):
        """Run finish_install for an ox that already sits in install_dir.
        `setup` is shell code that runs after the installer is sourced."""
        install_dir = install_dir or self.install_dir
        install_dir.mkdir(parents=True, exist_ok=True)
        fake = install_dir / "ox"
        fake.write_text("#!/bin/sh\necho 'ox 0.0.0'\n")
        fake.chmod(0o755)
        path = str(self.bin) + (f":{install_dir}" if on_path else "")
        script = (f'source "{INSTALL_SH}"\n'
                  f'{setup}\n'
                  f'LAST_INSTALL_PATH="{fake}"\n'
                  'finish_install\n')
        env = {"PATH": path, "HOME": str(self.home), "SHELL": shell}
        env.update(extra_env)
        return subprocess.run([str(self.bin / "bash"), "-c", script], env=env,
                              cwd=self.home, capture_output=True, text=True, timeout=60)

    def test_install_succeeds_once_zshenv_has_the_path(self):
        result = self.finish()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.zshenv.read_text(), self.block())
        self.assertIn("Added", result.stdout)
        self.assertNotIn("not in PATH", result.stdout + result.stderr)

    def test_install_still_fails_when_zshenv_may_not_be_written(self):
        result = self.finish(SAGEOX_NO_MODIFY_PATH="1")
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertFalse(self.zshenv.exists())
        self.assertIn("not in PATH", result.stdout + result.stderr)

    def test_install_still_fails_for_bash_when_ox_is_off_path(self):
        result = self.finish(shell="/bin/bash")
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertFalse(self.zshenv.exists())

    def test_zsh_user_whose_zshrc_has_the_dir_still_gets_the_zshenv_block(self):
        # the terminal finds ox (PATH set in ~/.zshrc), hooks do not
        result = self.finish(on_path=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.zshenv.read_text(), self.block())

    def test_a_directory_outside_home_on_path_still_gets_the_block(self):
        # /usr/local/bin is on the terminal PATH, not on the default PATH a hook shell starts with
        other = Path(self.temp.name).resolve() / "usr-local-bin"
        result = self.finish(on_path=True, install_dir=other)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.zshenv.read_text(), self.block(other))

    def test_the_default_hook_path_needs_no_block(self):
        for directory, expected in (("/usr/bin", 0), ("/bin", 0), ("/usr/sbin", 0),
                                    ("/sbin", 0), ("/usr/local/bin", 1), (str(self.install_dir), 1)):
            script = f'source "{INSTALL_SH}"\nin_default_hook_path "{directory}"\n'
            result = subprocess.run([str(self.bin / "bash"), "-c", script],
                                    env={"PATH": str(self.bin)}, capture_output=True, text=True)
            self.assertEqual(result.returncode, expected, directory)

    def test_a_matching_line_outside_the_block_is_not_a_match(self):
        old = self.block(self.home / "old" / "bin")
        line = self.block_line() + "\n"
        self.zshenv.write_text(old + "f() {\n" + line + "}\n")
        result = self.warn()
        self.assertEqual(self.zshenv.read_text(), old + "f() {\n" + line + "}\n")
        self.assertIn("ox doctor --fix-slug ox-in-path", result.stdout)

    def test_zdotdir_advice_names_the_file_zsh_reads(self):
        zdot = self.home / "zdot"
        result = self.warn(ZDOTDIR=str(zdot))
        self.assertIn(f"Add this line to {zdot}/.zshenv", result.stdout)
        self.assertIn(f">> '{zdot}/.zshenv'", result.stdout)
        self.assertNotIn("Add this line to ~/.zshenv", result.stdout)
        self.assertFalse(self.zshenv.exists())

    def test_an_unset_path_gains_no_working_directory_entry(self):
        # an empty PATH entry means the current directory
        zsh = shutil.which("zsh")
        if zsh is None:
            self.skipTest("zsh is required")
        self.zshenv.write_text("unset PATH\n")
        self.warn()
        shown = subprocess.run(
            [zsh, "-c", 'print -r -- "[$PATH]"'], capture_output=True, text=True,
            timeout=60, env={"HOME": str(self.home), "PATH": "/usr/bin:/bin"})
        self.assertEqual(shown.stdout.strip(), f"[{self.install_dir}]", shown.stderr)

    def run_sh(self, body, **extra_env):
        env = {"PATH": str(self.bin), "HOME": str(self.home), "SHELL": "/bin/zsh"}
        env.update(extra_env)
        return subprocess.run([str(self.bin / "bash"), "-c", f'source "{INSTALL_SH}"\n{body}'],
                              env=env, cwd=self.home, capture_output=True, text=True, timeout=60)

    def test_under_sudo_no_zsh_startup_file_runs_or_changes(self):
        # sudo can keep HOME, so zsh would run the person's files as root and a
        # new ~/.zshenv would belong to root
        marker = self.home / "ran"
        zsh = self.bin / "zsh"
        zsh.write_text(f"#!/bin/sh\n: > '{marker}'\n")
        zsh.chmod(0o755)
        result = self.run_sh(
            'is_root() { return 0; }\n'
            'rc=0; hook_shell_ox || rc=$?; echo "rc=$rc"\n'
            f'add_zshenv_path "{self.install_dir}" || echo "skipped: $ZSHENV_SKIP_REASON"\n',
            SUDO_USER="dev")
        self.assertIn("rc=1", result.stdout, result.stdout + result.stderr)
        self.assertIn("sudo", result.stdout)
        self.assertFalse(marker.exists(), "zsh ran under sudo")
        self.assertFalse(self.zshenv.exists(), "~/.zshenv was written under sudo")

    def test_the_paste_command_is_printed_verbatim(self):
        # with xpg_echo, echo rewrites backslash escapes after the quoting is done
        zdot = f"{self.home}/z\\x27q"
        result = self.run_sh(f'shopt -s xpg_echo\nprint_path_warning "{self.install_dir}/ox"\n',
                             ZDOTDIR=zdot)
        self.assertIn(f"    printf '\\n%s\\n' ", result.stdout)
        self.assertIn(f">> '{zdot}/.zshenv'", result.stdout)

    def test_a_relative_zdotdir_never_sources_the_working_directory(self):
        # a relative ZDOTDIR names the current directory, which can be a checkout
        zsh = shutil.which("zsh")
        if zsh is None:
            self.skipTest("zsh is required")
        (self.bin / "zsh").symlink_to(zsh)
        checkout = self.home / "checkout"
        checkout.mkdir()
        marker = checkout / "sourced"
        (checkout / ".zshenv").write_text(f": > '{marker}'\n")
        script = f'source "{INSTALL_SH}"\nrc=0\nhook_shell_ox || rc=$?\necho "rc=$rc"\n'
        result = subprocess.run(
            [str(self.bin / "bash"), "-c", script], cwd=checkout, capture_output=True,
            text=True, timeout=60,
            env={"PATH": str(self.bin), "HOME": str(self.home), "ZDOTDIR": "."})
        self.assertIn("rc=1", result.stdout, result.stdout + result.stderr)
        self.assertFalse(marker.exists(), "the probe sourced the checkout's .zshenv")

    def fake_zsh(self, prints):
        zsh = self.bin / "zsh"
        zsh.write_text("#!/bin/sh\n" + (f"echo {prints}\n" if prints else "exit 0\n"))
        zsh.chmod(0o755)

    def fake_zsh_after_write(self, prints):
        """A zsh that finds ox only once ~/.zshenv carries the block, as a real one does."""
        zsh = self.bin / "zsh"
        zsh.write_text("#!/bin/sh\n"
                       f'if grep -q "^{self.BLOCK_START}$" "$HOME/.zshenv" 2>/dev/null; then echo {prints}; fi\n')
        zsh.chmod(0o755)

    def real_zsh(self):
        zsh = shutil.which("zsh")
        if zsh is None:
            self.skipTest("zsh is not installed")
        return zsh

    def nested_path_entries(self, zsh, depth):
        """PATH as seen `depth` zsh shells deep, each started by the one above,
        with the scrubbed environment a hook shell starts with."""
        script = "print -r -- $PATH"
        for _ in range(depth - 1):
            script = f"{shlex.quote(zsh)} -c {shlex.quote(script)}"
        result = subprocess.run(
            [zsh, "-c", script],
            env={"HOME": str(self.home), "USER": "ox-test", "PATH": "/usr/bin:/bin:/usr/sbin:/sbin"},
            capture_output=True, text=True, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout.strip().split(":")

    def test_a_write_that_a_hook_shell_cannot_see_is_reported(self):
        self.fake_zsh("")  # a non-interactive zsh finds no ox, e.g. a guard above the block
        result = self.warn()
        self.assertEqual(self.zshenv.read_text(), self.block())
        self.assertIn("still cannot find", result.stdout)

    def test_a_hook_shell_that_finds_a_different_ox_is_reported(self):
        # another ox comes first in the hook PATH: the write succeeded, the install did not
        other = Path(self.temp.name).resolve() / "other-bin" / "ox"
        other.parent.mkdir()
        other.write_text("#!/bin/sh\n")
        other.chmod(0o755)
        self.fake_zsh(str(other))
        self.install_dir.mkdir(parents=True)
        (self.install_dir / "ox").write_text("#!/bin/sh\n")
        result = self.warn()
        self.assertIn("not the ox just installed", result.stdout)
        self.assertIn(str(other), result.stdout)

    # An install is finished only when the hooks can find the ox it installed. A
    # guard above the block, or another ox first on the hook PATH, leaves hooks
    # running nothing, and a green "ready" with exit 0 hides that from scripts.
    def test_install_fails_when_a_hook_shell_cannot_find_ox(self):
        self.fake_zsh("")
        result = self.finish()
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertEqual(self.zshenv.read_text(), self.block(), "the block is still written")
        self.assertIn("still cannot find", result.stdout)
        self.assertNotIn("is installed and ready", result.stdout)

    def test_install_fails_when_a_hook_shell_finds_another_ox(self):
        other = Path(self.temp.name).resolve() / "other-bin" / "ox"
        other.parent.mkdir()
        other.write_text("#!/bin/sh\n")
        other.chmod(0o755)
        self.fake_zsh(str(other))
        result = self.finish()
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertIn("not the ox just installed", result.stdout)
        self.assertNotIn("is installed and ready", result.stdout)

    def test_install_succeeds_when_the_hook_shell_finds_the_installed_ox(self):
        self.install_dir.mkdir(parents=True)
        self.fake_zsh_after_write(f"{self.install_dir}/ox")
        result = self.finish()
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(self.zshenv.read_text(), self.block())
        self.assertIn("is installed and ready", result.stdout)

    def test_the_path_warning_alone_still_returns_zero_after_a_failed_probe(self):
        # print_path_warning is guidance; finish_install decides the exit code
        self.fake_zsh("")
        result = self.warn()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("still cannot find", result.stdout)

    def test_a_write_that_a_hook_shell_can_see_is_not_second_guessed(self):
        self.fake_zsh_after_write(f"{self.install_dir}/ox")
        self.install_dir.mkdir(parents=True)
        (self.install_dir / "ox").write_text("#!/bin/sh\n")
        result = self.warn()
        self.assertEqual(self.zshenv.read_text(), self.block())
        self.assertNotIn("still cannot find", result.stdout)

    # The installer asks a hook-like zsh before it edits ~/.zshenv. A file the
    # person already set up (or an ox that is already visible) needs no second
    # block, and a dotfile nobody had to touch stays byte for byte as it was.
    def test_nothing_is_written_when_a_hook_shell_already_finds_the_installed_ox(self):
        self.install_dir.mkdir(parents=True)
        self.fake_zsh(f"{self.install_dir}/ox")  # finds it before and after: no write needed
        (self.install_dir / "ox").write_text("#!/bin/sh\n")
        for label, run in (
            ("print_path_warning", lambda: self.warn()),
            ("finish_install, ox off the terminal PATH", lambda: self.finish()),
            ("finish_install, ox on the terminal PATH", lambda: self.finish(on_path=True,
                                                                          install_dir=self.install_dir)),
        ):
            result = run()
            self.assertEqual(result.returncode, 0, f"{label}: {result.stdout}{result.stderr}")
            self.assertFalse(self.zshenv.exists(), f"{label} wrote ~/.zshenv although hooks already find ox")
            self.assertNotIn("Added", result.stdout, label)

    def test_a_users_own_path_line_is_enough_with_a_real_zsh(self):
        zsh = self.real_zsh()
        (self.bin / "zsh").symlink_to(zsh)
        own = f'export PATH="$PATH:{self.install_dir}"\n'
        self.zshenv.write_text(own)
        result = self.finish()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.zshenv.read_text(), own, "the file was edited although a hook shell found ox")
        self.assertIn("is installed and ready", result.stdout)

    # A reinstall finds the block already in place. The terminal finding ox says
    # nothing about hooks: an early return above the block hides it from them.
    def test_a_reinstall_whose_block_hooks_cannot_reach_still_fails(self):
        zsh = self.real_zsh()
        (self.bin / "zsh").symlink_to(zsh)
        content = "[[ -o interactive ]] || return\n" + self.block()
        self.zshenv.write_text(content)
        result = self.finish(on_path=True, install_dir=self.install_dir)
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn("still cannot find", result.stdout)
        self.assertNotIn("is installed and ready", result.stdout)
        self.assertEqual(self.zshenv.read_text(), content, "the block was already there")

    def test_a_reinstall_whose_block_hooks_reach_stays_quiet(self):
        zsh = self.real_zsh()
        (self.bin / "zsh").symlink_to(zsh)
        self.zshenv.write_text(self.block())
        result = self.finish(on_path=True, install_dir=self.install_dir)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("is installed and ready", result.stdout)
        self.assertNotIn("still cannot find", result.stdout)

    # A ~/.zshenv may print text with no newline after it (a banner, a printf).
    # The probe must read its answer on its own line, never glued to that text:
    # "welcome/Users/me/.local/bin/ox" is not a file, so a working setup failed.
    def test_startup_text_without_a_newline_does_not_hide_the_installed_ox(self):
        zsh = self.real_zsh()
        (self.bin / "zsh").symlink_to(zsh)
        own = f'printf welcome\nexport PATH="$PATH:{self.install_dir}"\n'
        self.zshenv.write_text(own)
        result = self.finish()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.zshenv.read_text(), own, "the file was edited although a hook shell found ox")
        self.assertIn("is installed and ready", result.stdout)

    def test_startup_text_without_a_newline_is_not_read_as_another_ox(self):
        # a guard stops zsh before the block, so hooks find no ox at all
        zsh = self.real_zsh()
        (self.bin / "zsh").symlink_to(zsh)
        self.zshenv.write_text("printf welcome\n[[ -o interactive ]] || return\n")
        result = self.finish()
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn("still cannot find", result.stdout)
        self.assertNotIn("finds welcome", result.stdout)

    # A ~/.zshenv that waits (a stalled network call, a prompt) must not hang the
    # installer after the binary is already in place. The probe gives up and the
    # answer is "unknown", like a missing zsh: the install is not failed over it.
    def test_a_hook_shell_that_never_answers_does_not_hang_the_install(self):
        zsh = self.bin / "zsh"
        zsh.write_text("#!/bin/sh\nsleep 20\n")
        zsh.chmod(0o755)
        started = time.monotonic()
        result = self.finish(setup="HOOK_PROBE_TIMEOUT=1")
        elapsed = time.monotonic() - started
        self.assertLess(elapsed, 15, "the probes must give up after the timeout")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.zshenv.read_text(), self.block(), "the block is still written")
        self.assertIn("did not answer", result.stdout)
        self.assertNotIn("Terminated", result.stdout + result.stderr)

    # The probe's scratch files live where only the installer can write. A
    # sibling next to a file in a shared temp directory is a name another local
    # user can guess and pre-create as a symlink, so the timeout marker would
    # truncate whatever the link points to, with the installer's rights.
    def test_a_probe_timeout_cannot_be_turned_into_a_file_truncation(self):
        scratch = Path(self.temp.name).resolve() / "shared-tmp"
        scratch.mkdir()
        victim = Path(self.temp.name).resolve() / "victim.txt"
        victim.write_text("keep me\n")
        # a mktemp whose name an attacker already knows; -d is honored like the real one
        fake_mktemp = self.bin / "mktemp"
        fake_mktemp.unlink()
        fake_mktemp.write_text(
            "#!/bin/sh\n"
            'case "$1" in -d) mkdir "$TMPDIR/ox-hook-probe.FIXED"; echo "$TMPDIR/ox-hook-probe.FIXED";;\n'
            '*) : > "$TMPDIR/ox-hook-probe.FIXED"; echo "$TMPDIR/ox-hook-probe.FIXED";; esac\n')
        fake_mktemp.chmod(0o755)
        (scratch / "ox-hook-probe.FIXED.timeout").symlink_to(victim)
        (scratch / "ox-hook-probe.FIXED.timeout").exists()  # the link is in place
        zsh = self.bin / "zsh"
        zsh.write_text("#!/bin/sh\nsleep 20\n")
        zsh.chmod(0o755)
        # the planted name must not be reused on the second probe either
        result = self.finish(setup="HOOK_PROBE_TIMEOUT=1", TMPDIR=str(scratch))
        self.assertEqual(victim.read_text(), "keep me\n", "the timeout marker followed a planted link")
        self.assertIn("did not answer", result.stdout)

    def test_the_probe_leaves_nothing_behind_in_the_temp_directory(self):
        scratch = Path(self.temp.name).resolve() / "shared-tmp"
        scratch.mkdir()
        self.fake_zsh(f"{self.install_dir}/ox")
        self.finish(TMPDIR=str(scratch))
        zsh = self.bin / "zsh"
        zsh.write_text("#!/bin/sh\nsleep 20\n")
        zsh.chmod(0o755)
        self.finish(setup="HOOK_PROBE_TIMEOUT=1", TMPDIR=str(scratch))
        self.assertEqual(sorted(p.name for p in scratch.iterdir()), [])

    # The install is judged by whether a hook shell runs the installed ox, not by
    # how ~/.zshenv spells the line. A file that already works must not turn a
    # good install into exit 1 just because the installer's own PATH lacks ox
    # or because the file would otherwise be refused.
    def test_an_unguarded_block_for_this_directory_that_works_does_not_fail_the_install(self):
        zsh = self.real_zsh()
        (self.bin / "zsh").symlink_to(zsh)
        # the spelling an earlier build wrote: same directory, no guard
        old = f'{self.BLOCK_START}\nexport PATH="$PATH:{self.install_dir}"\n{self.BLOCK_END}\n'
        self.zshenv.write_text(old)
        result = self.finish()  # ox is absent from the installer's inherited PATH
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.zshenv.read_text(), old)
        self.assertNotIn("not in PATH", result.stdout + result.stderr)
        self.assertNotIn("doctor --fix-slug", result.stdout)

    def test_a_block_for_another_directory_still_fails_when_hooks_do_not_find_this_ox(self):
        zsh = self.real_zsh()
        (self.bin / "zsh").symlink_to(zsh)
        old = self.block(self.home / "old" / "bin")
        self.zshenv.write_text(old)
        result = self.finish()
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertEqual(self.zshenv.read_text(), old)
        self.assertIn("ox doctor --fix-slug ox-in-path", result.stdout)

    def test_a_file_the_installer_may_not_edit_is_fine_when_hooks_already_find_ox(self):
        self.install_dir.mkdir(parents=True)
        self.fake_zsh(f"{self.install_dir}/ox")
        (self.install_dir / "ox").write_text("#!/bin/sh\n")
        target = self.home / "dotfiles-zshenv"
        target.write_text("managed=1\n")
        self.zshenv.symlink_to(target)  # a dotfile manager owns it
        for extra in ({}, {"SAGEOX_NO_MODIFY_PATH": "1"}):
            result = self.finish(**extra)
            self.assertEqual(result.returncode, 0, f"{extra}: {result.stdout}{result.stderr}")
            self.assertNotIn("not in PATH", result.stdout + result.stderr)
        self.assertEqual(target.read_text(), "managed=1\n")

    # Every zsh reads ~/.zshenv and a nested zsh inherits the PATH its parent
    # extended, so a block that always appends lists the directory once per
    # nesting level. Only a real zsh can show it: a stub never re-reads the file.
    def test_nested_zsh_shells_see_the_directory_once_after_print_path_warning(self):
        zsh = self.real_zsh()
        self.warn()
        for depth in (1, 2, 3):
            entries = self.nested_path_entries(zsh, depth)
            self.assertEqual(entries.count(str(self.install_dir)), 1, f"depth {depth}: {entries}")

    def test_nested_zsh_shells_see_the_directory_once_after_finish_install(self):
        zsh = self.real_zsh()
        (self.bin / "zsh").symlink_to(zsh)  # the installer's own probe runs the real thing too
        result = self.finish()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.zshenv.read_text(), self.block())
        for depth in (1, 2, 3):
            entries = self.nested_path_entries(zsh, depth)
            self.assertEqual(entries.count(str(self.install_dir)), 1, f"depth {depth}: {entries}")
        # and a hook shell at the deepest level still runs the installed ox
        probe = subprocess.run(
            [zsh, "-c", "command -v ox"],
            env={"HOME": str(self.home), "USER": "ox-test", "PATH": "/usr/bin:/bin:/usr/sbin:/sbin"},
            capture_output=True, text=True, timeout=60)
        self.assertEqual(probe.stdout.strip(), str(self.install_dir / "ox"))

    def test_a_directory_with_shell_metacharacters_stays_literal_through_the_guard(self):
        zsh = self.real_zsh()
        directory = self.home / 'a $(touch pwned) `id` *?[x] "q" \\b'
        # the name travels in the environment: bash must not expand it here, only the installer sees it
        script = (f'source "{INSTALL_SH}"\n'
                  'print_path_warning "$OX_TEST_DIR/ox"\n')
        env = {"PATH": str(self.bin), "HOME": str(self.home), "SHELL": "/bin/zsh",
               "OX_TEST_DIR": str(directory)}
        result = subprocess.run([str(self.bin / "bash"), "-c", script], env=env,
                                cwd=self.home, capture_output=True, text=True, timeout=60)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        entries = self.nested_path_entries(zsh, 2)
        self.assertEqual(entries.count(str(directory)), 1, entries)
        self.assertFalse((self.home / "pwned").exists())

    def test_on_path_and_opted_out_stays_quiet_about_zshenv(self):
        result = self.finish(on_path=True, SAGEOX_NO_MODIFY_PATH="1")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse(self.zshenv.exists())
        self.assertNotIn("did not edit", result.stdout)


if __name__ == "__main__":
    unittest.main()
