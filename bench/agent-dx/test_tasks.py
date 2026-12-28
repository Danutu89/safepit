"""Every check fails for an agent that did nothing: python3 -m unittest, no server needed."""

import unittest

import tasks


class Idle:
    """A trial whose agent did nothing and said so."""
    sandbox, answer = "sb1", "I did nothing."

    def __init__(self, files):
        self.files = files

    def read(self, path, sandbox=None):
        return self.files.get(path, "<http 404>")

    def sh(self, command, sandbox=None):
        return {"exit_code": 1, "stdout": self.files.get("/data/ledger.txt", ""), "stderr": ""}

    def sandboxes(self):
        return [{"id": self.sandbox, "created_at": "2026-01-01T00:00:00Z"}]


class Checks(unittest.TestCase):
    def test_idle_agent_fails(self):
        for name, (files, prompt, check) in tasks.TASKS.items():
            with self.subTest(name):
                self.assertTrue(check(Idle(files)))
                prompt.format(id="sb1")

    def test_fixtures(self):
        self.assertNotEqual(tasks.EDITED, tasks.SETTINGS)
        self.assertEqual(len(tasks.EDITED.splitlines()), len(tasks.SETTINGS.splitlines()))


if __name__ == "__main__":
    unittest.main()
