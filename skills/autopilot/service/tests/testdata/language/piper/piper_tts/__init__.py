"""Fake Piper for the tests of speak.py: the WAV it writes holds the name of the voice that spoke."""

import wave
from pathlib import Path


class PiperVoice:
    def __init__(self, name: str) -> None:
        self.name = name

    @staticmethod
    def load(model_path, *args, **kwargs) -> "PiperVoice":
        path = Path(model_path)
        if not path.is_file():
            raise FileNotFoundError(f"no voice model at {path}")
        return PiperVoice(path.name.removesuffix(".onnx"))

    def synthesize_wav(self, text: str, wav_file: wave.Wave_write, *args, **kwargs) -> None:
        wav_file.setnchannels(1)
        wav_file.setsampwidth(2)
        wav_file.setframerate(22050)
        data = f"voice={self.name};".encode()
        if len(data) % 2:
            data += b" "
        wav_file.writeframes(data)
