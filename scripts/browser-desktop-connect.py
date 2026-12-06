"""Drive the installed CLI in a terminal and capture its OS browser-open request."""
import json
import os
from pathlib import Path
import pty
import subprocess
import sys
import time

binary, host, work, debugger, username, password = sys.argv[1:]
work = Path(work)
launcher = work / "desktop-browser"
launcher.mkdir()
url_file = launcher / "url"
for name in ("open", "xdg-open"):
    executable = launcher / name
    executable.write_text('#!/bin/sh\nprintf "%s" "$1" > "$BROWSER_TEST_URL"\n')
    executable.chmod(0o700)
env = dict(os.environ, PATH=str(launcher) + os.pathsep + os.environ["PATH"],
           BROWSER_TEST_URL=str(url_file), DISPLAY=":0")
for key in ("SSH_CLIENT", "SSH_CONNECTION", "SSH_TTY"):
    env.pop(key, None)
for decision in ("deny", "allow"):
    creds = launcher / (decision + ".json")
    url_file.unlink(missing_ok=True)
    master, slave = pty.openpty()
    try:
        command = ["login", "--browser", "--host", host] if decision == "allow" else ["connect", host, "--timeout", "45s"]
        proc = subprocess.Popen([binary, *command, "--config", str(creds)],
                                stdin=slave, stderr=slave, stdout=subprocess.DEVNULL, env=env)
        try:
            deadline = time.monotonic() + 15
            while not url_file.exists() and proc.poll() is None and time.monotonic() < deadline:
                time.sleep(.05)
            url = url_file.read_text().strip()
            assert url.startswith(host + "/tokens?desktop_connect="), "CLI did not launch desktop consent"
            subprocess.run(["node", "--experimental-websocket", Path(__file__).with_name("browser-onboarding-cdp.mjs"),
                            "desktop", debugger, url, username, password, decision, work / ("desktop-" + decision + ".png")],
                           timeout=40, check=True)
            status = proc.wait(timeout=10)
        finally:
            if proc.poll() is None:
                proc.terminate()
                proc.wait(timeout=5)
    finally:
        os.close(slave)
        os.close(master)
    if decision == "deny":
        assert status != 0 and not creds.exists(), "A denied CLI connection saved credentials"
    else:
        assert status == 0
        result = subprocess.check_output([binary, "whoami", "--config", str(creds), "--output", "json"])
        identity = json.loads(result)
        assert identity["username"] == username, "Desktop approval returned the wrong identity"
