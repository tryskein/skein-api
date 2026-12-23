#!/usr/bin/env python3
"""The instruction of every stdout method names the end of the token
(sk-1265, matrix row 97).

The agent of a stdout method acts by the `instruction` of its preflight
line. The methods are those of the registry the server embeds; for each the
real preflight runs in an environment that makes it choose that method. A
method without such an environment here, or one the preflight does not
choose, fails the test.

Run on its own: python3 internal/handler/assets/runner_tests/expiry_instructions_test.py
Standard library of Python 3.6 only.
"""

import json
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import harness  # noqa: E402
import preflight_matrix_test as pm  # noqa: E402

STREAM, EXIT = "stream", "exit-on-event"
NAMED = ("token_expiring", "runner_mismatch", "token_file_missing", "token_file_insecure", "token_expired",
         "visibility_lost", "root_closed")
QWEN = ["node", "/usr/bin/qwen"]
GEMINI_SETTINGS = {"experimental": {"modelSteering": True},
                   "tools": {"shell": {"backgroundCompletionBehavior": "inject"}}}

# (agent, method): the name of the agent process, its arguments, the
# variables of its environment.
CHOSEN_BY = {
    ("claude", STREAM): ("claude", None, {}),
    ("grok", STREAM): ("grok", None, {}),
    ("kimi", EXIT): ("kimi", None, {}),
    ("codebuddy", STREAM): ("codebuddy", None, {}),
    ("codebuddy", EXIT): ("codebuddy", None, {"CODEBUDDY_MONITOR_ENABLED": "false"}),
    ("omp", STREAM): ("omp", None, {}),
    ("xum", STREAM): ("xum", None, {}),
    ("qwen-code", STREAM): ("node", QWEN, {}),
    ("qwen-code", EXIT): ("node", QWEN, {"QWEN_CODE_SIMPLE": "1"}),
    ("hermes", STREAM): ("hermes", None, {"HERMES_SESSION_ID": "20260102_030405_a1b2c3"}),
    ("gemini", EXIT): ("gemini", None, {}),
    ("openclaude", EXIT): ("openclaude", None, {}),
    ("zcode", EXIT): ("zcode", None, {}),
    ("dsh", EXIT): ("dsh", None, {}),
    ("cursor", EXIT): ("agent", None, {}),
    ("antigravity", EXIT): ("agy", None, {}),
    ("command-code", EXIT): ("command-code", None, {}),
    ("copilot", EXIT): ("copilot", None, {}),
    ("droid", EXIT): ("droid", None, {}),
    ("opencode", EXIT): ("opencode", None, {}),
}


def stdout_methods():
    with open(harness.REGISTRY_JSON, encoding="utf-8") as fh:
        agents = json.load(fh)["agents"]
    return [(a["id"], m["kind"]) for a in agents for m in a.get("methods") or [] if m["kind"] in (STREAM, EXIT)]


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX preflight")
class InstructionTest(unittest.TestCase):

    def test_every_stdout_method_names_the_end_of_the_token(self):
        methods = stdout_methods()
        self.assertTrue(methods)
        for agent, kind in methods:
            with self.subTest(agent=agent, method=kind):
                self.assertIn((agent, kind), CHOSEN_BY, "no environment that makes the preflight choose it")
                name, argv, env = CHOSEN_BY[agent, kind]
                box = pm.Box(self)
                if agent == "gemini":
                    os.mkdir(os.path.join(box.root, ".gemini"))
                    with open(os.path.join(box.root, ".gemini", "settings.json"), "w") as fh:
                        json.dump(GEMINI_SETTINGS, fh)
                line = box.preflight(box.env(agent, **env), [name], agent_argv=argv)
                self.assertNotIsInstance(line, Exception)
                self.assertEqual((line["client"], line["method"], line["channel"]), (agent, kind, "stdout"), line)
                for word in NAMED:
                    self.assertIn(word, line["instruction"])


if __name__ == "__main__":
    unittest.main()
