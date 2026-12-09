# /// script
# requires-python = ">=3.11"
# dependencies = ["piper-tts==1.9.0"]
# ///
"""Write the speech of the text on stdin to a WAV file: the speak command of the autopilot voice settings.

Usage: echo "text" | uv run --script speak.py <out.wav> [--voice <piper voice>]

Without --voice the voice follows the language of the text: a text mostly in Cyrillic letters gets a Russian voice,
any other text an English one. The Piper voice downloads into the user cache on first use.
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


ENGLISH_VOICE = "en_US-lessac-medium"
RUSSIAN_VOICE = "ru_RU-irina-medium"


def voice_for(text: str) -> str:
    """The Piper voice of the text's language: Russian when most of its letters are Cyrillic, else English."""
    letters = [c for c in text if c.isalpha()]
    cyrillic = sum(1 for c in letters if "\u0400" <= c <= "\u04ff")
    return RUSSIAN_VOICE if letters and cyrillic * 2 > len(letters) else ENGLISH_VOICE


def main() -> int:
    parser = argparse.ArgumentParser(description="Write the speech of the text on stdin to a WAV file.")
    parser.add_argument("out", type=Path)
    parser.add_argument("--voice", help="Piper voice name; by default the voice of the text's language")
    args = parser.parse_args()
    text = sys.stdin.read().strip()
    if not text:
        print("the text on stdin is empty", file=sys.stderr)
        return 1
    name = args.voice or voice_for(text)
    folder = voice_dir()
    model = folder / f"{name}.onnx"
    if not model.is_file():
        folder.mkdir(parents=True, exist_ok=True)
        download_voice(name, folder)
    voice = PiperVoice.load(model)
    with wave.open(str(args.out), "wb") as wav:
        voice.synthesize_wav(text, wav)
    return 0


if __name__ == "__main__":
    sys.exit(main())
