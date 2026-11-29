#!/usr/bin/env python3
"""Tests of the agent process and of the identity of the addressee
(runner/proctree.py, runner/identity.py) on synthetic chains of processes
from the fake process source: the rule "addressee and check", items 1-2 of
the spec. Variables of another agent never make it the addressee.

Run on its own: python3 internal/handler/assets/runner_tests/identity_test.py
Standard library of Python 3.6 only.
"""

import base64
import ctypes
import ctypes.util
import io
import json
import os
import struct
import sys
import types
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import fake_proc  # noqa: E402
import harness  # noqa: E402

# Synthetic agent records: two by executable name, one by an argument.
REGISTRY = {
    "schemaVersion": 1,
    "general": {"about": "general", "source": "test", "warnings": ["general record used"]},
    "agents": [
        {"id": "alpha", "process": {"executables": ["alpha"]}, "methods": []},
        {"id": "beta", "process": {"executables": ["beta"]}, "methods": []},
        {"id": "gamma", "process": {"argv": ["/opt/gamma/cli.js"]}, "methods": []},
    ],
    "channels": [],
    "shells": {"source": "test", "names": ["sh", "bash", "zsh"]},
    "zavodEngines": {},
}
RUNNER = harness.load_runner(registry=base64.b64encode(json.dumps(REGISTRY).encode("utf-8")).decode("ascii"))
REG = RUNNER.load_registry()

# The runner process, as the bootstrap starts it: the loader source with -c.
RUNNER_PROC = ("python3", ["python3", "-c", "globals().setdefault('_SKEIN_LOADER_MODE', 'client')\n..."])
DAEMON_SIGN = {"executables": ["host-daemon"]}

ENV = {
    "HOST_ADDRESS": "host-1",
    "HERMES_SESSION_ID": "hermes-1",
    "CODEX_THREAD_ID": "thread-1",
    "CODEX_HOME": "/home/u/.codex",
    "OPENCODE_SESSION_ID": "oc-1",
    "PASEO_AGENT_ID": "paseo-1",
    "ZAVOD_ME": "zavod-1",
    "ZAVOD_AGENT_ROOT_START": "start-1",
}
SPECS = [
    RUNNER.AddressSpec("host-x", "HOST_ADDRESS", host=True),
    RUNNER.AddressSpec("hermes", "HERMES_SESSION_ID"),
    RUNNER.AddressSpec("codex", "CODEX_THREAD_ID", qualifiers=["CODEX_HOME"], per_process=True),
    RUNNER.AddressSpec("opencode", "OPENCODE_SESSION_ID", per_process=True),
]


def chain_of(*procs):
    source, pids = fake_proc.linear(RUNNER_PROC, *procs)
    return RUNNER.ancestry(source, pids[0]), pids


def record(client):
    return RUNNER.resolve_record(REG, client)


def place(chain, pids, client):
    return RUNNER.place(chain, REG, record(client), self_pid=pids[0])


def ident(placement, pids, env, specs):
    return RUNNER.identity(placement, REG, env, specs, self_pid=pids[0])


def channels(identity):
    return sorted(a.channel for a in identity.addresses)


class AgentProcessTest(unittest.TestCase):
    """Matrix row #32, item 1."""

    def test_named_record_is_the_nearest_ancestor_with_its_sign(self):
        chain, pids = chain_of("bash", "alpha", "bash", "alpha", "sshd")
        self.assertEqual(place(chain, pids, "alpha").agent.pid, pids[2])
        chain, pids = chain_of("sh", ("node", ["node", "/opt/gamma/cli.js", "--tui"]), "bash")
        self.assertEqual(place(chain, pids, "gamma").agent.pid, pids[2])
        # No ancestor bears the sign: not determined.
        chain, pids = chain_of("bash", "beta")
        self.assertIsNone(place(chain, pids, "alpha").agent)

    def test_general_record_is_the_first_neither_loader_nor_shell(self):
        loader = ("python3", ["python3", "-c", "x = 1\n_SKEIN_LOADER_MODE\n"])
        chain, pids = chain_of(loader, "sh", ("-zsh", ["-zsh"]), "editor-x", "alpha")
        self.assertEqual(place(chain, pids, "unknown-client").agent.pid, pids[4])
        chain, pids = chain_of("sh", "bash")
        self.assertIsNone(place(chain, pids, "unknown-client").agent)

    def test_undetermined_agent_owns_no_host_variable(self):
        chain, pids = chain_of("bash", "beta")
        identity = ident(place(chain, pids, "alpha"), pids, ENV, SPECS)
        self.assertIsNone(identity.process)
        self.assertIn("host-x", identity.inherited)
        self.assertNotIn("host-x", channels(identity))


class NestedAgentTest(unittest.TestCase):
    """Matrix row #32, item 2."""

    def assert_nested(self, chain, pids, client, outer_pid):
        placement = place(chain, pids, client)
        self.assertTrue(placement.nested)
        self.assertEqual(placement.outer.pid, outer_pid)
        identity = ident(placement, pids, ENV, SPECS)
        # Host variables and the inherited Hermes id are the outer agent's;
        # the ids the harness sets on every process are the nested agent's.
        self.assertEqual(channels(identity), ["codex", "opencode"])
        self.assertEqual(sorted(identity.inherited), ["hermes", "host-x"])
        self.assertEqual(identity.process, (pids[2], "s%d" % pids[2]))

    def test_same_record_behind_a_shell(self):
        chain, pids = chain_of("bash", "alpha", "bash", "alpha", "sshd")
        self.assert_nested(chain, pids, "alpha", pids[4])

    def test_other_record_without_a_shell(self):
        # A harness that starts another harness directly.
        chain, pids = chain_of("bash", "alpha", "beta", "sshd")
        self.assert_nested(chain, pids, "alpha", pids[3])

    def test_same_record_in_a_row_is_one_agent(self):
        chain, pids = chain_of("bash", "alpha", "alpha", "alpha", "bash", "sshd")
        placement = place(chain, pids, "alpha")
        self.assertFalse(placement.nested)
        self.assertEqual(placement.agent.pid, pids[2])
        identity = ident(placement, pids, ENV, SPECS)
        self.assertEqual(channels(identity), ["codex", "hermes", "host-x", "opencode"])
        self.assertEqual(identity.inherited, [])

    def test_qualifiers_travel_with_the_address(self):
        chain, pids = chain_of("bash", "alpha", "sshd")
        identity = ident(place(chain, pids, "alpha"), pids, ENV, SPECS)
        codex = [a for a in identity.addresses if a.channel == "codex"][0]
        self.assertEqual(codex.value, "thread-1")
        self.assertEqual(codex.qualifiers, (("CODEX_HOME", "/home/u/.codex"),))


class HostTerminalTest(unittest.TestCase):
    """Matrix row #32: the terminal of a host that launches agents (the ACP
    terminal of Paseo)."""

    SPEC = RUNNER.AddressSpec("paseo", "PASEO_AGENT_ID", host=True, host_sign=DAEMON_SIGN)

    def test_no_agent_process_before_the_daemon(self):
        for client in ("alpha", "unknown-client"):
            with self.subTest(client=client):
                chain, pids = chain_of("bash", "host-daemon", "sshd")
                identity = ident(place(chain, pids, client), pids, ENV, [self.SPEC] + SPECS)
                self.assertEqual(identity.terminal, "paseo")
                self.assertIsNone(identity.process)
                self.assertEqual([(a.channel, a.value) for a in identity.addresses], [("paseo", "paseo-1")])

    def test_agent_process_before_the_daemon_is_nested_in_its_terminal(self):
        chain, pids = chain_of("bash", ("node", ["node", "/opt/gamma/cli.js"]), "bash", "host-daemon")
        placement = place(chain, pids, "gamma")
        self.assertEqual(RUNNER.host_form(placement, REG, DAEMON_SIGN, pids[0]), RUNNER.HOST_FORM_FOREIGN)
        identity = ident(placement, pids, ENV, [self.SPEC])
        self.assertIsNone(identity.terminal)
        self.assertEqual(identity.addresses, [])
        self.assertEqual(identity.inherited, ["paseo"])

    def test_agent_launched_by_the_daemon_owns_its_session(self):
        chain, pids = chain_of("bash", "alpha", "host-daemon")
        placement = place(chain, pids, "alpha")
        self.assertEqual(RUNNER.host_form(placement, REG, DAEMON_SIGN, pids[0]), RUNNER.HOST_FORM_AGENT)
        identity = ident(placement, pids, ENV, [self.SPEC])
        self.assertEqual(channels(identity), ["paseo"])


class HostRootTest(unittest.TestCase):
    """Matrix row #32: a host naming the root of its agent (Zavod)."""

    QUALIFIERS = ["ZAVOD_AGENT_ROOT_PID", "ZAVOD_AGENT_ROOT_START"]

    def spec(self):
        return RUNNER.AddressSpec("zavod", "ZAVOD_ME", qualifiers=self.QUALIFIERS, host=True,
                                  root_pid_env="ZAVOD_AGENT_ROOT_PID")

    def env(self, root_pid):
        env = dict(ENV)
        env["ZAVOD_AGENT_ROOT_PID"] = str(root_pid)
        return env

    def test_root_is_the_agent_or_the_first_agent_under_it(self):
        chain, pids = chain_of("bash", "alpha", "wrapper", "sshd")
        placement = place(chain, pids, "alpha")
        for root in (pids[2], pids[3]):
            with self.subTest(root=root):
                identity = ident(placement, pids, self.env(root), [self.spec()])
                self.assertEqual(channels(identity), ["zavod"])
                self.assertEqual(identity.addresses[0].qualifiers,
                                 (("ZAVOD_AGENT_ROOT_PID", str(root)), ("ZAVOD_AGENT_ROOT_START", "start-1")))

    def test_root_of_another_agent_is_not_ours(self):
        chain, pids = chain_of("bash", "alpha", "bash", "beta", "wrapper")
        placement = place(chain, pids, "alpha")
        self.assertFalse(RUNNER.owns_root(placement, pids[5], REG))
        # A root that is not an ancestor at all, or not a pid.
        chain, pids = chain_of("bash", "alpha", "wrapper")
        placement = place(chain, pids, "alpha")
        for root in ("4242", "x"):
            with self.subTest(root=root):
                env = dict(ENV)
                env["ZAVOD_AGENT_ROOT_PID"] = root
                identity = ident(placement, pids, env, [self.spec()])
                self.assertEqual(identity.addresses, [])
                self.assertEqual(identity.inherited, ["zavod"])


class AncestryTest(unittest.TestCase):

    def test_chain_ends_at_an_unknown_process_and_at_a_loop(self):
        source = fake_proc.FakeProcesses()
        source.add(10, 11, "python3")
        source.add(11, 12, "bash")
        source.add(12, 10, "alpha")
        process_info = source.info
        budget = iter(range(10))

        def lookup(pid):
            if next(budget, None) is None:
                self.fail("process discovery did not stop at the cycle")
            return process_info(pid)

        with mock.patch.object(source, "info", side_effect=lookup):
            self.assertEqual([p.pid for p in RUNNER.ancestry(source, 10)], [10, 11, 12])
        source.end(11)
        self.assertEqual([p.pid for p in RUNNER.ancestry(source, 10)], [10])

    def test_a_parent_created_after_its_child_ends_the_chain(self):
        # The parent of 11 ended and its PID went to a newer process: on
        # Windows the ppid of a dead parent stays.
        for clock in ("win", "3f2c9a1e-boot"):
            with self.subTest(clock=clock):
                source = fake_proc.FakeProcesses()
                source.add(10, 11, "python3", start="%s:300" % clock)
                source.add(11, 12, "bash", start="%s:200" % clock)
                source.add(12, 13, "alpha", start="%s:500" % clock)
                source.add(13, 1, "explorer", start="%s:100" % clock)
                self.assertEqual([p.pid for p in RUNNER.ancestry(source, 10)], [10, 11])

    def test_starts_of_different_clocks_or_forms_are_not_ordered(self):
        source = fake_proc.FakeProcesses()
        source.add(10, 11, "python3", start="boot-a:300")
        source.add(11, 12, "bash", start="boot-b:900")
        source.add(12, 1, "alpha", start="Thu Nov 27 05:00:00 2026")
        self.assertEqual([p.pid for p in RUNNER.ancestry(source, 10)], [10, 11, 12])

    def test_chain_caps_a_deep_sequence_of_distinct_processes(self):
        source = fake_proc.FakeProcesses()
        for pid in range(1, RUNNER.MAX_ANCESTRY + 3):
            source.add(pid, pid + 1, "alpha")
        self.assertEqual(len(RUNNER.ancestry(source, 1)), RUNNER.MAX_ANCESTRY)

    def test_chain_includes_pid_one_and_stops_before_pid_zero(self):
        source = fake_proc.FakeProcesses()
        source.add(40, 1, "alpha", start="win:100")
        source.add(1, 0, "init", start="win:100")
        source.add(0, 0, "kernel", start="win:0")
        self.assertEqual([p.pid for p in RUNNER.ancestry(source, 40)], [40, 1])

    def test_process_names_include_the_system_name_and_the_normalized_command_name(self):
        for command, name in (
            (r"C:\ToolsXX\XXAgent", "XXAgent"),
            ("/opt/Program Files/agent cli", "agent cli"),
            ("-Xorg", "Xorg"),
        ):
            with self.subTest(command=command):
                source = fake_proc.FakeProcesses()
                source.add(40, 0, "launcher", argv=[command])
                (proc,) = RUNNER.ancestry(source, 40)
                self.assertEqual(proc.names(), {"launcher", name})


class SystemProcessesTest(unittest.TestCase):

    def test_linux_process_arguments_keep_boundaries_and_replace_invalid_utf8(self):
        with mock.patch.object(RUNNER, "sys", types.SimpleNamespace(platform="linux")):
            for data, expected in (
                (b"/opt/alpha\0two words\0\xff\0", ["/opt/alpha", "two words", "\ufffd"]),
                (b"", None),
            ):
                with self.subTest(data=data):
                    reader = mock.Mock(return_value=io.BytesIO(data))
                    with mock.patch.object(RUNNER, "open", reader, create=True):
                        self.assertEqual(RUNNER.SystemProcesses.argv(71), expected)
                    reader.assert_called_once_with("/proc/71/cmdline", "rb")
            with mock.patch.object(RUNNER, "open", side_effect=FileNotFoundError, create=True):
                self.assertIsNone(RUNNER.SystemProcesses.argv(71))

    def test_linux_executable_refuses_a_relative_or_deleted_target(self):
        with mock.patch.object(RUNNER, "sys", types.SimpleNamespace(platform="linux")):
            for link, expected in (
                ("/opt/alpha", "/opt/alpha"),
                ("bin/alpha", None),
                ("/opt/alpha (deleted)", None),
            ):
                with self.subTest(link=link):
                    readlink = mock.Mock(return_value=link)
                    process_os = types.SimpleNamespace(path=os.path, readlink=readlink)
                    with mock.patch.object(RUNNER, "os", process_os):
                        self.assertEqual(RUNNER.SystemProcesses.executable(71), expected)
                    readlink.assert_called_once_with("/proc/71/exe")
            readlink = mock.Mock(side_effect=FileNotFoundError)
            with mock.patch.object(RUNNER, "os", types.SimpleNamespace(path=os.path, readlink=readlink)):
                self.assertIsNone(RUNNER.SystemProcesses.executable(71))

    @staticmethod
    def _darwin_sysctl(raw, lookup_status=0, read_status=0):
        def sysctl(mib, mib_count, dest, size, source, source_size):
            if (list(mib) != [1, 49, 71] or mib_count != 3 or source is not None
                    or size is None or getattr(source_size, "value", source_size) != 0):
                return -1
            length = ctypes.cast(size, ctypes.POINTER(ctypes.c_size_t))
            if dest is None:
                length[0] = len(raw)
                return lookup_status
            if read_status != 0:
                return read_status
            if not isinstance(dest, ctypes.Array) or min(length[0], ctypes.sizeof(dest)) < len(raw):
                return -1
            ctypes.memmove(dest, raw, len(raw))
            length[0] = len(raw)
            return 0

        return types.SimpleNamespace(sysctl=sysctl)

    def test_darwin_process_arguments_keep_padding_and_environment_separate(self):
        arguments = b"/opt/alpha\0\0\0/opt/alpha\0two words\0\xff\0ENV=value\0"
        raw = struct.pack("i", 3) + arguments
        libc = self._darwin_sysctl(raw)
        with mock.patch.object(RUNNER, "sys", types.SimpleNamespace(platform="darwin")), \
                mock.patch("ctypes.util.find_library", return_value="libc"), \
                mock.patch("ctypes.CDLL", return_value=libc):
            self.assertEqual(RUNNER.SystemProcesses.argv(71), ["/opt/alpha", "two words", "\ufffd"])
            self.assertEqual(RUNNER.SystemProcesses.executable(71), "/opt/alpha")

    def test_darwin_keeps_one_argument_and_requires_an_absolute_executable_path(self):
        for path, expected in ((b"/opt/\xffalpha", "/opt/\ufffdalpha"), (b"relative/alpha", None)):
            with self.subTest(path=path):
                libc = self._darwin_sysctl(struct.pack("i", 1) + path + b"\0\0Xagent\0")

                def find_library(name):
                    return "libc" if name == "c" else None

                def open_library(name, **_options):
                    if name != "libc":
                        raise OSError("the C library is unavailable")
                    return libc

                with mock.patch.object(RUNNER, "sys", types.SimpleNamespace(platform="darwin")), \
                        mock.patch("ctypes.util.find_library", side_effect=find_library), \
                        mock.patch("ctypes.CDLL", side_effect=open_library):
                    self.assertEqual(RUNNER.SystemProcesses.argv(71), ["Xagent"])
                    self.assertEqual(RUNNER.SystemProcesses.executable(71), expected)

    def test_darwin_refuses_unreadable_or_incomplete_process_data(self):
        valid = struct.pack("i", 1) + b"/opt/alpha\0\0/opt/alpha\0"
        for libc in (
            self._darwin_sysctl(valid, lookup_status=-1),
            self._darwin_sysctl(valid, read_status=-1),
            self._darwin_sysctl(b"\x01"),
            self._darwin_sysctl(struct.pack("i", 0) + b"/opt/alpha\0\0/opt/alpha\0"),
            self._darwin_sysctl(struct.pack("i", 4) + b"/opt/alpha\0\0/opt/alpha\0"),
        ):
            with mock.patch.object(RUNNER, "sys", types.SimpleNamespace(platform="darwin")), \
                    mock.patch("ctypes.util.find_library", return_value="libc"), \
                    mock.patch("ctypes.CDLL", return_value=libc):
                self.assertIsNone(RUNNER.SystemProcesses.argv(71))
                self.assertIsNone(RUNNER.SystemProcesses.executable(71))

    def test_windows_executable_closes_the_process_on_success_and_read_failure(self):
        path = "C:\\Program Files\\Agent\\agent.exe"
        for readable in (True, False):
            with self.subTest(readable=readable):
                kernel = mock.Mock()
                kernel.OpenProcess.return_value = 91

                def query_image(handle, flags, result, size):
                    capacity = ctypes.cast(size, ctypes.POINTER(ctypes.c_uint32))
                    if not readable or handle != 91 or flags != 0 or capacity[0] <= len(path):
                        return 0
                    result.value = path
                    capacity[0] = len(path)
                    return 1

                kernel.QueryFullProcessImageNameW.side_effect = query_image
                windows = types.SimpleNamespace(name="nt")
                with mock.patch.object(RUNNER, "sys", types.SimpleNamespace(platform="win32")), \
                        mock.patch.object(RUNNER, "os", windows), \
                        mock.patch("ctypes.WinDLL", return_value=kernel, create=True):
                    self.assertEqual(RUNNER.SystemProcesses.executable(71), path if readable else None)
                kernel.OpenProcess.assert_called_once_with(0x1000, 0, 71)
                kernel.CloseHandle.assert_called_once_with(91)

    @unittest.skipUnless(ctypes.sizeof(ctypes.c_void_p) == 8, "a native handle wider than a C int")
    def test_windows_executable_reads_and_closes_a_full_width_native_handle(self):
        handle = 0x20000005B
        image = ctypes.create_unicode_buffer("C:\\Agent\\agent.exe")
        released = []

        @ctypes.CFUNCTYPE(ctypes.c_void_p, ctypes.c_uint32, ctypes.c_int, ctypes.c_uint32)
        def open_process(access, inherit, pid):
            return handle if (access, inherit, pid) == (0x1000, 0, 71) else None

        @ctypes.CFUNCTYPE(ctypes.c_int, ctypes.c_void_p, ctypes.c_uint32, ctypes.c_void_p, ctypes.c_void_p)
        def query_image(process, flags, result, capacity):
            if process != handle or flags != 0 or not result or not capacity:
                return 0
            size = ctypes.cast(capacity, ctypes.POINTER(ctypes.c_uint32))
            if size[0] < len(image):
                return 0
            ctypes.memmove(result, image, ctypes.sizeof(image))
            size[0] = len(image) - 1
            return 1

        @ctypes.CFUNCTYPE(ctypes.c_int, ctypes.c_void_p)
        def close_handle(process):
            released.append(process)
            return 1

        kernel = types.SimpleNamespace(OpenProcess=open_process, QueryFullProcessImageNameW=query_image,
                                       CloseHandle=close_handle)

        def open_library(name, **_options):
            if not isinstance(name, str) or name.lower() != "kernel32":
                raise OSError("the process API is unavailable")
            return kernel

        with mock.patch.object(RUNNER, "sys", types.SimpleNamespace(platform="win32")), \
                mock.patch.object(RUNNER, "os", types.SimpleNamespace(name="nt")), \
                mock.patch("ctypes.WinDLL", side_effect=open_library, create=True):
            self.assertEqual(RUNNER.SystemProcesses.executable(71), image.value)
        self.assertEqual(released, [handle])

    def test_windows_arguments_release_the_process_and_the_native_argument_list(self):
        class UnicodeString(ctypes.Structure):
            _fields_ = [("length", ctypes.c_uint16), ("maximum", ctypes.c_uint16), ("text", ctypes.c_void_p)]

        path = "C:\\Program Files\\Agent\\agent.exe"
        command = '"%s" --prompt "two words"' % path
        line = ctypes.create_unicode_buffer(command)
        address = ctypes.addressof(line)
        length = len(command.encode("utf-16-le"))
        response = UnicodeString(length, length + 2, address)
        argv = (ctypes.c_wchar_p * 3)(path, "--prompt", "two words")

        def command_line(handle, information, dest, capacity, size):
            if handle != 91 or information != 60 or size is None:
                return -1
            if dest is None:
                if capacity != 0:
                    return -1
                ctypes.cast(size, ctypes.POINTER(ctypes.c_uint32))[0] = ctypes.sizeof(response)
                return -1
            if not isinstance(dest, ctypes.Array) or min(ctypes.sizeof(dest), capacity) < ctypes.sizeof(response):
                return -1
            ctypes.memmove(dest, ctypes.byref(response), ctypes.sizeof(response))
            return 0

        def split(value, argc):
            if value != command:
                return None
            ctypes.cast(argc, ctypes.POINTER(ctypes.c_int))[0] = len(argv)
            return argv

        read_wide = ctypes.wstring_at

        def read_line(pointer, count):
            if pointer != address or not 0 <= count <= len(command):
                raise ValueError("read outside the native command line")
            return read_wide(pointer, count)

        kernel, nt, shell = mock.Mock(), mock.Mock(), mock.Mock()
        kernel.OpenProcess.return_value = 91
        nt.NtQueryInformationProcess.side_effect = command_line
        shell.CommandLineToArgvW.side_effect = split
        libraries = {"kernel32": kernel, "ntdll": nt, "shell32": shell}
        with mock.patch.object(RUNNER, "sys", types.SimpleNamespace(platform="win32")), \
                mock.patch.object(RUNNER, "os", types.SimpleNamespace(name="nt")), \
                mock.patch("ctypes.WinDLL", side_effect=lambda name, **kwargs: libraries[name], create=True), \
                mock.patch("ctypes.wstring_at", side_effect=read_line):
            self.assertEqual(RUNNER.SystemProcesses.argv(71), [path, "--prompt", "two words"])
        kernel.OpenProcess.assert_called_once_with(0x1000, 0, 71)
        kernel.CloseHandle.assert_called_once_with(91)
        kernel.LocalFree.assert_called_once()
        self.assertEqual(kernel.LocalFree.call_args[0][0].value, ctypes.addressof(argv))

        response.text = None
        with mock.patch.object(RUNNER, "sys", types.SimpleNamespace(platform="win32")), \
                mock.patch.object(RUNNER, "os", types.SimpleNamespace(name="nt")), \
                mock.patch("ctypes.WinDLL", side_effect=lambda name, **kwargs: libraries[name], create=True), \
                mock.patch("ctypes.wstring_at", side_effect=AssertionError("read a null command line")):
            self.assertIsNone(RUNNER.SystemProcesses.argv(71))
        self.assertEqual(kernel.CloseHandle.call_count, 2)
        self.assertEqual(kernel.LocalFree.call_count, 1)


if __name__ == "__main__":
    unittest.main()
