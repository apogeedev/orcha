"""Run these offline regressions with python3 tests/test_claude_kickoff_transcript.py."""

import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


SCANNER = Path(__file__).resolve().parent / "lib" / "claude_kickoff_transcript.py"
PROMPT = "\n  generic first line\t\n\nsecond line with café & <tag>  \r\n"


def pasted(text, closing_id="a1b2"):
    return f'\n\n<pasted_content id="a1b2">\n{text}\n</pasted_content id="{closing_id}">\n'


def text_block(text):
    return {"type": "text", "text": text}


class KickoffTranscriptTest(unittest.TestCase):
    def check_scan(self, user_contents, counts, expected=PROMPT):
        total, exact, empty = counts
        ok = total == exact == 1 and empty == 0
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            prompt = path / "prompt.txt"
            prompt.write_bytes(expected.encode("utf-8"))
            transcript = path / "transcript.jsonl"
            if user_contents is not None:
                with transcript.open("w", encoding="utf-8") as output:
                    for content in user_contents:
                        event = {"type": "user", "message": {"content": content}}
                        output.write(json.dumps(event) + "\n")
                    output.write(json.dumps({
                        "type": "assistant", "message": {"content": expected},
                    }) + "\n")
            result = subprocess.run(
                [sys.executable, str(SCANNER), str(transcript), str(prompt), "0", "0"],
                capture_output=True, text=True, check=False,
            )
        self.assertEqual(result.returncode, 0 if ok else 1, result.stderr)
        self.assertEqual(json.loads(result.stdout), {
            "ok": ok, "total_user_turns": total, "exact_matches": exact, "empty_turns": empty,
        })

    def test_plain_and_enveloped_turns(self):
        self.check_scan(["short prompt"], (1, 1, 0), expected="short prompt")
        for content in (PROMPT, pasted(PROMPT), [text_block(pasted(PROMPT))]):
            with self.subTest(content=content):
                self.check_scan([content], (1, 1, 0))
        self.check_scan([[text_block(line) for line in PROMPT.split("\n")]], (1, 1, 0))

    def test_changed_text_and_invalid_envelopes(self):
        for content in (
            PROMPT.strip(),
            pasted(PROMPT.strip()),
            pasted(PROMPT.replace("\n\n", "\n")),
            pasted(PROMPT.replace("\r\n", "\n")),
            pasted(PROMPT, closing_id="ffff"),
            pasted(PROMPT) + "extra text",
        ):
            with self.subTest(content=content):
                self.check_scan([content], (1, 0, 0))

    def test_missing_duplicate_split_and_empty_turns(self):
        cases = (
            (None, (0, 0, 0)),
            ([], (0, 0, 0)),
            ([PROMPT, pasted(PROMPT)], (2, 2, 0)),
            ([pasted(PROMPT[:20]), PROMPT[20:]], (2, 0, 0)),
            ([pasted(PROMPT), "extra turn"], (2, 1, 0)),
            ([pasted(PROMPT), ""], (2, 1, 1)),
            ([PROMPT, pasted(" \t")], (2, 1, 1)),
        )
        for contents, counts in cases:
            with self.subTest(contents=contents):
                self.check_scan(contents, counts)


if __name__ == "__main__":
    unittest.main()
