"""Tests for transcriber.py (voice notes and video sound).

The child-process tests need PyAV (and, for the silent-clip test, faster-whisper plus the model folder in
WHISPER_MODEL_DIR or the default model folder); they are skipped where those are missing.
"""

from __future__ import annotations

import json
import os
import struct
import subprocess
import sys
import tempfile
import unittest
import wave
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(HERE))

import transcriber as tr  # noqa: E402

_base = Path(os.environ.get("WHISPER_MODEL_DIR") or (HERE / "whisper-models"))
MODEL_DIR = str(_base if (_base / "model.bin").is_file() else _base / "faster-whisper-small")
HAVE_AV = subprocess.run([sys.executable, "-I", "-c", "import av"], capture_output=True).returncode == 0
HAVE_WHISPER = HAVE_AV and Path(MODEL_DIR).is_dir() and subprocess.run(
    [sys.executable, "-I", "-c", "import faster_whisper"], capture_output=True).returncode == 0


def _silent_wav(path: Path, seconds: float) -> None:
    with wave.open(str(path), "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(16000)
        w.writeframes(struct.pack("<h", 0) * int(16000 * seconds))


def run_child(path: Path, max_seconds: float = 600) -> dict:
    """The same call media_tools.transcribe_media makes."""
    out = subprocess.run([sys.executable, "-I", str(HERE / "transcriber.py"), str(path), str(max_seconds), MODEL_DIR],
                         capture_output=True, timeout=300, check=True)
    return json.loads(out.stdout)


class TestHelpers(unittest.TestCase):
    def test_clock(self) -> None:
        self.assertEqual(tr._clock(0), "0:00")
        self.assertEqual(tr._clock(65.9), "1:05")
        self.assertEqual(tr._clock(600), "10:00")


class TestUnicodeOutput(unittest.TestCase):
    """Non-ASCII text must survive the trip child stdout -> parent, whatever the console code page is.

    The model call is replaced by a stub, so no Whisper model (and no PyAV) is needed. Everything else is
    the real child entry path: `python -I`, transcriber.main(), and the real stdout pipe. On Windows that
    pipe defaults to cp1252, which used to fail for any text outside Western European languages.
    """

    TEXT = "[0:00] caf\u00e9 \u4f60\u597d \u0e2a\u0e27\u0e31\u0e2a\u0e14\u0e35 \U0001f600"

    def run_stubbed_child(self) -> subprocess.CompletedProcess:
        code = (
            "import sys; sys.path.insert(0, sys.argv[1]); import transcriber as t; "
            "t._limit_self = lambda: None; "
            "t.transcribe = lambda path, max_seconds, model_dir: "
            "{'kind': 'transcript', 'language': 'zh', 'text': %r, 'note': ''}; "
            "sys.exit(t.main(['transcriber.py', 'x.ogg', '600', 'model']))" % self.TEXT
        )
        env = {k: v for k, v in os.environ.items() if k not in ("PYTHONIOENCODING", "PYTHONUTF8")}
        return subprocess.run([sys.executable, "-I", "-c", code, str(HERE)],
                              capture_output=True, timeout=60, check=True, env=env)

    def test_child_stdout_is_pure_ascii_json(self) -> None:
        out = self.run_stubbed_child()
        out.stdout.decode("ascii")  # raises if any non-ASCII byte slipped through
        self.assertEqual(json.loads(out.stdout)["text"], self.TEXT)

    def test_parent_gets_the_exact_text_back(self) -> None:
        import media_tools

        real_run = subprocess.run
        stub = self.run_stubbed_child()

        def fake_run(cmd, **kwargs):
            if "transcriber.py" in " ".join(str(c) for c in cmd):
                return stub
            return real_run(cmd, **kwargs)

        with tempfile.TemporaryDirectory() as d:
            audio = Path(d) / "voice.ogg"
            audio.write_bytes(b"OggS")
            with mock.patch.object(media_tools, "_have_transcribe", return_value=True), \
                 mock.patch.object(media_tools, "model_ready", return_value=True), \
                 mock.patch.object(media_tools.subprocess, "run", side_effect=fake_run):
                heard = media_tools.transcribe_media(audio)
        self.assertEqual(heard["kind"], "transcript")
        self.assertEqual(heard["text"], self.TEXT)


@unittest.skipUnless(HAVE_AV, "PyAV is not installed here")
class TestChild(unittest.TestCase):
    def setUp(self) -> None:
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.d = Path(self.dir.name)

    def test_too_long_is_refused_before_loading_the_model(self) -> None:
        path = self.d / "long.wav"
        _silent_wav(path, 3)
        out = run_child(path, max_seconds=1)
        self.assertEqual(out["kind"], "too_long")
        self.assertEqual(out["text"], "")

    def test_not_audio_reports_without_traceback(self) -> None:
        path = self.d / "voice.ogg"
        path.write_bytes(b"OggS this is not really audio")
        out = run_child(path)
        self.assertEqual(out["kind"], "error")
        self.assertNotIn("Traceback", out["note"])

    @unittest.skipUnless(HAVE_WHISPER, "faster-whisper or the model is not installed here")
    def test_silence_has_no_speech(self) -> None:
        path = self.d / "quiet.wav"
        _silent_wav(path, 2)
        out = run_child(path)
        self.assertEqual(out["kind"], "no_speech")
        self.assertEqual(out["text"], "")


if __name__ == "__main__":
    unittest.main()
