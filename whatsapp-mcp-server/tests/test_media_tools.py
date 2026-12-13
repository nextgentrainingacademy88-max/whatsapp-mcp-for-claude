"""Tests for media_tools.py: page ranges, image sniffing and the document child process.

The document test runs the real child process (`python -I doc_reader.py`) with the same call download_media
uses, so it also proves the sandbox fallback works on Windows (no `resource` module there).
"""

from __future__ import annotations

import io
import sys
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(HERE))

import media_tools as mt  # noqa: E402


def _tiny_pdf(text: str) -> bytes:
    stream = f"BT /F1 24 Tf 72 700 Td ({text}) Tj ET".encode()
    objs = [
        b"<< /Type /Catalog /Pages 2 0 R >>",
        b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
        b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
        b"<< /Length " + str(len(stream)).encode() + b" >>\nstream\n" + stream + b"\nendstream",
        b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
    ]
    out = io.BytesIO()
    out.write(b"%PDF-1.4\n")
    offsets = []
    for i, body in enumerate(objs, 1):
        offsets.append(out.tell())
        out.write(f"{i} 0 obj\n".encode() + body + b"\nendobj\n")
    xref = out.tell()
    out.write(f"xref\n0 {len(objs) + 1}\n0000000000 65535 f \n".encode())
    for off in offsets:
        out.write(f"{off:010d} 00000 n \n".encode())
    out.write(f"trailer\n<< /Size {len(objs) + 1} /Root 1 0 R >>\nstartxref\n{xref}\n%%EOF\n".encode())
    return out.getvalue()


class TestHelpers(unittest.TestCase):
    def test_parse_pages(self) -> None:
        self.assertEqual(mt.parse_pages(""), (1, 30))
        self.assertEqual(mt.parse_pages("5"), (5, 5))
        self.assertEqual(mt.parse_pages(" 3 - 12 "), (3, 12))
        for bad in ("0", "5-2", "a-b", "-3"):
            with self.assertRaises(ValueError):
                mt.parse_pages(bad)

    def test_image_format(self) -> None:
        self.assertEqual(mt.image_format(b"\xff\xd8\xff\xe0"), "jpeg")
        self.assertEqual(mt.image_format(b"\x89PNG\r\n\x1a\n"), "png")
        self.assertEqual(mt.image_format(b"RIFF\x00\x00\x00\x00WEBP"), "webp")
        self.assertEqual(mt.image_format(b"GIF89a"), "gif")
        self.assertIsNone(mt.image_format(b"%PDF-1.4"))


class TestReadDocument(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.d = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def test_pdf_through_child_process(self) -> None:
        f = self.d / "hello.pdf"
        f.write_bytes(_tiny_pdf("Hello from the small test PDF document"))
        doc = mt.read_document(f, 1, 30)
        self.assertEqual(doc["kind"], "pdf")
        self.assertIn("Hello from the small test PDF document", doc["text"])

    def test_docx_through_child_process(self) -> None:
        import docx

        f = self.d / "note.docx"
        d = docx.Document()
        d.add_paragraph("Meeting notes for the test")
        d.save(str(f))
        doc = mt.read_document(f, 1, 30)
        self.assertEqual(doc["kind"], "docx")
        self.assertIn("Meeting notes for the test", doc["text"])

    def test_unknown_file_is_reported_not_crashed(self) -> None:
        f = self.d / "blob.bin"
        f.write_bytes(b"\x00\x01\x02\x03" * 10)
        doc = mt.read_document(f, 1, 30)
        self.assertEqual(doc["kind"], "unknown")

    def test_zip_is_not_opened(self) -> None:
        f = self.d / "a.zip"
        with zipfile.ZipFile(f, "w") as z:
            z.writestr("x.txt", "hi")
        self.assertEqual(mt.read_document(f, 1, 30)["kind"], "zip")


class TestTranscribeFallback(unittest.TestCase):
    def test_without_extra_returns_a_note(self) -> None:
        with tempfile.TemporaryDirectory() as t:
            f = Path(t) / "voice.ogg"
            f.write_bytes(b"OggS")
            with mock.patch.object(mt, "_have_transcribe", return_value=False):
                out = mt.transcribe_media(f)
        self.assertEqual(out["kind"], "not_installed")
        self.assertIn("transcribe extra", out["note"])


if __name__ == "__main__":
    unittest.main()
