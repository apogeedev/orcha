"""Score the Claude user turns for the plan-mode kickoff smoke test."""

import json
import re
import sys
import time


# Claude Code 2.1.336 writes folded pastes in this envelope. Match the whole
# turn and remove only the wrapper and its delimiter newlines.
PASTE_ENVELOPE = re.compile(
    r'\s*<pasted_content id="(?P<id>[^\s"<>]+)">\n'
    r'(?P<prompt>.*)\n</pasted_content id="(?P=id)">\s*',
    re.DOTALL,
)


def event_text(event):
    content = event.get("message", {}).get("content", "")
    if isinstance(content, list):
        content = "\n".join(
            block.get("text", "") for block in content
            if isinstance(block, dict) and block.get("type") == "text"
        )
    if not isinstance(content, str):
        return ""
    envelope = PASTE_ENVELOPE.fullmatch(content)
    return envelope["prompt"] if envelope else content


def user_turns(path):
    turns = []
    try:
        with open(path, "rb") as transcript:
            for line in transcript:
                try:
                    event = json.loads(line)
                except ValueError:
                    # Claude may still be appending the last row.
                    continue
                if event.get("type") == "user":
                    turns.append(event_text(event))
    except OSError:
        return None
    return turns


def scan(path, expected, timeout, settle):
    stable_since = time.monotonic()
    deadline = stable_since + timeout
    last_count = 0
    turns = []
    while True:
        current = user_turns(path)
        now = time.monotonic()
        if current is not None:
            turns = current
            matches = turns.count(expected)
            if matches != last_count:
                last_count = matches
                stable_since = now
            if matches and now - stable_since >= settle:
                break
        if now >= deadline:
            break
        time.sleep(min(0.5, deadline - now))

    exact = turns.count(expected)
    empty = sum(not turn.strip() for turn in turns)
    return {
        "ok": len(turns) == exact == 1 and empty == 0,
        "total_user_turns": len(turns),
        "exact_matches": exact,
        "empty_turns": empty,
    }


if __name__ == "__main__":
    transcript_path, prompt_path, timeout, settle = sys.argv[1:]
    with open(prompt_path, encoding="utf-8", newline="") as prompt_file:
        expected = prompt_file.read()
    result = scan(transcript_path, expected, float(timeout), float(settle))
    print(json.dumps(result))
    sys.exit(0 if result["ok"] else 1)
