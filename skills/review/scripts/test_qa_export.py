"""Run with python3 -m unittest discover -s skills/review/scripts."""

import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).with_name("qa-export.py")


class QaExportTests(unittest.TestCase):
    def test_plan_export_shows_only_answered_history_in_both_layouts(self):
        for section, entry, end in (
            ("## Q&A", "###", ""),
            (
                ("## Appendix\n\n### Q&A\n\n<details>\n<summary>Q&A history</summary>"),
                "####",
                "</details>",
            ),
        ):
            with (
                self.subTest(section=section),
                tempfile.TemporaryDirectory() as directory,
            ):
                base = Path(directory)
                plan = base / "PLAN.md"
                plan.write_text(
                    "# Plan\n\n## Open questions\n\n### Q1 — unresolved\n\n"
                    "- question: hidden open question\n- assumed: yes\n\n"
                    f"{section}\n\n{entry} Q2 — answered\n\n"
                    "- question: answered question\n- answer: recorded answer\n\n"
                    "```markdown\n## preserved example heading\n```\n\n"
                    f"{end}\n\n## Other content\n\nnot part of the answer\n",
                    encoding="utf-8",
                )
                entries = base / "entries.json"
                entries.write_text(json.dumps({"entries": []}), encoding="utf-8")
                out = base / "review.html"
                result = subprocess.run(
                    [
                        sys.executable,
                        str(SCRIPT),
                        "render",
                        "--entries",
                        str(entries),
                        "--out",
                        str(out),
                        "--theme",
                        "dark",
                        "--partial",
                        "test snapshot",
                        "--log",
                        str(plan),
                    ],
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                page = out.read_text(encoding="utf-8")
                self.assertIn("recorded answer", page)
                self.assertIn("preserved example heading", page)
                self.assertNotIn("hidden open question", page)
                self.assertNotIn("not part of the answer", page)
                self.assertNotIn("&lt;/details&gt;", page)
                self.assertIn("1 logged", result.stdout)

    def test_standalone_log_wins_over_its_appendix_copy(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            log = base / ".task-qa.md"
            log.write_text(
                "### Q2 — answered\n\n- answer: source log answer\n", encoding="utf-8"
            )
            plan = base / "PLAN.md"
            plan.write_text(
                "# Plan\n\n## Appendix\n\n### Q&A\n\n"
                "<details>\n<summary>Q&A history</summary>\n\n"
                "#### Q2 — answered\n\n- answer: stale copy\n\n</details>\n",
                encoding="utf-8",
            )
            entries = base / "entries.json"
            entries.write_text(json.dumps({"entries": []}), encoding="utf-8")
            out = base / "review.html"
            result = subprocess.run(
                [
                    sys.executable,
                    str(SCRIPT),
                    "render",
                    "--entries",
                    str(entries),
                    "--out",
                    str(out),
                    "--theme",
                    "dark",
                    "--partial",
                    "test snapshot",
                    "--log",
                    str(log),
                    "--log",
                    str(plan),
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            page = out.read_text(encoding="utf-8")
            self.assertIn("source log answer", page)
            self.assertNotIn("stale copy", page)
            self.assertIn("1 logged", result.stdout)


if __name__ == "__main__":
    unittest.main()
