"""Fake voice download: it writes a model file named after the voice, as the real download does."""

from pathlib import Path


def download_voice(voice: str, download_dir, *args, **kwargs) -> None:
    folder = Path(download_dir)
    (folder / f"{voice}.onnx").write_text(voice)
    (folder / f"{voice}.onnx.json").write_text("{}")
