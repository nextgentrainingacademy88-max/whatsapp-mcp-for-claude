"""Transcribe a voice note or a video's sound that someone sent on WhatsApp.

Run ONLY as a child process (`python -I transcriber.py <path> <max_seconds> <model_dir>`): the files come
from strangers and Whisper is heavy, so the parent (media_tools.transcribe_media) runs one at a time
with a wall clock timeout, and here the process lowers its own priority and caps its CPU time and memory
before decoding anything. Free and local: faster-whisper with the "small" model (int8, 2 threads), no
cloud API.

Prints one JSON object on stdout:

    {"kind": "transcript|no_speech|too_long|no_audio|error", "language": str, "language_probability":
     float, "duration_seconds": float, "text": str, "note": str}
"""

from __future__ import annotations

import json
import os
import sys

THREADS = 2
MEMORY_LIMIT = 3 * 1024 * 1024 * 1024  # virtual memory cap; the model needs about 1 GB resident
CPU_LIMIT_SECONDS = 900


def _limit_self() -> None:
    try:
        os.nice(10)  # keep the computer responsive while Whisper runs
    except (AttributeError, OSError):
        pass
    if sys.platform == "win32":  # no os.nice on Windows: lower the priority class instead
        try:
            import ctypes

            kernel32 = ctypes.windll.kernel32  # type: ignore[attr-defined]
            kernel32.SetPriorityClass(kernel32.GetCurrentProcess(), 0x4000)  # BELOW_NORMAL_PRIORITY_CLASS
        except Exception:
            pass
    try:
        import resource

        resource.setrlimit(resource.RLIMIT_AS, (MEMORY_LIMIT, MEMORY_LIMIT))
        resource.setrlimit(resource.RLIMIT_CPU, (CPU_LIMIT_SECONDS, CPU_LIMIT_SECONDS))
        resource.setrlimit(resource.RLIMIT_FSIZE, (0, 0))  # never write files
    except (ImportError, ValueError, OSError):
        pass  # Windows has no `resource` module: the parent's timeout still applies


def _clock(seconds: float) -> str:
    s = int(seconds)
    return f"{s // 60}:{s % 60:02d}"


def audio_seconds(path: str) -> float | None:
    """Length of the first audio stream, from the container, without decoding it."""
    import av

    with av.open(path) as container:
        streams = [s for s in container.streams if s.type == "audio"]
        if not streams:
            return None
        stream = streams[0]
        if stream.duration is not None and stream.time_base is not None:
            return float(stream.duration * stream.time_base)
        if container.duration is not None:
            return container.duration / 1_000_000
        return 0.0


def transcribe(path: str, max_seconds: float, model_dir: str) -> dict:
    seconds = audio_seconds(path)
    if seconds is None:
        return {"kind": "no_audio", "text": "", "note": "this file has no sound to transcribe"}
    if seconds > max_seconds:
        return {"kind": "too_long", "text": "", "duration_seconds": round(seconds, 1),
                "note": f"longer than {int(max_seconds // 60)} minutes: not transcribed"}

    from faster_whisper import WhisperModel

    model = WhisperModel(model_dir, device="cpu", compute_type="int8", cpu_threads=THREADS,
                         num_workers=1, local_files_only=True)
    segments, info = model.transcribe(path, beam_size=5, vad_filter=True, condition_on_previous_text=False)
    lines = [f"[{_clock(seg.start)}] {seg.text.strip()}" for seg in segments if seg.text.strip()]
    result = {"language": info.language, "language_probability": round(info.language_probability, 2),
              "duration_seconds": round(info.duration, 1)}
    if not lines:
        return {**result, "kind": "no_speech", "text": "", "note": "no speech found"}
    note = "" if info.language_probability >= 0.6 else "language unsure: words may be off"
    return {**result, "kind": "transcript", "text": "\n".join(lines), "note": note}


def emit(result: dict) -> None:
    """Write the result as pure-ASCII JSON, as UTF-8 bytes. A Windows console pipe defaults to cp1252, which
    cannot encode most non-Latin text, so never rely on the text-mode stdout encoding."""
    sys.stdout.buffer.write(json.dumps(result).encode("utf-8"))
    sys.stdout.buffer.flush()


def main(argv: list[str]) -> int:
    _limit_self()
    path, max_seconds, model_dir = argv[1], float(argv[2]), argv[3]
    try:
        result = transcribe(path, max_seconds, model_dir)
    except Exception as exc:  # a broken or hostile file: report the kind of failure, never a traceback
        result = {"kind": "error", "text": "", "note": f"could not transcribe this file ({type(exc).__name__})"}
    emit(result)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
