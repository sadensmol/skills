# /// script
# requires-python = ">=3.11"
# dependencies = ["piper-tts==1.9.0"]
# ///
"""Write the speech of the text on stdin to a WAV file: the speak command of the autopilot voice settings.

Usage: echo "text" | uv run --script speak.py <out.wav> [--voice en_US-lessac-medium]

The Piper voice downloads into the user cache on first use.
"""

import argparse
import os
import sys
import wave
from pathlib import Path

from piper_tts import PiperVoice
from piper_tts.download_voices import download_voice


def voice_dir() -> Path:
    cache = os.environ.get("XDG_CACHE_HOME") or str(Path.home() / ".cache")
    return Path(cache) / "autopilot-voice" / "piper"


def main() -> int:
    parser = argparse.ArgumentParser(description="Write the speech of the text on stdin to a WAV file.")
    parser.add_argument("out", type=Path)
    parser.add_argument("--voice", default="en_US-lessac-medium", help="Piper voice name")
    args = parser.parse_args()
    text = sys.stdin.read().strip()
    if not text:
        print("the text on stdin is empty", file=sys.stderr)
        return 1
    folder = voice_dir()
    model = folder / f"{args.voice}.onnx"
    if not model.is_file():
        folder.mkdir(parents=True, exist_ok=True)
        download_voice(args.voice, folder)
    voice = PiperVoice.load(model)
    with wave.open(str(args.out), "wb") as wav:
        voice.synthesize_wav(text, wav)
    return 0


if __name__ == "__main__":
    sys.exit(main())
