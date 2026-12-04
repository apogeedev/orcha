#!/usr/bin/env python3
"""Assert that a revised prompt reached codex as one fresh Plan-mode user turn.

Usage: codex_revised_turn.py <sessions-root> <cwd> <prompt> <label> <first-label>

<label> occurs only in the revised prompt and <first-label> only in the first.
Exits 0 when the single rollout for <cwd> holds exactly one user message naming
<label>, byte-for-byte equal to <prompt>, inside a turn that has its own open
task_started(plan) and did not also carry the first prompt.
"""

import glob
import json
import os
import sys


def rollouts_for(root, cwd):
    found = []
    for path in glob.glob(os.path.join(root, "*", "*", "*", "rollout-*.jsonl")):
        try:
            with open(path, encoding="utf-8", errors="ignore") as f:
                meta = json.loads(f.readline())
        except (OSError, ValueError):
            continue
        if meta.get("type") == "session_meta" and meta.get("payload", {}).get("cwd") == cwd:
            found.append(path)
    return found


def check(root, cwd, prompt, label, first_label):
    """Return None on success, else the reason the assertion failed."""
    rollouts = rollouts_for(root, cwd)
    if len(rollouts) != 1:
        return "want exactly one rollout for %s, got %d: %s" % (cwd, len(rollouts), rollouts)

    # task is the currently open task, or None between tasks.
    task, turns = None, []
    with open(rollouts[0], encoding="utf-8") as f:
        for raw in f:
            try:
                top = json.loads(raw)
            except ValueError:
                continue
            kind, payload = top.get("type"), top.get("payload", {})
            if kind == "event_msg":
                if payload.get("type") == "task_started":
                    task = {"mode": payload.get("collaboration_mode_kind"), "first": False}
                elif payload.get("type") in ("task_complete", "turn_aborted"):
                    task = None
            if kind != "response_item" or payload.get("type") != "message" or payload.get("role") != "user":
                continue
            text = "\n".join(c.get("text", "") for c in payload.get("content", []) if isinstance(c, dict))
            if first_label in text and task is not None:
                task["first"] = True
            # The label also catches a split or partially delivered copy.
            if label in text:
                turns.append((text, task))

    if len(turns) != 1:
        return "want exactly one user turn containing %s, got %d: %r" % (label, len(turns), [t for t, _ in turns])
    text, task = turns[0]
    if text != prompt:
        return "revised user turn differs from the sent prompt: %r" % text
    if task is None:
        return "revised user message has no task_started of its own"
    if task["first"]:
        return "revised user message was steered into the first prompt's task"
    if task["mode"] != "plan":
        return "revised user turn ran in collaboration mode %r, want 'plan'" % task["mode"]
    return None


if __name__ == "__main__":
    sys.exit(check(*sys.argv[1:]))
