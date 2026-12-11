# /// script
# requires-python = ">=3.11"
# dependencies = ["faster-whisper==1.2.1", "av==15.1.0"]
# ///
"""Print the text of an audio file: the transcribe command of the autopilot voice settings.

Usage: uv run --script transcribe.py <audio file> [--model small]

The language is detected. Whisper runs on the CPU with int8 weights; its model downloads into the user cache on
first use. WebM and MP4 clips need no ffmpeg: faster-whisper decodes them with its bundled audio library.
"""

import argparse
import sys
from pathlib import Path

from faster_whisper import WhisperModel


def main() -> int:
    parser = argparse.ArgumentParser(description="Print the text of an audio file.")
    parser.add_argument("audio", type=Path)
    parser.add_argument("--model", default="small", help="Whisper model name or folder")
    args = parser.parse_args()
    if not args.audio.is_file():
        print(f"audio file {args.audio} is missing", file=sys.stderr)
        return 1
    model = WhisperModel(args.model, device="cpu", compute_type="int8")
    # no silence filter: it drops quiet sentences of a phone clip
    segments, _ = model.transcribe(str(args.audio))
    print(" ".join(segment.text.strip() for segment in segments).strip())
    return 0


if __name__ == "__main__":
    sys.exit(main())
