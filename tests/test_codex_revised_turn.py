#!/usr/bin/env python3
"""Fixture tests for tests/lib/codex_revised_turn.py (no codex needed).

Run: python3 tests/test_codex_revised_turn.py
"""

import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "lib"))
from codex_revised_turn import check  # noqa: E402

CWD = "/example/project"
FIRST = "Plan card label-one."
REVISED = "Plan this instead:\n- title: label-two"


def started(mode="plan"):
    return {"type": "event_msg", "payload": {"type": "task_started", "collaboration_mode_kind": mode}}


def ended(kind="task_complete"):
    return {"type": "event_msg", "payload": {"type": kind}}


def user(text):
    return {"type": "response_item", "payload": {
        "type": "message", "role": "user", "content": [{"type": "input_text", "text": text}]}}


FIRST_TASK = [started(), user(FIRST), ended()]


class CheckTest(unittest.TestCase):
    def run_check(self, records):
        with tempfile.TemporaryDirectory() as root:
            day = os.path.join(root, "2026", "01", "01")
            os.makedirs(day)
            with open(os.path.join(day, "rollout-x.jsonl"), "w", encoding="utf-8") as f:
                for r in [{"type": "session_meta", "payload": {"cwd": CWD}}] + records:
                    f.write(json.dumps(r) + "\n")
            return check(root, CWD, REVISED, "label-two", "label-one")

    def test_accepts_fresh_plan_turn(self):
        self.assertIsNone(self.run_check(FIRST_TASK + [started(), user(REVISED), ended()]))

    def test_rejects(self):
        cases = {
            "no second task_started": FIRST_TASK + [user(REVISED)],
            "after aborted task": [started(), user(FIRST), ended("turn_aborted"), user(REVISED)],
            "steered into first task": [started(), user(FIRST), user(REVISED), ended()],
            "default mode": FIRST_TASK + [started("default"), user(REVISED)],
            "duplicate": FIRST_TASK + [started(), user(REVISED), user(REVISED)],
            "missing": FIRST_TASK,
            "altered": FIRST_TASK + [started(), user(REVISED.replace("\n", " "))],
            "leading whitespace": FIRST_TASK + [started(), user(" " + REVISED)],
            "trailing newline": FIRST_TASK + [started(), user(REVISED + "\n")],
        }
        for name, records in cases.items():
            with self.subTest(name):
                self.assertIsNotNone(self.run_check(records))


if __name__ == "__main__":
    unittest.main()
