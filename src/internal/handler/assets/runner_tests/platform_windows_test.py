#!/usr/bin/env python3
"""The Windows platform layer of the runner and the loader on a fake source
of security descriptors (fake_secdesc.py): matrix rows #90 (criterion (a)
of P-9, the term "private Windows directory"), #91 (no untrusted text for a
.cmd/.bat program, the message path and directory, the Codex executable)
and #125 (a monitor without client on Windows keeps its behaviour).

The expected values come from the spec, not from the code. Criterion (a):
the DACL exists and is protected from inheritance (a directory); allow
entries name only the user, SYSTEM and the administrators; Creator Owner
only as inherit-only; any other allow entry, read-only too, refuses; a
reparse point refuses; a file inside the private directory is judged by its
own DACL from the handle it is read through. US-11: a .cmd/.bat program
gets no byte of untrusted text in its arguments; a message path for it is
of ASCII letters, digits and \\ : . _ - only; the message directory is the
first private ASCII candidate, and without one the channel is not used;
Codex is its native executable, else a text of checked ids only. INV-7:
without client, Windows keeps the previous behaviour, with no new privacy
refusal.

Windows runs nowhere here: the tests run the platform layer in process with
os.name reading "nt" and the fake in place of the system source; what only
Windows shows is the SC-007 smoke (T034).

Run on its own: python3 internal/handler/assets/runner_tests/platform_windows_test.py
"""

import errno
import json
import os
import shutil
import stat
import sys
import tempfile
import types
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import fake_secdesc as fs  # noqa: E402
import harness  # noqa: E402

RUNNER = harness.load_runner()


def load_loader_client():
    ns = {"__name__": "loader_client_under_test"}
    exec(compile(harness._join_manifest(harness.LOADER_CLIENT_MANIFEST), "<skein-loader-client>", "exec"), ns)
    return ns


LOADER = load_loader_client()

ME = fs.ME
FOREIGN_READ = (fs.ALLOW, 0, fs.FILE_GENERIC_READ, fs.USERS)


def private_dir_view(extra=()):
    return fs.View(owner=ME, dacl=list(extra) + fs.private_dacl(), protected=True)


def private_file_view(extra=()):
    inherited = 0x10  # INHERITED_ACE: a file takes the entries of its directory
    return fs.View(owner=ME, dacl=list(extra) + [(fs.ALLOW, inherited, fs.FILE_ALL_ACCESS, ME),
                                                 (fs.ALLOW, inherited, fs.FILE_ALL_ACCESS, fs.SYSTEM),
                                                 (fs.ALLOW, inherited, fs.FILE_ALL_ACCESS, fs.ADMINS)])


class WindowsWorld(object):
    """A token directory with a token and starter.py on disk, the fake
    source answering for them, and os.name reading "nt" while active."""

    def __init__(self, test, dir_view=None, token_view=None, starter_view=None, fail_view=()):
        self.root = tempfile.mkdtemp(prefix="skein-win-")
        test.addCleanup(shutil.rmtree, self.root, True)
        self.token_dir = os.path.join(self.root, "skein-mon-sk-1-0011223344556677")
        os.mkdir(self.token_dir, 0o700)
        self.token = os.path.join(self.token_dir, "token")
        self.starter = os.path.join(self.token_dir, "starter.py")
        for path, text in ((self.token, "skm_" + "A" * 43), (self.starter, "print(1)\n")):
            with open(path, "w") as fh:
                fh.write(text)
        self.fake = fs.FakeSecurity(views={
            self.token_dir: dir_view or private_dir_view(),
            self.token: token_view or private_file_view(),
            self.starter: starter_view or private_file_view(),
        }, fail_view=fail_view)

    def active(self, ns):
        """Patches that make ns run its Windows layer on the fake."""
        self.crt = FakeMsvcrt()
        stack = [mock.patch.object(os, "name", "nt"),
                 mock.patch.object(os, "O_BINARY", 0, create=True),
                 mock.patch.dict(ns, {"_WIN_SECURITY": [(self.fake, ME)], "msvcrt": self.crt})]
        return _Stack(stack)

    def reads(self):
        """The handles opened to read data (a refused file is not read)."""
        return [h for h in self.fake.opened if h.path == self.token]


class FakeMsvcrt(object):
    """The CRT of the layer on a POSIX test system: a handle of the fake
    security source becomes a real descriptor of its path."""

    LK_NBLCK = 2
    LK_UNLCK = 0

    def __init__(self):
        self.handles = {}
        # The OSError locking raises (another process's lock, a failure), or
        # None: the byte is locked.
        self.lock_error = None
        self.locks = []

    def locking(self, fd, mode, nbytes):
        self.locks.append(mode)
        if mode == self.LK_NBLCK and self.lock_error is not None:
            raise self.lock_error

    def open_osfhandle(self, handle, flags):
        fd = os.open(handle.path, os.O_RDONLY)
        self.handles[fd] = handle
        return fd

    def get_osfhandle(self, fd):
        if fd not in self.handles:
            # A descriptor the layer opened itself (os.open): its path.
            self.handles[fd] = fs.Handle(os.readlink("/proc/self/fd/%d" % fd), fd)
        return self.handles[fd]


class _Stack(object):
    def __init__(self, patches):
        self.patches = patches

    def __enter__(self):
        for p in self.patches:
            p.start()
        return self

    def __exit__(self, *exc):
        for p in reversed(self.patches):
            p.stop()


class PrivateCriterionTest(unittest.TestCase):
    """Row #90: criterion (a) as a table, on a directory and on a file."""

    def test_refusals_and_passes(self):
        refuse = RUNNER.private_refusal
        io_flags = fs.OBJECT_INHERIT | fs.CONTAINER_INHERIT | fs.INHERIT_ONLY
        deny = (fs.DENY, 0, fs.FILE_ALL_ACCESS, fs.USERS)
        creator_owner = (fs.ALLOW, io_flags, fs.FILE_ALL_ACCESS, fs.CREATOR_OWNER)
        # SYSTEM_AUDIT_ACE_TYPE is neither an allow nor a deny ACE.
        audit = (2, 0, fs.FILE_GENERIC_READ, ME)
        cases = [
            ("a read-only allow ACE of another account on the directory",
             private_dir_view([FOREIGN_READ]), True, "open_to_others"),
            ("a read-only allow ACE of another account on a file in the private directory",
             private_file_view([FOREIGN_READ]), False, "open_to_others"),
            ("a NULL DACL", fs.View(owner=ME, null_dacl=True, protected=True), True, "open_to_others"),
            ("a DACL not protected from inheritance", fs.View(owner=ME, dacl=fs.private_dacl()), True,
             "open_to_others"),
            ("a reparse point", fs.View(owner=ME, dacl=fs.private_dacl(), protected=True, reparse=True), True,
             "symlink"),
            ("Creator Owner applying to the directory itself",
             private_dir_view([(fs.ALLOW, 0, fs.FILE_ALL_ACCESS, fs.CREATOR_OWNER)]), True, "open_to_others"),
            ("Creator Owner inherit-only", private_dir_view([creator_owner]), True, None),
            ("the user, SYSTEM and the administrators", private_dir_view(), True, None),
            ("a file of the user, SYSTEM and the administrators", private_file_view(), False, None),
            ("a deny ACE of another account", private_dir_view([deny]), True, None),
            ("a foreign allow ACE after a deny ACE", private_dir_view([deny, FOREIGN_READ]), True,
             "open_to_others"),
            ("a foreign allow ACE after trusted ACEs",
             fs.View(owner=ME, dacl=fs.private_dacl() + [FOREIGN_READ], protected=True), True,
             "open_to_others"),
            ("a foreign allow ACE after inherit-only Creator Owner", private_dir_view([creator_owner, FOREIGN_READ]),
             True, "open_to_others"),
            ("an ACE other than allow or deny", private_dir_view([audit]), True, "open_to_others"),
            # The owner may open it to others whatever the DACL says.
            ("a private DACL with another account as owner",
             fs.View(owner=fs.USERS, dacl=fs.private_dacl(), protected=True), True, "foreign_owner"),
            ("a private file of another owner", fs.View(owner=fs.USERS, dacl=private_file_view().dacl), False,
             "foreign_owner"),
            ("no owner read", fs.View(owner=None, dacl=fs.private_dacl(), protected=True), True, "foreign_owner"),
            ("owned by SYSTEM", fs.View(owner=fs.SYSTEM, dacl=fs.private_dacl(), protected=True), True, None),
            ("owned by the administrators", fs.View(owner=fs.ADMINS, dacl=fs.private_dacl(), protected=True), True,
             None),
        ]
        for name, view, directory, want in cases:
            with self.subTest(name):
                self.assertEqual(refuse(view, ME, directory), want)

    def test_a_file_is_refused_before_it_is_read(self):
        cases = [
            ("a foreign read ACE on the token file", dict(token_view=private_file_view([FOREIGN_READ]))),
            ("a foreign read ACE on the token directory", dict(dir_view=private_dir_view([FOREIGN_READ]))),
            ("a token directory that inherits", dict(dir_view=fs.View(owner=ME, dacl=fs.private_dacl()))),
        ]
        for name, kwargs in cases:
            with self.subTest(name):
                world = WindowsWorld(self, **kwargs)
                with world.active(RUNNER.__dict__):
                    with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
                        RUNNER.WindowsPlatform.read_token(world.token)
                self.assertEqual(ctx.exception.reason, "open_to_others")
                expected_path = world.token_dir if "dir_view" in kwargs else world.token
                self.assertEqual(ctx.exception.path, expected_path)

    def test_a_path_that_resolves_elsewhere_is_refused(self):
        # A junction on a component above the file: the reparse check of the
        # last component does not see it, the final path of the handle does.
        for target in ("token", "directory"):
            with self.subTest(target=target):
                world = WindowsWorld(self)
                elsewhere = os.path.join(self.id().replace(".", "_"), "elsewhere")
                if target == "token":
                    world.fake.views[world.token] = fs.View(owner=ME, dacl=private_file_view().dacl,
                                                            final=os.path.join("/elsewhere", "token"))
                else:
                    world.fake.views[world.token_dir] = fs.View(owner=ME, dacl=fs.private_dacl(), protected=True,
                                                                final="/elsewhere/" + elsewhere)
                with world.active(RUNNER.__dict__):
                    with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
                        RUNNER.WindowsPlatform.read_token(world.token)
                self.assertEqual(ctx.exception.reason, "symlink")
                self.assertEqual(ctx.exception.path, world.token if target == "token" else world.token_dir)

    def test_the_token_and_its_parent_have_distinct_file_types(self):
        cases = [
            ("token", fs.FILE_ATTRIBUTE_DIRECTORY, "not_regular"),
            ("token_dir", 0, "not_directory"),
        ]
        for target, attributes, reason in cases:
            with self.subTest(target=target):
                world = WindowsWorld(self)
                path = getattr(world, target)
                world.fake.views[path].attributes = attributes
                with world.active(RUNNER.__dict__):
                    with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
                        RUNNER.WindowsPlatform.read_token(world.token)
                self.assertEqual((ctx.exception.reason, ctx.exception.path), (reason, path))
                self.assertNotIn(world.token, [handle.path for handle in world.crt.handles.values()])
                self.assertEqual(world.fake.open_handles(), [])

    def test_a_reparse_point_on_the_token_is_refused_without_reading_its_data(self):
        world = WindowsWorld(self)
        world.fake.views[world.token].reparse = True
        with world.active(RUNNER.__dict__):
            with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
                RUNNER.WindowsPlatform.read_token(world.token)
        self.assertEqual((ctx.exception.reason, ctx.exception.path), ("symlink", world.token))
        self.assertEqual(world.crt.handles, {})
        self.assertEqual(world.fake.open_handles(), [])

    def test_a_missing_token_and_an_open_error_keep_the_refused_path(self):
        for code, reason in ((2, "not_found"), (3, "not_found"), (5, "unreadable")):
            with self.subTest(winerror=code):
                world = WindowsWorld(self)
                open_path = world.fake.open

                def refuse_token(path, data=False):
                    if path == world.token:
                        raise OSError(code, "cannot open token")
                    return open_path(path, data)

                with world.active(RUNNER.__dict__), mock.patch.object(world.fake, "open", side_effect=refuse_token):
                    with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
                        RUNNER.WindowsPlatform.read_token(world.token)
                self.assertEqual((ctx.exception.reason, ctx.exception.path), (reason, world.token))
                self.assertEqual(world.fake.open_handles(), [])

    def test_the_token_parent_is_opened_for_security_and_the_token_for_data(self):
        world = WindowsWorld(self)
        open_path = world.fake.open

        def require_access(path, data=False):
            if path == world.token_dir and data:
                raise OSError(5, "only metadata access to the directory is allowed")
            if path == world.token and not data:
                raise OSError(5, "the token must be opened for data")
            return open_path(path, data)

        with world.active(RUNNER.__dict__), mock.patch.object(world.fake, "open", side_effect=require_access):
            self.assertEqual(RUNNER.WindowsPlatform.read_token(world.token), b"skm_" + b"A" * 43)
        self.assertEqual([handle.path for handle in world.fake.closed], [world.token_dir])

    def test_the_first_token_read_uses_the_current_users_security_source(self):
        world = WindowsWorld(self)
        with world.active(RUNNER.__dict__), mock.patch.dict(RUNNER.__dict__, {"_WIN_SECURITY": []}), \
                mock.patch.object(RUNNER, "WinSecurity", return_value=world.fake):
            self.assertEqual(RUNNER.WindowsPlatform.read_token(world.token), b"skm_" + b"A" * 43)

    def test_an_unreadable_descriptor_of_the_open_file_refuses(self):
        for target in ("token", "token_dir"):
            with self.subTest(target=target):
                world = WindowsWorld(self)
                path = getattr(world, target)
                world.fake.fail_view = {path}
                with world.active(RUNNER.__dict__):
                    with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
                        RUNNER.WindowsPlatform.read_token(world.token)
                self.assertEqual((ctx.exception.reason, ctx.exception.path), ("unreadable", path))
                self.assertEqual(world.fake.open_handles(), [])

    def test_the_loader_refuses_starter_and_token_directory_before_the_token(self):
        cases = [
            ("starter.py open to others", dict(starter_view=private_file_view([FOREIGN_READ]))),
            ("the token directory open to others", dict(dir_view=private_dir_view([FOREIGN_READ]))),
        ]
        for name, kwargs in cases:
            with self.subTest(name):
                world = WindowsWorld(self, **kwargs)
                with world.active(LOADER):
                    self.assertFalse(LOADER["loader_client_trusted"](world.token))
                # The decision came before any read of the token.
                self.assertEqual(world.reads(), [])

    def test_the_loader_reads_no_token_that_is_open_to_others(self):
        world = WindowsWorld(self, token_view=private_file_view([FOREIGN_READ]))
        with world.active(LOADER):
            with self.assertRaises(LOADER["Stop"]) as ctx:
                LOADER["loader_client_read_token"](world.token)
        self.assertEqual(ctx.exception.reason, "token_file_insecure")


class RunnerRereadsByTheCriterionTest(unittest.TestCase):
    """US-11, P-9 (a): the working runner reads the token and its own files
    again through a handle the platform layer checked; the loader's check
    of an earlier open does not cover a file replaced or opened to others
    since."""

    def test_the_runner_refuses_a_token_opened_to_others_after_the_loader(self):
        world = WindowsWorld(self)
        with world.active(LOADER):
            self.assertEqual(LOADER["loader_client_read_token"](world.token), "skm_" + "A" * 43)
        world.fake.views[world.token] = private_file_view([FOREIGN_READ])
        with world.active(RUNNER.__dict__):
            with self.assertRaises(RUNNER.Stop) as ctx:
                RUNNER.read_token_once(world.token)
        self.assertEqual(ctx.exception.reason, "token_file_insecure")

    def test_the_runner_reads_a_private_token(self):
        for prefix in ("", "\\\\?\\"):
            with self.subTest(final_path_prefix=prefix):
                world = WindowsWorld(self)
                world.fake.views[world.token].final = prefix + world.token
                with world.active(RUNNER.__dict__):
                    self.assertEqual(RUNNER.read_token_once(world.token), "skm_" + "A" * 43)
                self.assertEqual(len(world.reads()), 1)

    def test_a_failed_reread_preserves_the_token_unless_it_is_missing_or_empty(self):
        for case, reason, delete in (
                ("missing", "token_file_missing", True),
                ("reparse point", "token_file_insecure", False),
                ("foreign owner", "token_file_insecure", False),
                ("unreadable descriptor", "token_file_missing", False),
                ("invalid UTF-8", "token_file_missing", False),
                ("whitespace only", "token_file_missing", True)):
            with self.subTest(case=case):
                world = WindowsWorld(self)
                view = world.fake.views[world.token]
                if case == "reparse point":
                    view.reparse = True
                elif case == "foreign owner":
                    view.owner = fs.USERS
                elif case == "unreadable descriptor":
                    world.fake.fail_view.add(world.token)
                elif case in ("invalid UTF-8", "whitespace only"):
                    with open(world.token, "wb") as fh:
                        fh.write(b"\xff" if case == "invalid UTF-8" else b" \n\t")
                elif case == "missing":
                    os.remove(world.token)

                native_open = world.fake.open

                def open_handle(path, data=False):
                    if path == world.token and not os.path.exists(path):
                        raise FileNotFoundError(2, path)
                    return native_open(path, data)

                with world.active(RUNNER.__dict__), mock.patch.object(world.fake, "open", open_handle), \
                        mock.patch.object(RUNNER, "_stopping", False), \
                        mock.patch.object(os, "read", wraps=os.read) as read_bytes:
                    with self.assertRaises(RUNNER.Stop) as ctx:
                        RUNNER.read_token_once(world.token)
                self.assertEqual(ctx.exception.reason, reason)
                self.assertIs(ctx.exception.delete_token, delete)
                if case in ("invalid UTF-8", "whitespace only"):
                    self.assertGreater(read_bytes.call_count, 0)
                else:
                    read_bytes.assert_not_called()

    def test_the_takeover_request_is_read_by_the_criterion(self):
        world = WindowsWorld(self)
        path = RUNNER.takeover_file_path(world.token)
        with open(path, "w") as fh:
            fh.write('{"preflightId": 3, "id": "t-1"}')
        with world.active(RUNNER.__dict__), mock.patch.dict(RUNNER.__dict__, {"LOADER_MODE": "client"}):
            world.fake.views[path] = private_file_view()
            self.assertEqual(RUNNER.load_takeover(world.token), {"preflightId": 3, "id": "t-1"})
            world.fake.views[path] = private_file_view([FOREIGN_READ])
            self.assertIsNone(RUNNER.load_takeover(world.token))


class FakeKernel32(object):
    """kernel32 of the job object calls: each records its arguments and
    answers the BOOL the test gives (True by default)."""

    def __init__(self, **answers):
        self.answers = answers
        self.calls = []
        self.limits = None

    def _answer(self, name, *args):
        self.calls.append((name,) + args)
        answer = self.answers.get(name, True)
        if isinstance(answer, Exception):
            raise answer
        return answer

    def CreateJobObjectW(self, attrs, name):
        self.calls.append(("CreateJobObjectW",))
        return self.answers.get("CreateJobObjectW", 77)

    def SetInformationJobObject(self, job, klass, info, size):
        self.limits = (klass, info._obj.BasicLimitInformation.LimitFlags)
        return self._answer("SetInformationJobObject", job)

    def AssignProcessToJobObject(self, job, handle):
        return self._answer("AssignProcessToJobObject", job, handle)

    def TerminateJobObject(self, job, code):
        return self._answer("TerminateJobObject", job)

    def CloseHandle(self, job):
        return self._answer("CloseHandle", job)


class JobObjectTest(unittest.TestCase):
    """The job of a Windows call kills its processes on close, every BOOL of
    its calls is checked, and a tree that may outlive the call makes the
    outcome unknown, not a silent kill of the root alone."""

    def jobs(self, **answers):
        jobs = RUNNER._WindowsJobs()
        jobs._k32, jobs._nt = FakeKernel32(**answers), object()
        patch = mock.patch.object(RUNNER.ctypes, "get_last_error", lambda: 5, create=True)
        patch.start()
        self.addCleanup(patch.stop)
        return jobs

    class Proc(object):
        _handle = 9

    def test_the_job_kills_its_processes_on_close(self):
        jobs = self.jobs()
        self.assertEqual(jobs.make(self.Proc()), 77)
        self.assertEqual(jobs._k32.limits, (9, 0x2000))

    def test_a_job_without_kill_on_close_is_a_refusal(self):
        jobs = self.jobs(SetInformationJobObject=False)
        with self.assertRaises(RUNNER.ExecutorRefusal):
            jobs.make(self.Proc())
        self.assertIn(("CloseHandle", 77), jobs._k32.calls)
        self.assertNotIn("AssignProcessToJobObject", [c[0] for c in jobs._k32.calls])

    def test_close_checks_every_bool(self):
        self.assertIsNone(self.jobs().close(77))
        # The close still ends the tree by kill-on-close.
        self.assertIsNone(self.jobs(TerminateJobObject=False).close(77))
        failure = self.jobs(TerminateJobObject=False, CloseHandle=False).close(77)
        self.assertIn("TerminateJobObject error 5", failure)
        self.assertIn("CloseHandle error 5", failure)
        self.assertIn("CloseHandle", self.jobs(CloseHandle=OSError("closed")).close(77))

    def test_a_tree_not_killed_is_unknown(self):
        rows = [{"match": {"exitCode": 0}, "outcome": "queued"}]
        result = RUNNER.CallResult(0, b"", b"", False, tree_failure="CloseHandle error 5")
        self.assertEqual(RUNNER.classify_result(rows, result), ("unknown", {"treeKill": "CloseHandle error 5"}))
        self.assertEqual(RUNNER.classify_result(rows, RUNNER.CallResult(0, b"", b"", False))[0], "queued")

    def test_the_native_job_api_keeps_pointer_width_and_reuses_the_libraries(self):
        from ctypes import wintypes

        kernel, nt = mock.Mock(), mock.Mock()
        with mock.patch.object(RUNNER.ctypes, "WinDLL", side_effect=[kernel, nt], create=True) as dll:
            jobs = RUNNER._WindowsJobs()
            self.assertEqual(jobs._api(), (kernel, nt))
            self.assertEqual(jobs._api(), (kernel, nt))
        self.assertEqual(dll.call_args_list, [mock.call("kernel32", use_last_error=True), mock.call("ntdll")])
        for function, arguments, result in (
                (kernel.CreateJobObjectW, (wintypes.LPVOID, wintypes.LPCWSTR), wintypes.HANDLE),
                (kernel.AssignProcessToJobObject, (wintypes.HANDLE, wintypes.HANDLE), wintypes.BOOL),
                (kernel.TerminateJobObject, (wintypes.HANDLE, wintypes.UINT), wintypes.BOOL),
                (kernel.CloseHandle, (wintypes.HANDLE,), wintypes.BOOL),
                (kernel.SetInformationJobObject,
                 (wintypes.HANDLE, RUNNER.ctypes.c_int, wintypes.LPVOID, wintypes.DWORD), wintypes.BOOL),
                (nt.NtResumeProcess, (wintypes.HANDLE,), wintypes.LONG)):
            self.assertEqual(function.argtypes, arguments)
            self.assertIs(function.restype, result)

    def test_a_resume_refusal_names_the_windows_status(self):
        jobs = RUNNER._WindowsJobs()
        nt = mock.Mock()
        nt.NtResumeProcess.side_effect = [0, 0xC0000022 - (1 << 32), OSError("resume unavailable")]
        jobs._k32, jobs._nt = mock.Mock(), nt
        proc = types.SimpleNamespace(_handle=0x100000041)
        jobs.resume(77, proc)
        for hint in ("0xc0000022", "resume unavailable"):
            with self.subTest(hint=hint):
                with self.assertRaises(RUNNER.ExecutorRefusal) as refused:
                    jobs.resume(77, proc)
                self.assertIn(hint, refused.exception.reason)
        self.assertEqual(nt.NtResumeProcess.call_args_list, [mock.call(proc._handle)] * 3)

    def test_the_platform_resumes_only_after_the_process_joins_its_job(self):
        platform = RUNNER.WindowsPlatform
        jobs = mock.Mock()
        jobs.make.return_value = 77
        jobs.close.return_value = "could not close the job"
        child = mock.Mock()
        self.assertEqual(platform.tree_popen_options(), {"creationflags": 0x08000004})
        self.assertEqual(platform.child_popen_options(), {"creationflags": 0x08000000})
        with mock.patch.object(RUNNER, "_WINDOWS_JOBS", jobs):
            job = platform.tree_make(child)
            platform.tree_start(child, job)
            child.kill.assert_not_called()
            self.assertEqual(platform.tree_kill(child, job), "could not close the job")
            self.assertEqual(jobs.method_calls, [mock.call.make(child), mock.call.resume(77, child), mock.call.close(77)])
            child.kill.assert_called_once_with()

            jobs.make.side_effect = RUNNER.ExecutorRefusal("the job could not be made")
            with self.assertRaises(RUNNER.ExecutorRefusal):
                platform.tree_make(child)
            self.assertEqual(child.kill.call_count, 2)
            self.assertIsNone(platform.tree_kill(child, None))
            self.assertEqual(jobs.close.call_count, 1)
            self.assertEqual(child.kill.call_count, 3)


class NativeWinSecurityTest(unittest.TestCase):
    def setUp(self):
        self.kern = mock.Mock()
        self.advapi = mock.Mock()
        self.error = mock.Mock(return_value=5)
        patch = mock.patch.object(RUNNER.ctypes, "get_last_error", self.error, create=True)
        patch.start()
        self.addCleanup(patch.stop)
        with mock.patch.object(RUNNER.ctypes, "WinDLL", side_effect=[self.kern, self.advapi], create=True) as dll:
            self.security = RUNNER.WinSecurity()
        self.assertEqual(dll.call_args_list, [mock.call("kernel32", use_last_error=True),
                                             mock.call("advapi32", use_last_error=True)])

    def test_handles_open_with_the_access_and_sharing_for_the_requested_read(self):
        path = "C:\\private\\token"
        handle = 0x100000031
        self.kern.CreateFileW.return_value = handle
        self.assertIs(self.kern.CreateFileW.restype, RUNNER.ctypes.c_void_p)
        for data, access, share in ((False, 0x20080, 0x3), (True, 0x80020080, 0x7)):
            with self.subTest(data=data):
                self.assertEqual(self.security.open(path, data=data), handle)
                self.kern.CreateFileW.assert_called_with(path, access, share, None, 3, 0x02200000, None)
        self.security.close(handle)
        self.kern.CloseHandle.assert_called_once_with(handle)

        for invalid in (None, RUNNER.ctypes.c_void_p(-1).value):
            with self.subTest(invalid=invalid):
                self.kern.CreateFileW.return_value = invalid
                with self.assertRaises(OSError) as failed:
                    self.security.open(path)
                self.assertEqual(failed.exception.errno, 5)
                self.assertIn("CreateFileW", str(failed.exception))

    def test_the_user_sid_is_read_and_both_native_resources_are_released(self):
        ctypes = RUNNER.ctypes
        process = 0x100000025
        token = 0x100000041
        sid = 0x100000013
        converted = ctypes.create_unicode_buffer(ME)
        self.kern.GetCurrentProcess.return_value = process

        def open_token(handle, access, out):
            self.assertEqual((handle, access), (process, 0x0008))
            out._obj.value = token
            return True

        def token_user(handle, kind, buffer, size, required):
            self.assertEqual((handle.value, kind), (token, 1))
            if buffer is None:
                self.assertEqual(size, 0)
                required._obj.value = ctypes.sizeof(ctypes.c_void_p)
                return False
            self.assertEqual(size.value, ctypes.sizeof(ctypes.c_void_p))
            ctypes.c_void_p.from_buffer(buffer).value = sid
            return True

        def convert(handle, out):
            self.assertEqual(handle, sid)
            out._obj.value = ctypes.addressof(converted)
            return True

        self.advapi.OpenProcessToken.side_effect = open_token
        self.advapi.GetTokenInformation.side_effect = token_user
        self.advapi.ConvertSidToStringSidW.side_effect = convert
        read_sid = ctypes.wstring_at

        def read_returned_sid(address):
            self.assertEqual(address, ctypes.addressof(converted))
            return read_sid(address)

        with mock.patch.object(ctypes, "wstring_at", read_returned_sid):
            self.assertEqual(self.security.me(), ME)
        self.assertEqual(self.advapi.GetTokenInformation.call_count, 2)
        self.assertEqual(self.kern.CloseHandle.call_args[0][0].value, token)
        self.assertEqual(self.kern.LocalFree.call_args[0][0].value, ctypes.addressof(converted))

    def test_directory_creation_uses_a_private_noninheritable_descriptor(self):
        ctypes = RUNNER.ctypes
        path = "C:\\private\\new"
        descriptor = 0x100000052

        def convert(sddl, version, out, size):
            self.assertTrue(sddl.startswith("D:P"))
            self.assertEqual(sddl.count("(A;OICI;FA;;;"), 3)
            for sid in (ME, "SY", "BA"):
                self.assertIn(";;;" + sid + ")", sddl)
            self.assertEqual((version, size), (1, None))
            out._obj.value = descriptor
            return True

        def create(actual, ref):
            attrs = ref._obj
            self.assertEqual((attrs.descriptor, attrs.inherit), (descriptor, 0))
            self.assertEqual(attrs.length, ctypes.sizeof(RUNNER._SecurityAttributes))
            self.assertEqual(actual, path)
            return True

        with mock.patch.object(self.security, "me", return_value=ME):
            self.advapi.ConvertStringSecurityDescriptorToSecurityDescriptorW.side_effect = convert
            self.kern.CreateDirectoryW.side_effect = create
            self.security.make_private_dir(path)

            self.kern.CreateDirectoryW.side_effect = None
            self.kern.CreateDirectoryW.return_value = False
            self.error.return_value = 183
            with self.assertRaises(FileExistsError):
                self.security.make_private_dir(path)
        self.assertEqual([call[0][0].value for call in self.kern.LocalFree.call_args_list], [descriptor, descriptor])

    def test_the_native_view_preserves_owner_acl_attributes_and_final_path(self):
        ctypes = RUNNER.ctypes
        handle = 0x100000035
        owner_sid = 0x100000045
        final = "\\\\?\\C:\\private\\entry"
        descriptor = ctypes.create_string_buffer(8)
        ctypes.c_uint16.from_buffer(descriptor, 2).value = 0x1000
        acl = ctypes.create_string_buffer(8)
        ctypes.c_uint16.from_buffer(acl, 4).value = 2
        allow = ctypes.create_string_buffer(12)
        ctypes.c_uint8.from_buffer(allow).value = fs.ALLOW
        ctypes.c_uint8.from_buffer(allow, 1).value = fs.OBJECT_INHERIT
        ctypes.c_uint32.from_buffer(allow, 4).value = fs.FILE_GENERIC_READ
        unknown = ctypes.create_string_buffer(12)
        ctypes.c_uint8.from_buffer(unknown).value = 2

        def information(actual, buf):
            self.assertEqual(actual, handle)
            ctypes.c_uint32.from_buffer(buf).value = 0x410
            return True

        def final_path(actual, buf, size, flags):
            self.assertEqual((actual, flags), (handle, 0))
            self.assertEqual(size, len(buf))
            buf.value = final
            return len(final)

        def security_info(actual, kind, bits, owner, group, dacl, sacl, sd):
            self.assertEqual((actual, kind, bits, group, sacl), (handle, 1, 0x5, None, None))
            owner._obj.value = owner_sid
            dacl._obj.value = ctypes.addressof(acl)
            sd._obj.value = ctypes.addressof(descriptor)
            return 0

        def ace(actual, index, out):
            self.assertEqual(actual, ctypes.addressof(acl))
            out._obj.value = ctypes.addressof((allow, unknown)[index])
            return True

        def sid(pointer):
            if isinstance(pointer, ctypes.c_void_p):
                self.assertEqual(pointer.value, owner_sid)
                return ME
            self.assertEqual(pointer, ctypes.addressof(allow) + 8)
            return fs.USERS

        self.kern.GetFileInformationByHandle.side_effect = information
        self.kern.GetFinalPathNameByHandleW.side_effect = final_path
        self.advapi.GetSecurityInfo.side_effect = security_info
        self.advapi.GetAce.side_effect = ace
        with mock.patch.object(self.security, "_sid", sid):
            view = self.security.view(handle)

        self.assertEqual((view.reparse, view.owner, view.final, view.protected, view.attributes),
                         (True, ME, final, True, 0x410))
        self.assertEqual(view.dacl, [(fs.ALLOW, fs.OBJECT_INHERIT, fs.FILE_GENERIC_READ, fs.USERS), (2, 0, 0, None)])
        self.kern.LocalFree.assert_called_once()
        self.assertEqual(self.kern.LocalFree.call_args[0][0].value, ctypes.addressof(descriptor))


class WindowsDetachedStartTest(unittest.TestCase):
    def test_the_receipt_holds_the_input_until_the_decision(self):
        argv = ["python.exe", "runner.py"]
        env = {"LOCALAPPDATA": "C:\\AppData"}
        for accept in (None, True, False):
            with self.subTest(accept=accept):
                child = mock.Mock(pid=123)
                child.poll.return_value = None
                reaper = mock.Mock()

                def receipt(stream, timeout):
                    self.assertIs(stream, child.stdout)
                    self.assertEqual(timeout, 0.25)
                    self.assertEqual(child.stdin.close.called, accept is None)
                    return "ready"

                def decide(line):
                    self.assertEqual(line, "ready")
                    child.stdin.close.assert_not_called()
                    return accept

                with mock.patch.object(RUNNER.subprocess, "Popen", return_value=child) as spawn, \
                        mock.patch.object(RUNNER, "_win_read_line", receipt), \
                        mock.patch.object(RUNNER, "threading", types.SimpleNamespace(Thread=reaper)):
                    callback = None if accept is None else decide
                    result = RUNNER.WindowsPlatform.spawn_detached(argv, b"payload\n", env, 0.25, callback)

                self.assertEqual(result, (child.pid, "ready"))
                spawn.assert_called_once_with(argv, stdin=RUNNER.subprocess.PIPE, stdout=RUNNER.subprocess.PIPE,
                                              stderr=RUNNER.subprocess.DEVNULL, env=env, close_fds=True,
                                              creationflags=RUNNER._DETACHED_FLAGS)
                reaper.assert_called_once_with(target=child.wait, daemon=True)
                reaper.return_value.start.assert_called_once_with()
                child.stdin.write.assert_called_once_with(b"payload\n")
                child.stdin.flush.assert_called_once_with()
                self.assertTrue(child.stdin.close.called)
                child.stdout.close.assert_called_once_with()
                self.assertEqual(child.kill.call_count, int(accept is False))

    def test_receipt_reading_returns_only_a_complete_line_before_the_wait_ends(self):
        for raw, deliver, expected in ((b"ready\n", True, "ready"), (b"partial", True, None),
                                       (b"", True, None), (b"ready\n", False, None),
                                       (b"m\xff\n", True, "m\ufffd")):
            with self.subTest(raw=raw, deliver=deliver):
                stream = mock.Mock()
                stream.readline.return_value = raw
                thread = mock.Mock()

                def make_thread(target, daemon):
                    self.assertTrue(daemon)
                    if deliver:
                        thread.start.side_effect = target
                    return thread

                with mock.patch.object(RUNNER, "threading", types.SimpleNamespace(Thread=make_thread)):
                    self.assertEqual(RUNNER._win_read_line(stream, 0.25), expected)
                thread.start.assert_called_once_with()
                thread.join.assert_called_once_with(0.25)


class WindowsProcessInfoTest(unittest.TestCase):
    def setUp(self):
        self.pid = 123
        self.snapshot = 0x100000045
        self.process = 0x100000067
        self.kernel = mock.Mock()
        self.kernel.CreateToolhelp32Snapshot.return_value = self.snapshot
        self.kernel.OpenProcess.return_value = self.process
        self.kernel.Process32FirstW.side_effect = lambda _, ref: self.entry(ref, 11, "unrelated.exe")
        self.kernel.Process32NextW.side_effect = [True, False]
        self.native_kernel = RUNNER._win_kernel32
        patch = mock.patch.object(RUNNER, "_win_kernel32", return_value=self.kernel)
        patch.start()
        self.addCleanup(patch.stop)

    def entry(self, ref, pid, name):
        entry = ref._obj
        self.assertEqual(entry.size, RUNNER.ctypes.sizeof(RUNNER._ProcessEntry32W))
        entry.pid = pid
        entry.ppid = 23
        entry.exe = name
        return True

    def times(self, _, creation, exit_time, kernel, user, exited=0):
        creation._obj.value = 0x100000089
        exit_time._obj.value = exited
        kernel._obj.value = 2
        user._obj.value = 3
        return True

    def test_process_lookup_uses_pointer_sized_handles(self):
        ctypes = RUNNER.ctypes
        with mock.patch.object(RUNNER, "_WIN_KERNEL32", []), \
                mock.patch.object(ctypes, "WinDLL", return_value=self.kernel, create=True) as dll:
            self.assertIs(self.native_kernel(), self.kernel)
            self.assertIs(self.native_kernel(), self.kernel)
        dll.assert_called_once_with("kernel32", use_last_error=True)
        self.assertIs(self.kernel.CreateToolhelp32Snapshot.restype, ctypes.c_void_p)
        self.assertIs(self.kernel.OpenProcess.restype, ctypes.c_void_p)
        entry_pointer = ctypes.POINTER(RUNNER._ProcessEntry32W)
        for function in (self.kernel.Process32FirstW, self.kernel.Process32NextW):
            self.assertEqual(function.argtypes, (ctypes.c_void_p, entry_pointer))
            self.assertIs(function.restype, ctypes.c_int)
        self.assertEqual(self.kernel.GetProcessTimes.argtypes,
                         (ctypes.c_void_p,) + (ctypes.POINTER(ctypes.c_uint64),) * 4)
        self.assertEqual(self.kernel.CloseHandle.argtypes, (ctypes.c_void_p,))

    def test_process_info_reads_the_matching_entry_and_start(self):
        for executable, name in (("agent.EXE", "agent"), ("agent-worker", "agent-worker")):
            with self.subTest(executable=executable):
                self.kernel.reset_mock()

                def next_entry(_, ref):
                    return self.kernel.Process32NextW.call_count == 1 and self.entry(ref, self.pid, executable)

                self.kernel.Process32NextW.side_effect = next_entry
                self.kernel.GetProcessTimes.side_effect = self.times
                info = RUNNER.WindowsPlatform.process_info(self.pid)

                self.assertEqual((info.pid, info.ppid, info.start, info.name),
                                 (self.pid, 23, "win:%d" % 0x100000089, name))
                self.assertEqual((info.pgid, info.tpgid, info.tty), (self.pid, -1, None))
                self.kernel.CreateToolhelp32Snapshot.assert_called_once_with(0x2, 0)
                self.assertEqual(self.kernel.Process32FirstW.call_args[0][0], self.snapshot)
                self.assertEqual(self.kernel.Process32NextW.call_args[0][0], self.snapshot)
                self.kernel.OpenProcess.assert_called_once_with(0x1000, 0, self.pid)
                self.assertEqual(self.kernel.GetProcessTimes.call_args[0][0], self.process)
                self.assertEqual(self.kernel.CloseHandle.call_args_list,
                                 [mock.call(self.snapshot), mock.call(self.process)])

    def test_process_info_refuses_an_unavailable_snapshot(self):
        for invalid in (None, RUNNER.ctypes.c_void_p(-1).value):
            with self.subTest(invalid=invalid):
                self.kernel.CreateToolhelp32Snapshot.return_value = invalid
                self.assertIsNone(RUNNER.WindowsPlatform.process_info(self.pid))
        self.kernel.Process32FirstW.assert_not_called()
        self.kernel.OpenProcess.assert_not_called()
        self.kernel.CloseHandle.assert_not_called()

    def test_process_info_refuses_an_exited_or_unreadable_process(self):
        self.kernel.Process32FirstW.side_effect = lambda _, ref: self.entry(ref, self.pid, "agent.exe")
        for open_handle, exited in ((0, None), (self.process, None), (self.process, 1)):
            with self.subTest(open_handle=open_handle, exited=exited):
                self.kernel.reset_mock()
                self.kernel.OpenProcess.return_value = open_handle
                self.kernel.GetProcessTimes.return_value = False
                self.kernel.GetProcessTimes.side_effect = (lambda *args: self.times(*args, exited=exited)) \
                    if exited is not None else None

                self.assertIsNone(RUNNER.WindowsPlatform.process_info(self.pid))

                handles = [mock.call(self.snapshot)]
                if open_handle:
                    handles.append(mock.call(open_handle))
                self.assertEqual(self.kernel.CloseHandle.call_args_list, handles)


class LockTest(unittest.TestCase):
    """msvcrt.locking: only EACCES or EDEADLOCK is another process's lock;
    any other error is a refusal of the platform, and a blocking wait ends
    by its deadline."""

    def lock_fd(self, error, blocking, limit=None, errno_codes=errno):
        world = WindowsWorld(self)
        fd = os.open(world.token, os.O_RDWR)
        self.addCleanup(os.close, fd)
        globals_to_patch = {"errno": errno_codes}
        if limit is not None:
            globals_to_patch["_WIN_LOCK_BLOCKING_SEC"] = limit
        with world.active(RUNNER.__dict__), mock.patch.dict(RUNNER.__dict__, globals_to_patch):
            world.crt.lock_error = error
            RUNNER.WindowsPlatform.lock_fd(fd, blocking=blocking)

    def test_a_held_lock_is_busy(self):
        for code in (errno.EACCES, getattr(errno, "EDEADLOCK", errno.EDEADLK)):
            with self.subTest(errno=code):
                with self.assertRaises(BlockingIOError):
                    self.lock_fd(OSError(code, "locked"), blocking=False)

    def test_a_deadlock_is_busy_when_the_runtime_names_its_code_differently(self):
        crt_has_edeadlock = types.SimpleNamespace(EACCES=errno.EACCES, EDEADLK=errno.EDEADLK, EDEADLOCK=10001)
        crt_has_only_edeadlk = types.SimpleNamespace(EACCES=errno.EACCES, EDEADLK=errno.EDEADLK)
        for codes, deadlock in ((crt_has_edeadlock, 10001), (crt_has_only_edeadlk, errno.EDEADLK)):
            with self.subTest(deadlock=deadlock):
                with self.assertRaises(BlockingIOError):
                    self.lock_fd(OSError(deadlock, "locked"), blocking=False, errno_codes=codes)

    def test_another_error_is_a_refusal_not_a_lock(self):
        for blocking in (False, True):
            with self.subTest(blocking=blocking):
                with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
                    self.lock_fd(OSError(errno.EIO, "I/O error"), blocking=blocking, limit=0)
                self.assertEqual(ctx.exception.reason, "unreadable")

    def test_a_blocking_wait_ends_by_its_deadline(self):
        with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
            self.lock_fd(OSError(errno.EACCES, "locked"), blocking=True, limit=0.2)
        self.assertEqual(ctx.exception.reason, "lock_timeout")

    def test_the_lock_is_taken(self):
        self.lock_fd(None, blocking=True)

    def runner_lock(self, error):
        world = WindowsWorld(self)
        env = {"LOCALAPPDATA": world.root}
        with world.active(RUNNER.__dict__):
            path = RUNNER.runner_lock_path(world.token, env)
            world.fake.views[path] = private_file_view()
            world.crt.lock_error = error
            lock = RUNNER.WindowsPlatform.acquire_runner_lock(world.token, 0, env)
            try:
                (fd,) = (fd for fd, handle in world.crt.handles.items() if handle.path == path)
                self.assertEqual(lock.path, path)
                self.assertTrue(stat.S_ISREG(os.fstat(fd).st_mode))
            finally:
                lock.release()
            with self.assertRaises(OSError):
                os.fstat(fd)
            return lock

    def test_the_runner_lock_takes_only_a_held_lock_for_busy(self):
        self.assertIsInstance(self.runner_lock(None), RUNNER.WindowsRunnerLock)
        with self.assertRaises(RUNNER.LockBusy):
            self.runner_lock(OSError(errno.EACCES, "locked"))
        with self.assertRaises(RUNNER.PlatformRefusal) as refusal:
            self.runner_lock(OSError(errno.EIO, "I/O error"))
        self.assertEqual(refusal.exception.reason, "unreadable")
        self.assertTrue(refusal.exception.path.endswith(".lock"))

    def test_the_runner_lock_preserves_the_cause_and_path_of_an_open_refusal(self):
        world = WindowsWorld(self)
        env = {"LOCALAPPDATA": world.root}
        with world.active(RUNNER.__dict__):
            path = RUNNER.runner_lock_path(world.token, env)
            with mock.patch.object(RUNNER, "msvcrt", None):
                with self.assertRaises(RUNNER.PlatformRefusal) as unavailable:
                    RUNNER.WindowsPlatform.acquire_runner_lock(world.token, 0, env)
            self.assertEqual((unavailable.exception.reason, unavailable.exception.path), ("unsupported", path))

            open_file = os.open

            def refuse_lock(candidate, *args, **kwargs):
                if candidate == path:
                    raise PermissionError(errno.EACCES, "open refused", candidate)
                return open_file(candidate, *args, **kwargs)

            with mock.patch.object(os, "open", side_effect=refuse_lock):
                with self.assertRaises(RUNNER.PlatformRefusal) as refused:
                    RUNNER.WindowsPlatform.acquire_runner_lock(world.token, 0, env)
            self.assertEqual((refused.exception.reason, refused.exception.path), ("unreadable", path))

            world.fake.fail_view.add(path)
            with self.assertRaises(RUNNER.PlatformRefusal) as inspection:
                RUNNER.WindowsPlatform.acquire_runner_lock(world.token, 0, env)
            self.assertEqual((inspection.exception.reason, inspection.exception.path), ("unreadable", path))

    def test_the_runner_lock_releases_each_busy_descriptor_before_retrying(self):
        world = WindowsWorld(self)
        env = {"LOCALAPPDATA": world.root}
        with world.active(RUNNER.__dict__):
            path = RUNNER.runner_lock_path(world.token, env)
            world.fake.views[path] = private_file_view()
            now = [10.0]
            timeout = 0.25
            deadline = now[0] + timeout
            tried = []

            def lock_byte(fd, mode, length):
                if mode == world.crt.LK_UNLCK:
                    return
                self.assertEqual((mode, length), (world.crt.LK_NBLCK, 1))
                tried.append(fd)
                raise OSError(errno.EACCES, "held by another monitor")

            def sleep(delay):
                self.assertGreater(delay, 0)
                self.assertLessEqual(now[0] + delay, deadline)
                with self.assertRaises(OSError) as closed:
                    os.fstat(tried[-1])
                self.assertEqual(closed.exception.errno, errno.EBADF)
                now[0] += delay

            clock = types.SimpleNamespace(monotonic=lambda: now[0], sleep=sleep)
            with mock.patch.object(RUNNER, "time", clock), mock.patch.object(world.crt, "locking", lock_byte):
                with self.assertRaises(RUNNER.LockBusy) as busy:
                    RUNNER.WindowsPlatform.acquire_runner_lock(world.token, timeout, env)

            self.assertEqual(busy.exception.path, path)
            self.assertEqual(now[0], deadline)
            self.assertGreater(len(tried), 1)
            with self.assertRaises(OSError):
                os.fstat(tried[-1])

    def test_the_runner_lock_checks_the_open_file_before_taking_its_byte(self):
        world = WindowsWorld(self)
        env = {"LOCALAPPDATA": world.root}
        with world.active(RUNNER.__dict__), mock.patch.object(world.crt, "locking") as locking:
            path = RUNNER.runner_lock_path(world.token, env)
            world.fake.views[path] = private_file_view([FOREIGN_READ])
            with self.assertRaises(RUNNER.PlatformRefusal) as refusal:
                RUNNER.WindowsPlatform.acquire_runner_lock(world.token, 0, env)

        self.assertEqual((refusal.exception.reason, refusal.exception.path), ("open_to_others", path))
        locking.assert_not_called()

    def test_a_runner_lock_releases_the_byte_and_closes_its_descriptor_once(self):
        world = WindowsWorld(self)
        fd = os.open(world.token, os.O_RDWR)
        with world.active(RUNNER.__dict__), mock.patch.object(world.crt, "locking") as locking:
            lock = RUNNER.WindowsRunnerLock(world.token, fd)
            lock.release()
            lock.release()
            locking.assert_called_once_with(fd, world.crt.LK_UNLCK, 1)
        with self.assertRaises(OSError):
            os.fstat(fd)
        self.assertTrue(os.path.isfile(world.token))

    def test_file_locks_depend_on_the_windows_runtime(self):
        world = WindowsWorld(self)
        with world.active(RUNNER.__dict__):
            self.assertTrue(RUNNER.WindowsPlatform.has_file_locks())
        with mock.patch.dict(RUNNER.__dict__, {"msvcrt": None}):
            self.assertFalse(RUNNER.WindowsPlatform.has_file_locks())

    def test_stale_cleanup_removes_only_old_lock_files_that_can_be_deleted(self):
        world = WindowsWorld(self)
        path = os.path.join(world.root, "runner.lock")
        with open(path, "wb"):
            pass
        updated = os.stat(path).st_mtime
        clock = types.SimpleNamespace(time=lambda: updated + 20)
        with mock.patch.dict(RUNNER.__dict__, {"time": clock}):
            RUNNER.WindowsPlatform.remove_stale_lock(path, 21)
            self.assertTrue(os.path.exists(path))
            with mock.patch.object(os, "remove", side_effect=PermissionError("still held")):
                RUNNER.WindowsPlatform.remove_stale_lock(path, 20)
            self.assertTrue(os.path.exists(path))
            RUNNER.WindowsPlatform.remove_stale_lock(path, 20)
        self.assertFalse(os.path.exists(path))


class SuccessfulPathsTest(unittest.TestCase):
    """The successful paths of the Windows layer on the fake security
    source and CRT: a private directory with its missing parents, an atomic
    write and the read that follows it. process_info, spawn_detached,
    _run_polled on Windows pipes and the ctypes code of WinSecurity need
    Windows itself: smoke of SC-007."""

    def test_missing_directories_are_made_private_and_checked(self):
        world = WindowsWorld(self)
        target = os.path.join(world.root, "skein-monitor", "locks")
        with world.active(RUNNER.__dict__):
            RUNNER.WindowsPlatform.ensure_private_dir(target)
        self.assertEqual(world.fake.made, [os.path.dirname(target), target])
        self.assertTrue(os.path.isdir(target))

    def test_a_new_private_directory_is_checked_and_an_existing_one_is_refused(self):
        world = WindowsWorld(self)
        target = os.path.join(world.root, "private")
        with world.active(RUNNER.__dict__):
            RUNNER.WindowsPlatform.make_private_dir(target)
            with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
                RUNNER.WindowsPlatform.make_private_dir(target)
        self.assertEqual((ctx.exception.reason, ctx.exception.path), ("exists", target))
        self.assertEqual(world.fake.made, [target])
        self.assertEqual([handle.path for handle in world.fake.closed], [target])

    def test_a_missing_volume_refuses_creation_when_its_owner_cannot_be_read(self):
        world = WindowsWorld(self)
        root = os.path.abspath(os.sep)
        target = os.path.join(world.root, "missing")
        world.fake.fail_view.add(root)
        missing = OSError(3, "volume is missing")
        with world.active(RUNNER.__dict__), mock.patch.object(os.path, "lexists", return_value=False), \
                mock.patch.object(world.fake, "make_private_dir", side_effect=missing):
            with self.assertRaises(RUNNER.DirectoryCreateRefusal) as ctx:
                RUNNER.WindowsPlatform.ensure_private_dir(target)
        refusal = ctx.exception
        self.assertEqual((refusal.reason, refusal.path, refusal.parent, refusal.owner),
                         ("create_failed", root, root, None))
        self.assertEqual(refusal.error.errno, 3)
        self.assertEqual(world.fake.open_handles(), [])

    def test_a_new_directory_is_refused_when_the_system_cannot_create_it(self):
        world = WindowsWorld(self)
        target = os.path.join(world.root, "private")
        world.fake.views[world.root] = fs.View(owner=fs.ADMINS)
        denied = OSError(5, "creation denied")
        with world.active(RUNNER.__dict__), mock.patch.object(world.fake, "make_private_dir", side_effect=denied):
            with self.assertRaises(RUNNER.DirectoryCreateRefusal) as ctx:
                RUNNER.WindowsPlatform.make_private_dir(target)
        refusal = ctx.exception
        self.assertEqual((refusal.reason, refusal.path, refusal.parent, refusal.owner),
                         ("create_failed", target, world.root, fs.ADMINS))
        self.assertEqual(refusal.error.errno, 5)
        self.assertFalse(os.path.exists(target))

    def test_an_open_file_is_checked_by_its_handle(self):
        world = WindowsWorld(self)
        fd = os.open(world.token, os.O_RDONLY)
        self.addCleanup(os.close, fd)
        with world.active(RUNNER.__dict__):
            self.assertIsNone(RUNNER.WindowsPlatform.open_file_refusal(fd, world.token))
            world.fake.views[world.token] = private_file_view([FOREIGN_READ])
            self.assertEqual(RUNNER.WindowsPlatform.open_file_refusal(fd, world.token), "open_to_others")

    def test_a_large_own_file_returns_all_bytes_without_text_translation(self):
        world = WindowsWorld(self)
        contents = b"\r\n\x1a" * 24000
        with open(world.token, "wb") as saved:
            saved.write(contents)

        with world.active(RUNNER.__dict__), mock.patch.object(os, "O_BINARY", 0x8000, create=True):
            open_descriptor = world.crt.open_osfhandle

            def require_binary(handle, flags):
                if not flags & os.O_BINARY:
                    raise OSError(5, "the file must be opened as bytes")
                return open_descriptor(handle, flags)

            with mock.patch.object(world.crt, "open_osfhandle", side_effect=require_binary):
                self.assertEqual(RUNNER.WindowsPlatform.read_own_file(world.token), contents)
                posix_check = mock.Mock(side_effect=AssertionError("Windows must use the file security descriptor"))
                self.assertEqual(RUNNER.WindowsPlatform.read_checked(world.token, posix_check), contents)

    def test_a_read_error_names_the_file_and_closes_its_descriptor(self):
        world = WindowsWorld(self)
        with world.active(RUNNER.__dict__), mock.patch.object(os, "read", side_effect=OSError(5, "read failed")):
            with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
                RUNNER.WindowsPlatform.read_token(world.token)
        self.assertEqual((ctx.exception.reason, ctx.exception.path), ("unreadable", world.token))
        (fd,) = world.crt.handles
        with self.assertRaises(OSError) as closed:
            os.fstat(fd)
        self.assertEqual(closed.exception.errno, errno.EBADF)

    def test_an_existing_directory_that_is_not_private_is_refused_not_repaired(self):
        world = WindowsWorld(self, dir_view=private_dir_view([FOREIGN_READ]))
        with world.active(RUNNER.__dict__):
            with self.assertRaises(RUNNER.PlatformRefusal) as ctx:
                RUNNER.WindowsPlatform.ensure_private_dir(world.token_dir)
        self.assertEqual(ctx.exception.reason, "open_to_others")
        self.assertEqual(world.fake.made, [])

    def test_access_denied_creating_state_under_local_app_data(self):
        world = WindowsWorld(self)
        parent = os.path.join(world.root, "LocalAppData")
        os.mkdir(parent)
        world.fake.views[parent] = fs.View(owner=fs.ADMINS)
        state = os.path.join(parent, "skein-monitor")
        env = {"LOCALAPPDATA": parent}

        # Only CreateDirectoryW fails. Reading the parent's owner still works.
        denied = OSError(5, "Windows error 5")
        with world.active(RUNNER.__dict__), \
                mock.patch.object(world.fake, "make_private_dir", side_effect=denied):
            with self.assertRaises(RUNNER.JournalUnavailable) as ctx:
                RUNNER.probe_journal_dir(env)
            failure = ctx.exception.refusal
            self.assertEqual((failure.reason, failure.path, failure.parent, failure.owner),
                             ("create_failed", state, parent, fs.ADMINS))
            self.assertEqual(failure.error.errno, 5)
            with self.assertRaises(RUNNER.ConfigInvalid) as ctx:
                RUNNER.check_sandbox(world.token, env)
            self.assertIn(state, ctx.exception.variable)
            self.assertRegex(ctx.exception.detail, r"(?i)\bLOCALAPPDATA\b")
            self.assertIn(fs.ADMINS, ctx.exception.detail)
        self.assertFalse(os.path.exists(state))
        self.assertEqual(world.fake.open_handles(), [])

    def test_an_atomic_write_replaces_the_file_and_leaves_no_temporary_one(self):
        world = WindowsWorld(self)
        path = os.path.join(world.token_dir, "state.json")
        with world.active(RUNNER.__dict__):
            RUNNER.WindowsPlatform.atomic_write(path, b'{"version": 1}')
            world.fake.views[path] = private_file_view()
            self.assertEqual(RUNNER.WindowsPlatform.read_own_file(path), b'{"version": 1}')
            RUNNER.WindowsPlatform.atomic_write(path, b'{"version": 2}')
            self.assertEqual(RUNNER.WindowsPlatform.read_own_file(path), b'{"version": 2}')
        self.assertEqual(sorted(n for n in os.listdir(world.token_dir) if n.startswith(".")), [])

    def test_an_atomic_write_into_a_directory_open_to_others_is_refused(self):
        world = WindowsWorld(self, dir_view=private_dir_view([FOREIGN_READ]))
        path = os.path.join(world.token_dir, "state.json")
        with world.active(RUNNER.__dict__):
            with self.assertRaises(RUNNER.PlatformRefusal):
                RUNNER.WindowsPlatform.atomic_write(path, b"{}")
        self.assertFalse(os.path.exists(path))


class BatchProgramTest(unittest.TestCase):
    """Row #91: a .cmd/.bat program of Windows and the Codex executable."""

    def setUp(self):
        self.root = tempfile.mkdtemp(prefix="skein-win-batch-")
        self.addCleanup(shutil.rmtree, self.root, True)
        self.calls = []
        # Absolute paths of this system: the executor keeps only absolute
        # program paths; the extension decides a batch program.
        self.paseo_cmd = os.path.join(self.root, "npm", "paseo.cmd")
        self.codex_cmd = os.path.join(self.root, "npm", "codex.cmd")
        self.codex_exe = os.path.join(self.root, "vendor", "codex.exe")

    def run_call(self, token_dir, feed, argv, text, env=None, programs=None):
        os.makedirs(token_dir, exist_ok=True)
        token = os.path.join(token_dir, "token")
        executor = RUNNER.ArgvExecutor(token, dict(env or {}), ["skm_secret"], programs)

        def run_program(argv, env, stdin_data, timeout_sec, secrets=()):
            self.calls.append(list(argv))
            return RUNNER.CallResult(0, b"", b"", False, False)

        fake = fs.FakeSecurity()
        with mock.patch.object(os, "name", "nt"), mock.patch.dict(RUNNER.__dict__, {
                "run_program": run_program, "_WIN_SECURITY": [(fake, ME)]}):
            return executor.call({"argv": argv, "feed": feed}, text, 5)

    def test_untrusted_text_never_reaches_the_arguments(self):
        text = 'preview: <<<SKEIN-DATA hi & del "x" %PATH% ^ | Иван SKEIN-DATA>>>'
        with self.assertRaises(RUNNER.ExecutorRefusal):
            self.run_call(os.path.join(self.root, "tok"), "arg", ["paseo", "send", "{text}"], text,
                          programs={"paseo": self.paseo_cmd})
        self.assertEqual(self.calls, [])

    def test_a_cmd_refuses_its_first_unsafe_argument(self):
        with self.assertRaises(RUNNER.ExecutorRefusal) as failure:
            self.run_call(os.path.join(self.root, "tok"), "stdin", ["paseo", "сеанс", "safe"], "body",
                          programs={"paseo": self.paseo_cmd})
        self.assertIsInstance(failure.exception.reason, str)
        self.assertIn("cmd.exe", failure.exception.reason.lower())
        self.assertEqual(self.calls, [])

    def test_a_cmd_refuses_and_removes_a_message_created_at_an_unsafe_path(self):
        path = os.path.join(self.root, "Иван-msg")
        with open(path, "w", encoding="utf-8") as fh:
            fh.write("body")
        rule = RUNNER.re.compile(r"\A[A-Za-z0-9\\/:._-]+\Z")
        with mock.patch.object(RUNNER, "BATCH_SAFE_PATH", rule), \
                mock.patch.object(RUNNER, "batch_message_dir", return_value=self.root), \
                mock.patch.object(RUNNER, "write_message_file", return_value=path):
            with self.assertRaises(RUNNER.ExecutorRefusal) as failure:
                self.run_call(os.path.join(self.root, "tok"), "file", ["paseo", "{textFile}"], "body",
                              programs={"paseo": self.paseo_cmd})
        self.assertIsInstance(failure.exception.reason, str)
        self.assertIn("ascii", failure.exception.reason.lower())
        self.assertFalse(os.path.exists(path))
        self.assertEqual(self.calls, [])

    def test_the_message_path_rule(self):
        ok = ["C:\\Users\\me\\AppData\\Local\\skein-monitor\\messages\\msg-0a1b2c",
              "D:\\a_b.c-d\\msg-1"]
        bad = ["C:\\Users\\Иван\\AppData\\Local\\msg-1", "C:\\Users\\O'Brien\\msg-1",
               "C:\\Program Files\\msg-1", "C:\\a%PATH%\\msg-1", "C:\\a&b\\msg-1"]
        for path in ok:
            self.assertTrue(RUNNER.BATCH_SAFE_PATH.match(path), path)
        for path in bad:
            self.assertFalse(RUNNER.BATCH_SAFE_PATH.match(path), path)

    def test_a_message_file_goes_to_the_first_private_ascii_directory(self):
        # The temporary directories here are POSIX paths: their separator
        # "/" stands for the "\\" of Windows, the rest of the rule is the
        # rule (test_the_message_path_rule).
        rule = RUNNER.re.compile(r"\A[A-Za-z0-9\\/:._-]+\Z")
        ascii_root = os.path.join(self.root, "local")
        os.mkdir(ascii_root)
        unicode_dir = os.path.join(self.root, "Иван", "tok")
        with mock.patch.dict(RUNNER.__dict__, {"BATCH_SAFE_PATH": rule}):
            self.run_call(unicode_dir, "file", ["paseo", "send", "--prompt-file", "{textFile}"], "body & more",
                          env={"LOCALAPPDATA": ascii_root}, programs={"paseo": self.paseo_cmd})
        self.assertEqual(len(self.calls), 1)
        path = self.calls[0][-1]
        self.assertEqual(os.path.dirname(path), os.path.join(ascii_root, "skein-monitor", "messages"))
        # The message file is gone after the call.
        self.assertFalse(os.path.exists(path))

    def test_without_an_ascii_private_directory_the_program_is_not_used(self):
        unicode_root = os.path.join(self.root, "Иван")
        os.mkdir(unicode_root)
        with self.assertRaises(RUNNER.ExecutorRefusal) as failure:
            self.run_call(os.path.join(unicode_root, "tok"), "file",
                          ["paseo", "send", "--prompt-file", "{textFile}"], "body",
                          env={"LOCALAPPDATA": unicode_root}, programs={"paseo": self.paseo_cmd})
        self.assertIsInstance(failure.exception.reason, str)
        self.assertIn("ascii", failure.exception.reason.lower())
        self.assertEqual(self.calls, [])

    def test_a_native_program_takes_the_full_text(self):
        text = 'preview: <<<SKEIN-DATA hi & "x" SKEIN-DATA>>>'
        self.run_call(os.path.join(self.root, "tok"), "arg", ["codex", "queue", "--message", "{text}"], text,
                      programs={"codex": self.codex_exe})
        self.assertEqual(self.calls, [[self.codex_exe, "queue", "--message", text]])

    def test_a_codex_shim_takes_the_id_only_text(self):
        channel = {"executor": {"feed": "arg", "argv": ["codex", "queue", "--message", "{text}"]}}
        with mock.patch.object(os, "name", "nt"):
            self.assertTrue(RUNNER.channel_takes_ids_only(channel, {"codex": self.codex_cmd}, {}))
            self.assertFalse(RUNNER.channel_takes_ids_only(channel, {"codex": self.codex_exe}, {}))
        note = {"id": 12, "type": "comment_added", "entity": {"type": "issue", "id": "sk-1-2"}, "commentId": "c5",
                "actor": {"username": "Иван & co"}, "bodyPreview": "secret body & del", "summary": "x"}
        text, count, _ = RUNNER.ids_only_batch([note])
        self.assertEqual(count, 1)
        for untrusted in ("Иван", "secret body", "&"):
            self.assertNotIn(untrusted, text)
        self.assertNotIn("12", text)
        for value in ("comment_added", "sk-1-2", "c5", "skein_comment_get"):
            self.assertIn(value, text)
        # Through the shim the text passes the argument rule of cmd.exe.
        self.run_call(os.path.join(self.root, "tok"), "arg", ["codex", "queue", "--message", "{text}"], text,
                      programs={"codex": self.codex_cmd})
        self.assertEqual(len(self.calls), 1)

    def test_an_id_outside_its_pattern_has_no_id_only_form(self):
        note = {"id": 12, "type": "comment_added&calc", "entity": {"type": "issue", "id": "sk-1-2"}}
        self.assertEqual(RUNNER.ids_only_batch([note]), (None, 0, False))

    def test_the_agent_codex_executable_is_the_program(self):
        bin_dir = os.path.join(self.root, "vendor")
        os.mkdir(bin_dir)
        exe = os.path.join(bin_dir, "codex.exe")
        with open(exe, "w") as fh:
            fh.write("")
        os.chmod(exe, stat.S_IRWXU)

        class Agent(object):
            executable = exe

        with mock.patch.object(os, "name", "nt"):
            self.assertEqual(RUNNER.channel_program("codex", {"PATH": ""}, Agent()), exe)


class LegacyOnWindowsTest(unittest.TestCase):
    """Row #125: without client, Windows keeps the previous behaviour. A
    token the previous contract accepts (readable by others) is read, and
    the state is written, though the fake source would answer "another
    account" to every Windows check."""

    def test_the_legacy_token_and_state_take_no_windows_check(self):
        root = tempfile.mkdtemp(prefix="skein-win-legacy-")
        self.addCleanup(shutil.rmtree, root, True)
        token = os.path.join(root, "token")
        with open(token, "w") as fh:
            fh.write("skm_" + "B" * 43)
        os.chmod(token, 0o644)
        hostile = fs.View(owner=fs.OTHER, dacl=[FOREIGN_READ, (fs.ALLOW, 0, fs.GENERIC_ALL, fs.EVERYONE)])
        fake = fs.FakeSecurity(views={root: hostile, token: hostile})
        self.assertEqual(RUNNER.LOADER_MODE, "legacy")
        with mock.patch.object(os, "name", "nt"), mock.patch.dict(RUNNER.__dict__, {"_WIN_SECURITY": [(fake, ME)]}):
            fd, value = RUNNER.open_token(token)
            os.close(fd)
            RUNNER.save_cursor(token, {"ts": "t", "id": 3})
        self.assertEqual(value, "skm_" + "B" * 43)
        with open(RUNNER.state_file_path(token)) as fh:
            self.assertEqual(json.load(fh)["cursor"], {"ts": "t", "id": 3})
        # No Windows check ran: the fake was never asked.
        self.assertEqual(fake.opened, [])


if __name__ == "__main__":
    unittest.main()
