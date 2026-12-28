"""Run the standalone shell installers with fake services and real release archives."""

import hashlib
import io
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest

SCRIPTS = Path(__file__).resolve().parents[1]
TARGETS = [("linux", "amd64"), ("linux", "arm64"), ("darwin", "arm64")]
PROGRAM = b'#!/bin/sh\n[ "$1" = version ] || exit 1\necho "new version"\n'
CUSTOM = b"# local settings\r\nGVX_RUNNER_NAME=custom  \r\n# no trailing newline"

# Only expose these commands to either installer. No network, account or service
# manager commands from PATH can reach the host.
STUB = r"""#!/bin/sh
set -eu
cmd=${0##*/}
for last do :; done
case "$cmd" in
  uname) if [ "$1" = -s ]; then echo "$OS"; else echo "$ARCH"; fi ;;
  id) echo 0 ;;
  xattr|useradd) exit 0 ;;
  sleep)
    echo wait >> "$LOG"
    if [ -f "$ROOT/starting" ]; then
      rm -f "$ROOT/starting"
      touch "$ROOT/running/mac"
    fi ;;
  curl)
    file=${last##*/}
    echo "fetch $file" >> "$LOG"
    case "$file" in
      latest) echo '{"tag_name":"v2"}'; exit 0 ;;
      RUNGVX_VERSION) echo v1; exit 0 ;;
    esac
    if [ "$FAULT" = download ]; then
      case "$file" in gvx-actions-runner-*.tar.gz) exit 22 ;; esac
    fi
    if [ "$FAULT" = template ]; then
      case "$file" in *.service|*.plist) exit 22 ;; esac
    fi
    while [ "$1" != -o ]; do shift; done
    cat "$ROOT/releases/$file" > "$2" ;;
  plutil) [ "$FAULT" != lint ] ;;
  install|mv|cp)
    case "$last" in
      "$BIN/rungvx"|"$BIN/gvx-actions-runner"|"$UNIT"|"$ENVFILE")
        echo "write $last" >> "$LOG"
        if [ "$FAULT" = rollback-file ] && [ -f "$ROOT/failed" ] && [ "$last" = "$BIN/rungvx" ]; then
          exit 18
        fi
        if { [ "$FAULT" = replace ] || [ "$FAULT" = rollback-file ]; } && [ "$last" = "$BIN/gvx-actions-runner" ] && [ ! -f "$ROOT/failed" ]; then
          touch "$ROOT/failed"
          exit 17
        fi ;;
    esac
    exec "$ROOT/real/$cmd" "$@" ;;
  systemctl|launchctl)
    case "$1" in
      list-units) for f in "$ROOT"/running/*; do [ ! -f "$f" ] || echo "${f##*/} loaded active running"; done ;;
      print)
        [ "$last" = gui/0 ] && exit 0
        [ -f "$ROOT/loaded" ] || exit 113
        if [ -f "$ROOT/running/mac" ]; then
          echo "state = running"
        elif [ -f "$ROOT/starting" ] || [ "$FAULT" = timeout ]; then
          echo "state = spawn scheduled"
        else
          echo "state = not running"
          echo "last exit code = 1"
        fi ;;
      is-active) test -f "$ROOT/running/$last" ;;
      daemon-reload) echo reload >> "$LOG" ;;
      start|stop|bootstrap|bootout)
        action=$1
        shift
        if [ "$cmd" = launchctl ]; then set -- mac; fi
        for service do
          echo "$action $service" >> "$LOG"
          case "$action" in
            stop|bootout) rm -f "$ROOT/running/$service" "$ROOT/loaded" "$ROOT/starting" ;;
            start|bootstrap)
              if [ "$action" = bootstrap ]; then
                touch "$ROOT/loaded"
                if [ "$FAULT" = fresh ]; then exit 0; fi
                if [ "$FAULT" = delayed ] || { [ "$FAULT" = inactive ] && [ -f "$ROOT/failed" ]; }; then
                  touch "$ROOT/starting"
                  exit 0
                fi
              fi
              if [ "$FAULT" = rollback-start ]; then exit 0; fi
              if { [ "$FAULT" = inactive ] || [ "$FAULT" = timeout ]; } && [ ! -f "$ROOT/failed" ]; then
                touch "$ROOT/failed"
                exit 0
              fi
              touch "$ROOT/running/$service"
              if [ "$FAULT" = late-stop ] && [ "$service" = gvx-actions-runner@two.service ] && [ ! -f "$ROOT/failed" ]; then
                rm -f "$ROOT/running/gvx-actions-runner@one.service"
                touch "$ROOT/failed"
              fi
              if [ "$FAULT" = restart ] && [ ! -f "$ROOT/failed" ]; then
                touch "$ROOT/failed"
                exit 19
              fi ;;
          esac
        done ;;
      *) echo "Unexpected $cmd $*" >&2; exit 2 ;;
    esac ;;
esac
"""


def archive(path, member, fault):
    with tarfile.open(path, "w:gz") as tar:
        extras = {"path": ["../bad"], "duplicate": [member]}
        for name in [member, "README.md", *extras.get(fault, [])]:
            entry = tarfile.TarInfo(name)
            entry.mode = 0o755
            entry.size = len(PROGRAM)
            tar.addfile(entry, io.BytesIO(PROGRAM))
    digest = "0" * 64 if fault == "checksum" else hashlib.sha256(path.read_bytes()).hexdigest()
    return f"{digest}  {path.name}\n"


class Installer(unittest.TestCase):
    def run_case(self, system, arch, fault, running=True, loaded=False):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            mac = system == "darwin"
            script = SCRIPTS / ("install-macos.sh" if mac else "install.sh")
            binary = root / "bin"
            config = root / (".config" if mac else "etc") / "gvx-actions-runner"
            env = config / ("demo.env" if mac else "example.env")
            service = "dev.gosuda.gvx-actions-runner.plist" if mac else "gvx-actions-runner@.service"
            unit = (
                root / "Library/LaunchAgents/dev.gosuda.gvx-actions-runner.demo.plist"
                if mac
                else root / "etc/systemd/system" / service
            )
            files = [binary / "rungvx", binary / "gvx-actions-runner", unit, env]
            releases = root / "releases"
            for directory in ["running", "tmp", "real", "mock", "releases"]:
                (root / directory).mkdir()
            for cmd in "install mv cp".split():
                (root / "real" / cmd).symlink_to(shutil.which(cmd))
            for cmd in "awk cat chmod dirname grep gzip head ln mkdir mktemp rm sed shasum sha256sum tar touch".split():
                (root / "mock" / cmd).symlink_to(shutil.which(cmd))
            for cmd in "uname id useradd xattr curl plutil install mv cp systemctl launchctl sleep".split():
                path = root / "mock" / cmd
                path.write_text(STUB)
                path.chmod(0o755)
            source = (
                script.read_text().replace("/usr/local/bin", str(binary)).replace("/etc/", f"{root}/etc/")
            )
            (root / "install.sh").write_text(source)
            (releases / service).write_bytes(
                (SCRIPTS.parent / "deploy" / ("launchd" if mac else "systemd") / service).read_bytes()
            )
            (releases / "example.env").write_text("GVX_RUNNER_NAME=example\n")
            name = f"rungvx-v1-{system}-{arch}"
            sums = archive(releases / f"{name}.tar.gz", f"{name}/rungvx", "")
            sums += archive(
                releases / f"gvx-actions-runner-v2-{system}-{arch}.tar.gz", "./gvx-actions-runner", fault
            )
            (releases / "SHA256SUMS").write_text(sums)
            log = root / "events"
            services = (
                ["mac"] if mac else ["gvx-actions-runner@one.service", "gvx-actions-runner@two.service"]
            )

            def invoke(*extra):
                log.write_text("")
                args = ["/bin/sh", "install.sh", *extra]
                if fault != "fresh":
                    args += ["--version", "v2", "--rungvx-version", "v1"]
                if mac:
                    args += ["--name", "demo"]
                result = subprocess.run(
                    args,
                    cwd=root,
                    capture_output=True,
                    text=True,
                    timeout=20,
                    env=dict(
                        HOME=folder,
                        ROOT=folder,
                        PATH=str(root / "mock"),
                        TMPDIR=str(root / "tmp"),
                        GVX_PREFIX=str(binary),
                        BIN=str(binary),
                        UNIT=str(unit),
                        ENVFILE=str(env),
                        OS="Darwin" if mac else "Linux",
                        ARCH=arch,
                        LOG=str(log),
                        FAULT=fault,
                    ),
                )
                self.assertEqual(list((root / "tmp").iterdir()), [])
                if fault != "rollback-file":
                    self.assertEqual(list(root.rglob(".gvx-install.*")), [])
                return result, log.read_text()

            unit.parent.mkdir(parents=True)
            if fault == "fresh":
                result, events = invoke()
                self.assertEqual(result.returncode, 0, result.stderr + events)
                self.assertIn("fetch latest", events)
                self.assertIn("fetch RUNGVX_VERSION", events)
                self.assertEqual(env.stat().st_mode & 0o777, 0o600)
                self.assertIn(b"GVX_RUNNER_NAME=", env.read_bytes())
                self.assertTrue(unit.is_file())
                self.assertEqual(files[0].read_bytes(), PROGRAM)
                self.assertEqual(files[1].read_bytes(), PROGRAM)
                env.write_bytes(CUSTOM)
                local = root / "local build"
                local.write_bytes(PROGRAM + b"# local\n")
                result, events = invoke("--binary", str(local))
                self.assertEqual(result.returncode, 0, result.stderr + events)
                self.assertEqual(files[1].read_bytes(), local.read_bytes())
                self.assertEqual(env.read_bytes(), CUSTOM)
                self.assertEqual(list((root / "running").iterdir()), [])
                self.assertEqual((root / "loaded").exists(), mac)
                return

            binary.mkdir()
            config.mkdir(parents=True)
            for file in files:
                file.write_bytes(CUSTOM if file == env else b"old " + file.name.encode())
            if mac and (running or loaded):
                (root / "loaded").touch()
            if running:
                for name in services:
                    (root / "running" / name).touch()
            old = [file.read_bytes() for file in files]
            result, events = invoke()
            message = result.stderr + events
            if fault == "rollback-file":
                self.assertEqual(result.returncode, 17, message)
                backups = list(binary.glob(".gvx-install.*/rungvx.old"))
                self.assertEqual(len(backups), 1)
                self.assertEqual(backups[0].read_bytes(), old[0])
                self.assertIn(str(backups[0]), result.stderr)
                self.assertNotRegex(events, r"start |bootstrap ", message)
                self.assertEqual(list((root / "running").iterdir()), [], message)
                self.assertFalse((root / "loaded").exists(), message)
                self.assertIn("manual recovery", result.stderr)
                return
            if fault == "rollback-start":
                self.assertNotEqual(result.returncode, 0, message)
                self.assertEqual([file.read_bytes() for file in files], old)
                self.assertEqual(events.count("bootstrap mac" if mac else "start gvx-actions-runner@one"), 2)
                self.assertIn("Files restored", result.stderr)
                self.assertNotIn("backups", result.stderr)
                return
            self.assertCountEqual(
                [p.name for p in (root / "running").iterdir()], services if running else [], message
            )
            if mac:
                self.assertEqual((root / "loaded").exists(), running or loaded, message)
            if fault in ("update", "delayed"):
                if fault == "delayed":
                    self.assertIn("wait", events)
                self.assertEqual(result.returncode, 0, message)
                self.assertEqual([file.read_bytes() for file in files[:2]], [PROGRAM, PROGRAM])
                self.assertNotEqual(unit.read_bytes(), old[2])
                self.assertEqual(env.read_bytes(), CUSTOM)
                if running:
                    stop = "bootout " if mac else "stop "
                    self.assertLess(events.rindex("fetch "), events.index(stop))
                    self.assertLess(events.index(stop), events.index("write "))
                    self.assertLess(events.rindex("write "), events.index("bootstrap " if mac else "start "))
                else:
                    self.assertNotRegex(events, r"stop |bootout |bootstrap |start ")
                return
            self.assertNotEqual(result.returncode, 0, message)
            if fault in ("replace", "restart", "inactive", "timeout", "late-stop"):
                self.assertTrue((root / "failed").exists(), message)
                self.assertIn(f"write {files[0]}", events)
                if running:
                    self.assertIn("bootout " if mac else "stop ", events)
            else:
                if fault in ("download", "template"):
                    self.assertEqual(result.returncode, 22, message)
                if fault == "checksum":
                    self.assertIn("Checksum mismatch", message)
                if fault in ("path", "duplicate"):
                    self.assertIn("Invalid archive paths", message)
                self.assertNotRegex(events, r"write |stop |bootout |bootstrap |start |reload")
            self.assertEqual([file.read_bytes() for file in files], old, message)

    def test_installers(self):
        for target in TARGETS:
            faults = [
                "download",
                "checksum",
                "path",
                "duplicate",
                "template",
                "replace",
                "restart",
                "rollback-file",
                "rollback-start",
                "inactive",
                "fresh",
                "update",
            ]
            if target[0] == "darwin":
                faults.extend(["lint", "delayed", "timeout"])
            else:
                faults.append("late-stop")
            for fault in faults:
                with self.subTest(target=target, fault=fault):
                    self.run_case(*target, fault)
            for fault in ["replace", "update"]:
                with self.subTest(target=target, fault=fault, running=False):
                    self.run_case(*target, fault, running=False)
                if target[0] == "darwin":
                    with self.subTest(target=target, fault=fault, running=False, loaded=True):
                        self.run_case(*target, fault, running=False, loaded=True)


if __name__ == "__main__":
    unittest.main()
