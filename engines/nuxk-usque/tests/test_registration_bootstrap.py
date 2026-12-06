"""Run the real registration shell with isolated network/system commands.

No privileged commands, registration API calls, or installed services are used.
Run on Linux: python3 -m unittest discover -s tests -v
"""
import json
import os
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import unittest


MOCK = r'''#!/usr/bin/python3
import json, os, pathlib, signal, sys, time
name = pathlib.Path(sys.argv[0]).name
root = pathlib.Path(os.environ["FIXTURE"])
args = sys.argv[1:]
if name == "cat":
    if args == ["/proc/net/netfilter/nfnetlink_queue"]:
        if not os.environ.get("NO_QUEUE"):
            print("417 1234 0 2 65531 0 0 1 1")
        sys.exit(0)
    if len(args) == 1 and "usque-register-traps." in args[0]:
        (root / "trap-snapshot-mode").write_text(oct(pathlib.Path(args[0]).stat().st_mode & 0o777))
    os.execv("/bin/cat", ["cat"] + args)
if name == "nslookup":
    print("Server: 127.0.0.1\nAddress 1: 127.0.0.1\nName: api.cloudflareclient.com\nAddress 1: 8.6.112.0\nAddress 2: 8.47.69.0")
    sys.exit(0)
if name == "ip":
    if "get" in args:
        print(args[-1] + " via 192.0.2.1 dev wan42 src 192.0.2.99")
    elif "default" in args:
        print("default via 192.0.2.1 dev wan42 metric 100")
    else:
        print("2: wan42 inet 192.0.2.99/24")
    sys.exit(0)
state_path = root / "firewall.json"
state = json.loads(state_path.read_text())
if name == "usque":
    (root / "registration.json").write_text(json.dumps({"args": args, "firewall": state,
        "trap_snapshots": [p.name for p in pathlib.Path(os.environ["TMPDIR"]).glob("usque-register-traps.*")]}))
    print("SECRET-SESSION-TOKEN")
    print("SECRET-SESSION-TOKEN", file=sys.stderr)
    (root / "ready").write_text(str(os.getpid()))
    if os.environ.get("SLEEP_REGISTER"):
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        time.sleep(30)
    rc = int(os.environ.get("REGISTER_RC", "0"))
    if rc == 0:
        path = args[args.index("--config") + 1]
        with open(path, "w") as stream:
            stream.write("SECRET-SESSION-TOKEN")
    sys.exit(rc)
if name != "iptables":
    raise RuntimeError(name)
with open(root / "iptables-argv.jsonl", "a") as stream:
    stream.write(json.dumps(args) + "\n")
while args and args[0] in ("-w", "-t"):
    flag = args.pop(0)
    if flag == "-w" and args and args[0].isdigit():
        print("Bad argument '" + args[0] + "'", file=sys.stderr)
        sys.exit(2)
    if flag == "-t" or (args and args[0].isdigit()):
        args.pop(0)
op, chain = args[:2]
rule = args[2:]
if op == "-S":
    if chain not in state:
        sys.exit(1)
    if chain == "nfqws_post":
        print("-A nfqws_post -o wan42 -p tcp -m multiport --dports 80,443 -j NFQUEUE --queue-num 417 --queue-bypass")
    for existing in state[chain]:
        print("-A " + chain + " " + " ".join(existing))
    sys.exit(0)
if op == "-C":
    sys.exit(0 if rule in state.get(chain, []) else 1)
with open(root / "mutations.jsonl", "a") as stream:
    stream.write(json.dumps(args) + "\n")
if os.environ.get("FAIL_SETUP") and op == "-I" and chain == "nfqws_post" and not (root / "setup_failed").exists():
    (root / "setup_failed").touch()
    sys.exit(2)
if os.environ.get("FAIL_DELETE") and op == "-D":
    marker = root / "delete_failed"
    if os.environ["FAIL_DELETE"] == "always" or not marker.exists():
        marker.touch()
        sys.exit(2)
if op == "-N":
    if chain in state: sys.exit(1)
    state[chain] = []
elif op == "-F":
    state[chain] = []
elif op == "-X":
    if any(chain in item for rules in state.values() for item in rules): sys.exit(1)
    del state[chain]
elif op in ("-A", "-I"):
    if op == "-I":
        if rule and rule[0].isdigit(): rule = rule[1:]
        state[chain].insert(0, rule)
    else:
        state[chain].append(rule)
elif op == "-D":
    state[chain].remove(rule)
else:
    raise RuntimeError(args)
state_path.write_text(json.dumps(state))
'''


class RegistrationBootstrap(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="usque-bootstrap-")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.bin = self.root / "bin"
        self.bin.mkdir()
        for name in ("iptables", "ip", "nslookup", "usque", "cat"):
            path = self.bin / name
            path.write_text(MOCK)
            path.chmod(0o755)
        self.initial = {"nfqws_post": [], "nfqws_pre": []}
        (self.root / "firewall.json").write_text(json.dumps(self.initial))
        self.session = self.root / "new-session.conf"
        self.trap_dir = self.root / "trap-snapshots"
        self.trap_dir.mkdir()
        self.env = dict(os.environ, FIXTURE=str(self.root),
                        PATH=str(self.bin) + ":" + os.environ["PATH"],
                        TMPDIR=str(self.trap_dir),
                        USQUE_BIN=str(self.bin / "usque"), SESSION_FILE=str(self.session))
        self.script = Path(__file__).resolve().parents[1] / "scripts" / "usque"
        self.shell = os.environ.get("TEST_SH", "sh").split()

    def run_registration(self, **env):
        result = subprocess.run(self.shell + ["-c", '. "$1"; fn_create_session_if_required',
                                 "fixture", str(self.script)], env=dict(self.env, **env),
                                text=True, capture_output=True, timeout=15)
        self.assertNotIn("SECRET-SESSION-TOKEN", result.stdout + result.stderr)
        self.assertEqual(self.firewall(), self.initial, "temporary firewall state leaked")
        self.assertEqual(list(self.trap_dir.iterdir()), [], "trap snapshot leaked")
        return result

    def firewall(self):
        return json.loads((self.root / "firewall.json").read_text())

    def registration(self):
        return json.loads((self.root / "registration.json").read_text())

    def test_existing_session_does_not_touch_firewall_or_register(self):
        self.session.write_text("SECRET-SESSION-TOKEN")
        result = self.run_registration()
        self.assertEqual(result.returncode, 0)
        self.assertFalse((self.root / "mutations.jsonl").exists())
        self.assertFalse((self.root / "registration.json").exists())

    def test_registration_scopes_both_directions_and_uses_live_wan_queue(self):
        result = self.run_registration()
        self.assertEqual(result.returncode, 0, result.stderr)
        snapshot = self.registration()["firewall"]
        self.assertEqual(len(snapshot["nfqws_post"]), 2)
        self.assertEqual(len(snapshot["nfqws_pre"]), 2)
        for chain, direction, flag in (("nfqws_post", "ORIGINAL", "--dport"),
                                       ("nfqws_pre", "REPLY", "--sport")):
            for rule in snapshot[chain]:
                self.assertIn("wan42", rule)
                self.assertIn("192.0.2.99/32", rule)
                self.assertIn(direction, rule)
                self.assertIn("-g", rule)
                self.assertEqual(rule[rule.index(flag) + 1], "443")
                self.assertTrue(any(ip + "/32" in rule for ip in ("8.6.112.0", "8.47.69.0")))
                if direction == "REPLY":
                    self.assertIn("--ctorigsrc", rule)
                    self.assertEqual(rule[rule.index("--ctorigsrc") + 1], "192.0.2.99/32")
        temporary = [rules for chain, rules in snapshot.items() if chain not in self.initial]
        self.assertEqual(len(temporary), 2)
        for rules in temporary:
            queue = [rule for rule in rules if "NFQUEUE" in rule]
            self.assertEqual(len(queue), 1)
            self.assertIn("417", queue[0])
            self.assertIn("0x40000000/0x40000000", rules[0])
            self.assertEqual(rules[-1], ["-j", "RETURN"])
        self.assertEqual(self.session.stat().st_mode & 0o777, 0o600)
        self.assertEqual(self.registration()["trap_snapshots"], [])
        self.assertEqual((self.root / "trap-snapshot-mode").read_text(), "0o600")
        for line in (self.root / "iptables-argv.jsonl").read_text().splitlines():
            argv = json.loads(line)
            if "-w" in argv:
                self.assertFalse(argv[argv.index("-w") + 1].isdigit(), "Hopper rejects numeric -w")

    def test_missing_live_queue_keeps_direct_registration(self):
        result = self.run_registration(NO_QUEUE="1")
        self.assertEqual(result.returncode, 0)
        self.assertEqual(self.registration()["firewall"], self.initial)
        self.assertFalse((self.root / "mutations.jsonl").exists())

    def test_partial_setup_failure_cleans_before_direct_fallback(self):
        result = self.run_registration(FAIL_SETUP="1")
        self.assertEqual(result.returncode, 0)
        self.assertTrue((self.root / "setup_failed").exists())
        self.assertEqual(self.registration()["firewall"], self.initial)

    def test_registration_failure_cleans_and_does_not_expose_session(self):
        result = self.run_registration(REGISTER_RC="7")
        self.assertEqual(result.returncode, 1)
        self.assertEqual(len(self.registration()["firewall"]["nfqws_post"]), 2)

    def test_transient_cleanup_error_is_retried(self):
        result = self.run_registration(FAIL_DELETE="once")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.root / "delete_failed").exists())

    def test_permanent_cleanup_error_fails_without_flushing_referenced_chains(self):
        result = subprocess.run(self.shell + ["-c", '. "$1"; fn_create_session_if_required',
                                "fixture", str(self.script)], env=dict(self.env, FAIL_DELETE="always"),
                                text=True, capture_output=True, timeout=15)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("cleanup failed", result.stderr)
        self.assertNotIn("SECRET-SESSION-TOKEN", result.stdout + result.stderr)
        state = self.firewall()
        self.assertEqual(len(state["nfqws_post"]), 2)
        for rule in state["nfqws_post"]:
            target = rule[rule.index("-g") + 1]
            self.assertTrue(state[target], "referenced chain was flushed")

    def test_caller_exit_trap_and_umask_survive_registration(self):
        result = subprocess.run(self.shell + ["-c", '''
            trap 'printf CALLER-EXIT-TRAP' 0
            umask 022
            . "$1"
            fn_create_session_if_required || exit 1
            [ "$(umask)" = 0022 ] || [ "$(umask)" = 022 ] || exit 2
            ''', "fixture", str(self.script)], env=self.env,
                                text=True, capture_output=True, timeout=15)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("CALLER-EXIT-TRAP", result.stdout)
        self.assertNotIn("SECRET-SESSION-TOKEN", result.stdout + result.stderr)
        self.assertEqual(self.firewall(), self.initial)
        self.assertEqual(list(self.trap_dir.iterdir()), [])

    def test_term_stops_child_and_cleans_firewall(self):
        proc = subprocess.Popen(self.shell + ["-c", "trap 'printf CALLER-EXIT-TRAP' 0; . \"$1\"; fn_create_session_if_required",
                                 "fixture", str(self.script)],
                                env=dict(self.env, SLEEP_REGISTER="1"),
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.addCleanup(lambda: proc.poll() is None and proc.kill())
        # Pi4 is shared with the owner's compiler/tests; wait for the fixture
        # child to become ready rather than timing the shell's mock setup.
        for _ in range(500):
            if (self.root / "ready").exists(): break
            time.sleep(0.03)
        self.assertTrue((self.root / "ready").exists())
        child = int((self.root / "ready").read_text())
        proc.send_signal(signal.SIGTERM)
        try:
            stdout, stderr = proc.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            os.kill(child, signal.SIGKILL)
            proc.kill()
            proc.communicate(timeout=5)
            self.fail("SIGTERM did not stop the registration child promptly")
        self.assertNotIn("SECRET-SESSION-TOKEN", stdout + stderr)
        self.assertIn("CALLER-EXIT-TRAP", stdout)
        self.assertNotEqual(proc.returncode, 0)
        self.assertEqual(self.firewall(), self.initial)
        self.assertEqual(list(self.trap_dir.iterdir()), [])
        with self.assertRaises(ProcessLookupError):
            os.kill(child, 0)


if __name__ == "__main__":
    unittest.main()
